package cachedisk

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testMiB = 64

// fakeExt4 writes a superblock saying used MiB of the image are in use; dirty
// is a disk whose VM died with it mounted.
func fakeExt4(t *testing.T, path string, used int64, dirty bool) {
	t.Helper()
	sb := make([]byte, 1024)
	le := binary.LittleEndian
	le.PutUint32(sb[0x4:], testMiB<<8) // 4 KiB blocks
	le.PutUint32(sb[0xC:], uint32((testMiB-used)<<8))
	le.PutUint32(sb[0x18:], 2)
	le.PutUint16(sb[0x38:], 0xEF53)
	le.PutUint16(sb[0x3A:], 1)
	if dirty {
		le.PutUint32(sb[0x60:], 0x4)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(sb, 1024); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	t       *testing.T
	dir     string
	clock   time.Time
	image   string
	formats int
}

func newFixture(t *testing.T) *fixture {
	return &fixture{t: t, dir: filepath.Join(t.TempDir(), "cache"), clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (f *fixture) open(size int64) *Store {
	f.t.Helper()
	s, err := Open(context.Background(), f.dir, size, f.image, func() time.Time { return f.clock }, func(_ context.Context, p string) error {
		f.formats++
		fakeExt4(f.t, p, 1, false)
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) lease(s *Store, name string) *Lease {
	f.t.Helper()
	l, err := s.Lease(name)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *fixture) update(s *Store, l *Lease, a Action) State {
	f.t.Helper()
	u, err := l.Usage()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := s.Update(l, u, func(State) Action { return a }); err != nil {
		f.t.Fatal(err)
	}
	return s.State()
}

func (f *fixture) images() string {
	m, _ := filepath.Glob(filepath.Join(f.dir, "*.img"))
	for i := range m {
		m[i] = filepath.Base(m[i])
	}
	return strings.Join(m, " ")
}

func TestSaveIsWhatLaterLeasesGetAndSurvivesARestart(t *testing.T) {
	f := newFixture(t)
	s := f.open(testMiB)
	if st := s.State(); st.Version != 1 || !st.Empty || !st.Saved.IsZero() {
		t.Fatalf("new cache = %+v", st)
	}
	l := f.lease(s, "r1")
	other := f.lease(s, "r2")
	fakeExt4(t, l.Path, 20, false)

	st := f.update(s, l, Save)
	if st.Version != 2 || st.Empty || st.Used != 20<<20 || !st.Saved.Equal(f.clock) {
		t.Errorf("after save = %+v", st)
	}
	if err := l.Release(); err != nil { // moved away by the save
		t.Error(err)
	}
	// The other Runner's copy is private: it still sees its own base.
	if u, _ := other.Usage(); u.Used != 1<<20 || other.Base.Version != 1 {
		t.Errorf("other copy = %+v based on v%d", u, other.Base.Version)
	}
	if u, _ := f.lease(s, "r3").Usage(); u.Used != 20<<20 {
		t.Errorf("new copy has %d bytes used", u.Used)
	}

	s = f.open(testMiB)
	if got := s.State(); !got.Saved.Equal(st.Saved) || got.Version != 2 || got.Used != st.Used {
		t.Errorf("after reopen = %+v, want %+v", got, st)
	}
	if e, _ := os.ReadDir(filepath.Join(f.dir, "work")); len(e) != 0 {
		t.Errorf("work dir not wiped: %v", e)
	}
	if f.formats != 1 {
		t.Errorf("formatted %d times, want once", f.formats)
	}
	if got := f.images(); got != "blank.img v2.img" {
		t.Errorf("images = %s", got)
	}
}

func TestKeepLeavesTheCacheAndReleaseDeletesTheCopy(t *testing.T) {
	f := newFixture(t)
	s := f.open(testMiB)
	l := f.lease(s, "r1")
	fakeExt4(t, l.Path, 20, false)
	if st := f.update(s, l, Keep); st.Version != 1 || !st.Empty {
		t.Errorf("state = %+v", st)
	}
	l.Release()
	if _, err := os.Stat(l.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("copy still there: %v", err)
	}
}

func TestUncleanDiskHasNoUsage(t *testing.T) {
	f := newFixture(t)
	l := f.lease(f.open(testMiB), "r1")
	fakeExt4(t, l.Path, 20, true)
	if _, err := l.Usage(); err == nil || !strings.Contains(err.Error(), "not unmounted cleanly") {
		t.Errorf("Usage = %v", err)
	}
}

func TestResets(t *testing.T) {
	saved := func(t *testing.T) (*fixture, *Store) {
		f := newFixture(t)
		s := f.open(testMiB)
		l := f.lease(s, "r1")
		fakeExt4(t, l.Path, 20, false)
		f.update(s, l, Save)
		return f, s
	}
	check := func(t *testing.T, f *fixture, st State) {
		t.Helper()
		// The version still goes up, so older copies are recognised as old, and
		// the gap to the next save starts over.
		if !st.Empty || st.Version != 3 || st.Used != 1<<20 || !st.Saved.IsZero() {
			t.Errorf("state = %+v", st)
		}
		if got := f.images(); got != "blank.img" {
			t.Errorf("images = %s", got)
		}
	}
	t.Run("asked for", func(t *testing.T) {
		f, s := saved(t)
		check(t, f, f.update(s, f.lease(s, "r2"), Reset))
	})
	t.Run("too old while running", func(t *testing.T) {
		f, s := saved(t)
		f.clock = f.clock.Add(MaxAge - time.Second)
		if l := f.lease(s, "r2"); l.Base.Empty {
			t.Fatal("reset too early")
		}
		f.clock = f.clock.Add(time.Second)
		if l := f.lease(s, "r3"); !l.Base.Empty {
			t.Error("an expired cache was handed out")
		}
		check(t, f, s.State())
	})
	t.Run("too old at start", func(t *testing.T) {
		f, _ := saved(t)
		f.clock = f.clock.Add(MaxAge)
		check(t, f, f.open(testMiB).State())
	})
	t.Run("size changed", func(t *testing.T) {
		f, _ := saved(t)
		s := f.open(2 * testMiB)
		check(t, f, s.State())
		if fi, _ := os.Stat(f.lease(s, "r2").Path); fi.Size() != 2*testMiB<<20 || f.formats != 2 {
			t.Errorf("copy is %d bytes, formatted %d times", fi.Size(), f.formats)
		}
	})
	t.Run("damaged image", func(t *testing.T) {
		f, _ := saved(t)
		os.WriteFile(filepath.Join(f.dir, "v2.img"), []byte("x"), 0o600)
		check(t, f, f.open(testMiB).State())
	})
}

func TestFormatFailureIsReported(t *testing.T) {
	_, err := Open(t.Context(), t.TempDir(), testMiB, "", time.Now, func(context.Context, string) error { return errors.New("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("Open = %v", err)
	}
}

func TestSparseCopyKeepsDataAndHoles(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	const size = 256 << 20
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(size)
	data := bytes.Repeat([]byte("cache"), 200_000)
	for _, off := range []int64{0, 100<<20 + 123, size - int64(len(data))} {
		if _, err := f.WriteAt(data, off); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	if err := sparseCopy(src, dst, size); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(src)
	b, _ := os.ReadFile(dst)
	if !bytes.Equal(a, b) {
		t.Fatal("copy differs")
	}
	os.Remove(dst)
	c, err := copyImage(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if c.Bytes >= size {
		t.Skip("filesystem does not keep holes")
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o600 && c.Method != "reflink" {
		t.Errorf("mode = %v", fi.Mode())
	}
	if d, err := copyImage(dst, dst+"2"); err != nil || d.Bytes > c.Bytes+(4<<20) {
		t.Errorf("copy occupies %d bytes, source %d (%v)", d.Bytes, c.Bytes, err)
	}
}

func TestAnotherRunnerImageStartsOver(t *testing.T) {
	f := newFixture(t)
	f.image = "a:1"
	s := f.open(testMiB)
	l := f.lease(s, "r1")
	fakeExt4(t, l.Path, 9, false)
	saved := f.update(s, l, Save)
	if got := f.open(testMiB).State(); got != saved {
		t.Errorf("same image: %+v, want %+v", got, saved)
	}
	f.image = "b:1"
	if got := f.open(testMiB).State(); !got.Empty || got.Version <= saved.Version || got.Image != "b:1" {
		t.Errorf("another image: %+v, want an empty cache", got)
	}
}

func TestDropOnlyTheVersionThatFailed(t *testing.T) {
	f := newFixture(t)
	s := f.open(testMiB)
	first := s.State()
	if ok, err := s.Drop(first.Version); ok || err != nil {
		t.Errorf("Drop of an empty cache = %v, %v", ok, err)
	}
	l := f.lease(s, "r1")
	fakeExt4(t, l.Path, 9, false)
	saved := f.update(s, l, Save)
	if ok, err := s.Drop(first.Version); ok || err != nil || s.State() != saved {
		t.Errorf("Drop of an old version = %v, %v; state %+v", ok, err, s.State())
	}
	if ok, err := s.Drop(saved.Version); !ok || err != nil || !s.State().Empty {
		t.Errorf("Drop of the current version = %v, %v; state %+v", ok, err, s.State())
	}
}

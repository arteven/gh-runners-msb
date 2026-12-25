package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

func TestNewSpecFollowsTheBackend(t *testing.T) {
	cfg := Config{Sizes: spec.Defaults, Image: "img:1", Identity: identity.NewPool("id", "github.com/o/r", "l")}
	p := &runner{spec: newSpec(cfg)}
	if p.spec.DockerLoop || p.dockerLoopMiB() != 0 {
		t.Errorf("zero Backend must be local: %+v", p.spec)
	}
	cfg.Backend.Kind = msbprofile.Remote
	p = &runner{spec: newSpec(cfg)}
	if !p.spec.DockerLoop || p.dockerLoopMiB() != spec.Defaults.DockerMiB {
		t.Errorf("remote must loop-mount docker storage: %+v", p.spec)
	}
}

// A cancelled parent context is a clean stop (exit 0) before the Pool started,
// so it prints no banner.
func TestCancelledParentContextIsACleanStopWithoutABanner(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	err := Run(ctx, Config{
		Slots: 1, Label: "l", Repo: "o/r", Identity: identity.NewPool("id", "github.com/o/r", "l"),
		GitHub: &githubtest.Fake{}, Plan: "remote plan: 1 running / 3 total", LogDir: t.TempDir(), StateDir: t.TempDir(), Out: &out, Err: &out,
	})
	if err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if strings.Contains(out.String(), "Maintaining") || strings.Contains(out.String(), "backend:") {
		t.Errorf("banner printed for a Pool that never started:\n%s", out.String())
	}
}

// The banner names the Backend, never the key, then the plan line.
func TestBannerShowsBackendThenPlan(t *testing.T) {
	var out bytes.Buffer
	b := msbprofile.Backend{Kind: msbprofile.Remote, Source: msbprofile.SourceSaved, Profile: "work", URL: msbprofile.DefaultURL}
	p := &runner{
		cfg: Config{Slots: 1, Label: "l", Repo: "o/r", Backend: b, Plan: "remote plan: 1 running / 3 total"},
		con: &console{out: &out, err: &out, now: time.Now},
	}
	p.banner()
	for _, w := range []string{
		"Maintaining 1 slots for o/r; label l",
		`backend: remote (profile "work", saved) → https://api.microsandbox.dev`,
		"[pool] remote plan: 1 running / 3 total",
	} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("banner lacks %q:\n%s", w, out.String())
		}
	}
	if strings.Index(out.String(), "remote plan:") < strings.Index(out.String(), "backend:") {
		t.Errorf("plan line should follow the backend line:\n%s", out.String())
	}
}

func TestRunNeedsALogDir(t *testing.T) {
	err := Run(t.Context(), Config{Slots: 1, Identity: identity.NewPool("id", "github.com/o/r", "l"), GitHub: &githubtest.Fake{}})
	if err == nil || !strings.Contains(err.Error(), "log directory") {
		t.Errorf("Run = %v, want a log directory error", err)
	}
}

func TestRunCreatesAMissingLogDirPrivate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := filepath.Join(t.TempDir(), "x", "logs")
	var out bytes.Buffer
	err := Run(ctx, Config{
		Slots: 1, Identity: identity.NewPool("id", "github.com/o/r", "l"),
		GitHub: &githubtest.Fake{}, LogDir: dir, StateDir: t.TempDir(), Out: &out, Err: &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("log dir = %v, %v; want 0700", fi, err)
	}
}

func newTestRunner(out *bytes.Buffer) *runner {
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	_, cancel := context.WithCancel(context.Background())
	return &runner{con: &console{out: out, err: out, now: now}, cancel: cancel}
}

// The tail prints on the first failure of a streak only, and every failure is
// one line with the reason and its log directory.
func TestReportFailurePrintsTheTailOnlyForTheFirstFailure(t *testing.T) {
	var out bytes.Buffer
	p := newTestRunner(&out)
	res := attempt{err: errors.New("runner exited with status 3"), dir: "/logs/r1", tail: []string{"boom", "bang"}}

	p.reportFailure("slot 1", res, 2300*time.Millisecond, true)
	want := "2026-01-02 03:04:05 [slot 1] runner exited with status 3 (logs: /logs/r1); retrying in 2.3s\n" +
		"2026-01-02 03:04:05 [slot 1]   | boom\n" +
		"2026-01-02 03:04:05 [slot 1]   | bang\n"
	if out.String() != want {
		t.Errorf("first failure:\n%s\nwant:\n%s", out.String(), want)
	}

	out.Reset()
	p.reportFailure("slot 1", res, 4*time.Second, false)
	if strings.Contains(out.String(), "|") || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("later failure printed a tail:\n%s", out.String())
	}

	out.Reset()
	p.reportFailure("slot 1", attempt{err: errors.New("log directory for x: denied")}, time.Second, false)
	if strings.Contains(out.String(), "logs:") {
		t.Errorf("no directory, yet: %s", out.String())
	}
}

// The first fatal wins, even when a parent cancellation came before it.
func TestFatalKeepsTheFirstError(t *testing.T) {
	var out bytes.Buffer
	p := newTestRunner(&out)
	if p.fatalErr() != nil {
		t.Fatal("fatalErr before any fatal")
	}
	first := errors.New("first")
	p.fatal(first)
	p.fatal(errors.New("second"))
	if !errors.Is(p.fatalErr(), first) {
		t.Errorf("fatalErr = %v, want first", p.fatalErr())
	}
}

func TestWarnfWritesAPoolLine(t *testing.T) {
	var buf bytes.Buffer
	Warnf(&buf, "plan %s", "x")
	ok, _ := regexp.MatchString(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d \[pool\] plan x\n$`, buf.String())
	if !ok {
		t.Errorf("Warnf wrote %q", buf.String())
	}
}

// A held lock refuses both Run and Cleanup before they touch the Backend (the
// nil Sandboxes would panic otherwise), naming the holder's PID.
func TestHeldLockRefusesRunAndCleanup(t *testing.T) {
	dir := t.TempDir()
	id := identity.NewPool("id", "github.com/o/r", "l")
	held, err := identity.AcquireLock(dir, id.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	cfg := Config{
		Slots: 1, Label: "l", Repo: "o/r", Identity: id, GitHub: &githubtest.Fake{},
		StateDir: dir, LogDir: t.TempDir(), Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
	}
	want := fmt.Sprintf("another Pool for o/r / label l is already running (pid %d)", os.Getpid())
	if err := Run(t.Context(), cfg); err == nil || err.Error() != want {
		t.Errorf("Run = %v, want %q", err, want)
	}
	if err := Cleanup(t.Context(), cfg); err == nil || err.Error() != want {
		t.Errorf("Cleanup = %v, want %q", err, want)
	}
	// A different Pool ID is not blocked by this lock.
	cfg.Identity = identity.NewPool("id", "github.com/o/r", "other")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Run(ctx, cfg); err != nil {
		t.Errorf("Run for another Pool ID = %v, want nil", err)
	}
}

// A caller that already holds the lock hands it over in Config.Lock: Run and
// Cleanup must not try to take it a second time, and must leave it held.
func TestRunAndCleanupUseTheCallersLock(t *testing.T) {
	dir := t.TempDir()
	id := identity.NewPool("id", "github.com/o/r", "l")
	cfg := Config{
		Slots: 1, Label: "l", Repo: "o/r", Identity: id, GitHub: &githubtest.Fake{},
		StateDir: dir, LogDir: t.TempDir(), Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
	}
	lock, err := AcquireLock(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Lock = lock
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Run(ctx, cfg); err != nil {
		t.Errorf("Run with the caller's lock = %v, want nil", err)
	}
	// Still held by the caller after Run returned.
	if _, err := identity.AcquireLock(dir, id.ID); err == nil {
		t.Error("Run released a lock it did not take")
	}
	lock.Release()
	if l, err := identity.AcquireLock(dir, id.ID); err != nil {
		t.Errorf("lock not free after the caller released it: %v", err)
	} else {
		l.Release()
	}
}

func TestLockedMessageWithUnknownPID(t *testing.T) {
	err := lockedMessage(Config{Repo: "o/r", Label: "l"}, &identity.LockedError{})
	if want := "another Pool for o/r / label l is already running (pid unknown)"; err.Error() != want {
		t.Errorf("got %q, want %q", err, want)
	}
}

func TestRunNeedsStateDir(t *testing.T) {
	err := Run(t.Context(), Config{Slots: 1, LogDir: t.TempDir(), Identity: identity.NewPool("i", "r", "l")})
	if err == nil || !strings.Contains(err.Error(), "state directory") {
		t.Errorf("Run = %v", err)
	}
}

// drainFixture is a runner with two tracked Runners: idle (id 1) and busy (id 2).
func drainFixture(t *testing.T, gh github.Port) (p *runner, out, errOut *bytes.Buffer, idleCancelled, busyCancelled *bool) {
	t.Helper()
	out, errOut = &bytes.Buffer{}, &bytes.Buffer{}
	idleCancelled, busyCancelled = new(bool), new(bool)
	p = &runner{
		cfg:       Config{GitHub: gh},
		con:       &console{out: out, err: errOut, now: time.Now},
		stopDrain: func() {},
	}
	if p.track(1, 1, noCache, func() { *idleCancelled = true }) != nil || p.track(2, 2, noCache, func() { *busyCancelled = true }) != nil {
		t.Fatal("track refused before any Drain")
	}
	return p, out, errOut, idleCancelled, busyCancelled
}

func TestDrainRemovesIdleRunnersAndLeavesBusyOnes(t *testing.T) {
	fake := &githubtest.Fake{}
	fake.SetBusy(2, true)
	p, out, _, idleCancelled, busyCancelled := drainFixture(t, fake)

	p.drain()

	if !*idleCancelled || *busyCancelled {
		t.Errorf("cancelled idle=%v busy=%v, want true/false", *idleCancelled, *busyCancelled)
	}
	if got := fake.Deleted(); len(got) != 1 || got[0] != 1 {
		t.Errorf("Deleted = %v, want [1]", got)
	}
	if !p.untrack(1) {
		t.Error("untrack(idle) = false: the sweep deleted it, so the Slot must skip deregister")
	}
	if p.untrack(2) {
		t.Error("untrack(busy) = true: the Slot must deregister it itself")
	}
	if want := "draining: 1 jobs running; Ctrl-C again to cancel them"; !strings.Contains(out.String(), want) {
		t.Errorf("stdout lacks %q:\n%s", want, out.String())
	}
	if err := p.track(3, 3, noCache, func() {}); err != errDraining {
		t.Errorf("track after a Drain = %v, want errDraining", err)
	}
}

// A DELETE that fails for another reason does not prove the Runner idle, so it
// is waited for like a busy one, with a warning.
func TestDrainTreatsOtherDeleteErrorsAsBusy(t *testing.T) {
	fake := &githubtest.Fake{}
	p, out, errOut, idleCancelled, _ := drainFixture(t, flakyGitHub{Fake: fake, deleteErr: errors.New("502 bad gateway")})

	p.drain()

	if *idleCancelled {
		t.Error("a Runner whose DELETE failed was cancelled")
	}
	if p.untrack(1) {
		t.Error("untrack = true although nothing was deleted")
	}
	if !strings.Contains(out.String(), "draining: 2 jobs running") {
		t.Errorf("stdout lacks the count of 2:\n%s", out.String())
	}
	if !strings.Contains(errOut.String(), "502 bad gateway") || !strings.Contains(errOut.String(), "Ctrl-C") {
		t.Errorf("stderr lacks the warning:\n%s", errOut.String())
	}
}

// A Drain requested before Run starts is a clean stop before any startup step:
// no Cleanup and no Self-test.
func TestRunWithADrainAlreadyRequestedStopsCleanly(t *testing.T) {
	drain := make(chan struct{})
	close(drain)
	var out bytes.Buffer
	err := Run(t.Context(), Config{
		Slots: 1, Label: "l", Repo: "o/r", Identity: identity.NewPool("id", "github.com/o/r", "l"),
		GitHub: &githubtest.Fake{}, LogDir: t.TempDir(), StateDir: t.TempDir(), Out: &out, Err: &out, Drain: drain,
	})
	if err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	if !strings.Contains(out.String(), "draining: 0 jobs running") || strings.Contains(out.String(), "self-test") ||
		strings.Contains(out.String(), "Maintaining") || strings.Contains(out.String(), "backend:") {
		t.Errorf("unexpected output:\n%s", out.String())
	}
}

// Once its job is over GitHub no longer knows a Runner, so deleting it succeeds,
// but it is still saving its cache.
func TestSweepsLeaveARunnerThatSavesItsCacheAlone(t *testing.T) {
	p, out, _, firstCancelled, secondCancelled := drainFixture(t, &githubtest.Fake{})
	p.markFinishing(1)

	if p.removeIdle(p.reg.active[1]) || *firstCancelled {
		t.Error("removeIdle ended a Runner that saves its cache")
	}
	p.drain()
	if *firstCancelled || !*secondCancelled {
		t.Errorf("cancelled finishing=%v idle=%v, want false/true", *firstCancelled, *secondCancelled)
	}
	if !strings.Contains(out.String(), "draining: 1 jobs running") {
		t.Errorf("the finishing Runner is not counted:\n%s", out.String())
	}
	if p.untrack(1) {
		t.Error("untrack = true: the save would be skipped")
	}
}

func TestLineWatch(t *testing.T) {
	for in, want := range map[string]int{
		"a\nMARK\nb\n": 1, "MARK\r\n": 1, "xMARK\nMARKx\nMARK": 0, "MARK\nMARK\n": 2, strings.Repeat("x", 99) + "\nMARK\n": 1,
	} {
		for _, size := range []int{1, 3, 100} {
			var out bytes.Buffer
			got := 0
			w := &lineWatch{w: &out, line: "MARK", seen: func() { got++ }}
			for chunk := range slices.Chunk([]byte(in), size) {
				if n, err := w.Write(chunk); n != len(chunk) || err != nil {
					t.Fatalf("Write = %d, %v", n, err)
				}
			}
			if got != want || out.String() != in {
				t.Errorf("%q in chunks of %d: seen %d times, want %d; passed on %q", in, size, got, want, out.String())
			}
		}
	}
}

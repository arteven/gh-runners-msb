package pool

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/cachedisk"
	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

const mib = 1 << 20

func trustedJob() github.Job {
	return github.Job{
		Name: "build", Workflow: ".github/workflows/ci.yml", Event: "push", Status: "completed", Conclusion: "success",
		Branch: "main", DefaultBranch: "main", Repo: "o/r", HeadRepo: "O/r", OnDefaultBranch: true,
	}
}

// Every rule on its own must be enough to keep the cache.
func TestDecideSave(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		change func(*saveFacts, *github.Job)
		want   cachedisk.Action
		reason string
	}{
		{"all rules met", nil, cachedisk.Save, "trusted job"},
		{"schedule", func(_ *saveFacts, j *github.Job) { j.Event = "schedule" }, cachedisk.Save, ""},
		{"workflow_dispatch", func(_ *saveFacts, j *github.Job) { j.Event = "workflow_dispatch" }, cachedisk.Save, ""},
		{"growth exactly at the limit", func(f *saveFacts, _ *github.Job) { f.usage.Used = 200 * mib }, cachedisk.Save, ""},
		{"gap just over", func(f *saveFacts, _ *github.Job) { f.current.Saved = now.Add(-30 * time.Minute) }, cachedisk.Save, ""},

		{"stale base", func(f *saveFacts, _ *github.Job) { f.current.Version = 4 }, cachedisk.Keep, "cache changed"},
		{"small growth", func(f *saveFacts, _ *github.Job) { f.usage.Used = 200*mib - 1 }, cachedisk.Keep, "grew less than 100 MiB"},
		{"shrunk", func(f *saveFacts, _ *github.Job) { f.usage.Used = 1 }, cachedisk.Keep, "grew less"},
		{"too soon", func(f *saveFacts, _ *github.Job) { f.current.Saved = now.Add(-time.Minute) }, cachedisk.Keep, "last save"},

		{"lookup failed", func(f *saveFacts, _ *github.Job) { f.job, f.jobErr = nil, errors.New("502") }, cachedisk.Keep, "502"},
		{"lookup failed but left a job", func(f *saveFacts, _ *github.Job) { f.jobErr = errors.New("502") }, cachedisk.Keep, "502"},
		{"not asked", func(f *saveFacts, _ *github.Job) { f.job = nil }, cachedisk.Keep, "not asked"},
		{"empty answer", func(_ *saveFacts, j *github.Job) { *j = github.Job{} }, cachedisk.Keep, "completed"},
		{"still running", func(_ *saveFacts, j *github.Job) { j.Status = "in_progress" }, cachedisk.Keep, "completed"},
		{"failed job", func(_ *saveFacts, j *github.Job) { j.Conclusion = "failure" }, cachedisk.Keep, "did not succeed"},
		{"cancelled job", func(_ *saveFacts, j *github.Job) { j.Conclusion = "cancelled" }, cachedisk.Keep, "did not succeed"},
		{"pull_request", func(_ *saveFacts, j *github.Job) { j.Event = "pull_request" }, cachedisk.Keep, "event"},
		{"pull_request_target", func(_ *saveFacts, j *github.Job) { j.Event = "pull_request_target" }, cachedisk.Keep, "event"},
		{"workflow_run", func(_ *saveFacts, j *github.Job) { j.Event = "workflow_run" }, cachedisk.Keep, "event"},
		{"no event", func(_ *saveFacts, j *github.Job) { j.Event = "" }, cachedisk.Keep, "event"},
		{"fork", func(_ *saveFacts, j *github.Job) { j.HeadRepo = "evil/r" }, cachedisk.Keep, "another repository"},
		{"no head repo", func(_ *saveFacts, j *github.Job) { j.HeadRepo = "" }, cachedisk.Keep, "another repository"},
		{"no repo at all", func(_ *saveFacts, j *github.Job) { j.Repo, j.HeadRepo = "", "" }, cachedisk.Keep, "another repository"},
		{"other branch", func(_ *saveFacts, j *github.Job) { j.Branch = "feature" }, cachedisk.Keep, "not on the default branch"},
		{"branch unknown", func(_ *saveFacts, j *github.Job) { j.Branch, j.DefaultBranch = "", "" }, cachedisk.Keep, "not on the default branch"},
		{"tag named main", func(_ *saveFacts, j *github.Job) { j.OnDefaultBranch = false }, cachedisk.Keep, "not part of the default branch"},

		{"too full", func(f *saveFacts, _ *github.Job) { f.usage.Used = 801 * mib }, cachedisk.Reset, "over 80% full"},
		{"too full but untrusted", func(f *saveFacts, j *github.Job) { f.usage.Used = 801 * mib; j.Event = "pull_request" }, cachedisk.Keep, "event"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := trustedJob()
			f := saveFacts{
				base:    cachedisk.State{Version: 3, Used: 100 * mib, SizeMiB: 1000},
				current: cachedisk.State{Version: 3, Used: 100 * mib, SizeMiB: 1000, Saved: now.Add(-time.Hour)},
				usage:   cachedisk.Usage{Used: 500 * mib, Size: 1000 * mib}, minGrowth: 100 * mib, saveGap: 30 * time.Minute,
				now: now, job: &j,
			}
			if tt.change != nil {
				tt.change(&f, &j)
			}
			got, reason := decideSave(f)
			if got != tt.want || !strings.Contains(reason, tt.reason) {
				t.Errorf("decideSave = %v, %q; want %v, %q", got, reason, tt.want, tt.reason)
			}
			describeFacts(f) // must cope with every shape
		})
	}
}

// setUsed fakes the superblock of a 64 MiB ext4 image.
func setUsed(t *testing.T, path string, used int64) {
	t.Helper()
	sb := make([]byte, 1024)
	le := binary.LittleEndian
	le.PutUint32(sb[0x4:], 64<<8)
	le.PutUint32(sb[0xC:], uint32((64-used)<<8))
	le.PutUint32(sb[0x18:], 2)
	le.PutUint16(sb[0x38:], 0xEF53)
	le.PutUint16(sb[0x3A:], 1)
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(sb, 1024); err != nil {
		t.Fatal(err)
	}
}

func cacheFixture(t *testing.T, gh github.Port) (*runner, *bytes.Buffer) {
	t.Helper()
	out := &bytes.Buffer{}
	store, err := cachedisk.Open(t.Context(), filepath.Join(t.TempDir(), "c"), 64, "img", time.Now,
		func(_ context.Context, p string) error { setUsed(t, p, 1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	p := &runner{
		cfg: Config{GitHub: gh, Cache: &CacheConfig{MinGrowth: 10 * mib, SaveGap: time.Hour},
			jobPollEvery: time.Millisecond, jobPollFor: 20 * time.Millisecond},
		con: &console{out: out, err: out, now: time.Now}, stopDrain: func() {}, cache: store,
	}
	p.reg.cacheVersion = store.State().Version
	return p, out
}

func (p *runner) testLog() *runnerLog {
	return &runnerLog{con: p.con, who: "slot 9", host: &bytes.Buffer{}}
}

func mustLease(t *testing.T, p *runner, name string) *cachedisk.Lease {
	t.Helper()
	l := p.leaseCache(p.testLog(), name)
	if l == nil {
		t.Fatal("no lease")
	}
	return l
}

func TestSaveReplacesOnlyIdleRunnersWithAnOlderCopy(t *testing.T) {
	fake := &githubtest.Fake{Jobs: map[int64]github.Job{7: trustedJob()}}
	fake.SetBusy(2, true)
	p, out := cacheFixture(t, fake)
	lease := mustLease(t, p, "r")
	cancelled := map[int]bool{}
	for n, version := range map[int]int64{1: 1, 2: 1, 3: noCache, 4: 1} {
		if err := p.track(n, int64(n), version, func() { cancelled[n] = true }); err != nil {
			t.Fatal(err)
		}
	}
	p.untrack(4) // ended by itself
	setUsed(t, lease.Path, 30)

	p.updateCache(t.Context(), p.testLog(), lease, "r", 7, time.Now())

	if st := p.cache.State(); st.Version != 2 || st.Empty {
		t.Fatalf("state = %+v\n%s", st, out)
	}
	if !cancelled[1] || len(cancelled) != 1 {
		t.Errorf("cancelled = %v, want only the idle runner 1", cancelled)
	}
	if !p.untrack(1) || p.untrack(2) || p.untrack(3) {
		t.Error("only runner 1 is deregistered already")
	}
	for _, want := range []string{"cache: saved v2", "base v1, current v1, used 1 → 30 of 64 MiB", `job "build" in .github/workflows/ci.yml: push on main, success`, "[slot 1] cache: replacing the idle runner"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("console lacks %q:\n%s", want, out)
		}
	}
	// A Runner still being created when the cache changed must not start with
	// its old copy; one with the new copy, or none, may.
	if err := p.track(5, 5, 1, func() {}); err != errOldCache {
		t.Errorf("track(old copy) = %v", err)
	}
	if err := p.track(5, 5, 2, func() {}); err != nil {
		t.Errorf("track(new copy) = %v", err)
	}
}

func TestUpdateCacheKeepsTheCacheForUntrustedOrUnknownJobs(t *testing.T) {
	pr, running := trustedJob(), trustedJob()
	pr.Event = "pull_request"
	running.Status, running.Conclusion = "in_progress", ""
	fake := &githubtest.Fake{Jobs: map[int64]github.Job{1: pr, 2: running}}
	for id, want := range map[int64]string{1: "the event is not", 2: "does not show the job as completed", 3: "no job found"} {
		p, out := cacheFixture(t, fake)
		lease := mustLease(t, p, "r")
		setUsed(t, lease.Path, 30)
		p.updateCache(t.Context(), p.testLog(), lease, "r", id, time.Now())
		if st := p.cache.State(); st.Version != 1 || !strings.Contains(out.String(), "cache: not saved: ") || !strings.Contains(out.String(), want) {
			t.Errorf("job %d: state %+v, console:\n%s", id, st, out)
		}
	}
}

// Two jobs that started from the same version: the second must not erase what
// the first added.
func TestSecondSaveFromTheSameBaseIsRefused(t *testing.T) {
	fake := &githubtest.Fake{Jobs: map[int64]github.Job{1: trustedJob(), 2: trustedJob()}}
	p, out := cacheFixture(t, fake)
	p.cfg.Cache.SaveGap = 0
	leases := []*cachedisk.Lease{mustLease(t, p, "a"), mustLease(t, p, "b")}
	var wg sync.WaitGroup
	for i, l := range leases {
		setUsed(t, l.Path, 30)
		wg.Go(func() { p.updateCache(t.Context(), p.testLog(), l, "x", int64(i+1), time.Now()) })
	}
	wg.Wait()
	if st := p.cache.State(); st.Version != 2 {
		t.Errorf("version = %d, want 2", st.Version)
	}
	if strings.Count(out.String(), "cache: saved") != 1 || !strings.Contains(out.String(), "the cache changed since this Runner started") {
		t.Errorf("console:\n%s", out)
	}
}

// Replacement and a Drain may hit the same Runners at once: every idle Runner
// is removed, the busy one never, and nothing starts afterwards.
func TestReplacementRacingADrain(t *testing.T) {
	for range 50 {
		fake := &githubtest.Fake{Jobs: map[int64]github.Job{7: trustedJob()}}
		fake.SetBusy(3, true)
		p, out := cacheFixture(t, fake)
		lease := mustLease(t, p, "r")
		setUsed(t, lease.Path, 30)
		var mu sync.Mutex
		cancelled := map[int]bool{}
		for n := 1; n <= 3; n++ {
			if err := p.track(n, int64(n), 1, func() { mu.Lock(); cancelled[n] = true; mu.Unlock() }); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		wg.Go(p.drain)
		wg.Go(func() { p.updateCache(t.Context(), p.testLog(), lease, "r", 7, time.Now()) })
		wg.Wait()
		if !cancelled[1] || !cancelled[2] || cancelled[3] {
			t.Fatalf("cancelled = %v, want 1 and 2 only\n%s", cancelled, out)
		}
		if !p.untrack(1) || !p.untrack(2) || p.untrack(3) {
			t.Fatal("wrong runners marked deregistered")
		}
		if err := p.track(4, 4, 2, func() {}); err != errDraining {
			t.Fatalf("track after the Drain = %v", err)
		}
	}
}

func TestRunRefusesACacheOnRemote(t *testing.T) {
	err := Run(t.Context(), Config{Slots: 1, LogDir: t.TempDir(), StateDir: t.TempDir(), GitHub: &githubtest.Fake{},
		Backend: msbprofile.Backend{Kind: msbprofile.Remote}, Cache: &CacheConfig{}})
	if err == nil || !strings.Contains(err.Error(), "local Backend only") {
		t.Errorf("Run = %v", err)
	}
}

func TestCacheDiskReplacesTheDockerVolume(t *testing.T) {
	s := spec.Local(spec.Defaults, "img:1", "abc123")
	s.CacheImage = "/c/work/r.img"
	var cfg microsandbox.SandboxConfig
	for _, o := range s.Options() {
		o(&cfg)
	}
	m, ok := cfg.Volumes[spec.CacheMount]
	if len(cfg.Volumes) != 1 || !ok || m.Disk != "/c/work/r.img" || m.Format != "raw" || m.Fstype != "ext4" || m.Readonly {
		t.Errorf("volumes = %+v", cfg.Volumes)
	}
}

func TestCacheBlame(t *testing.T) {
	fail := func(version int64) attempt { return attempt{err: errors.New("x"), cache: version} }
	type step struct {
		res   attempt
		tried bool
		want  bool
	}
	for name, steps := range map[string][]step{
		"fails only with it":        {{fail(3), true, false}, {attempt{}, false, false}, {fail(3), true, true}},
		"fails without it too":      {{fail(3), true, false}, {fail(noCache), false, false}, {fail(3), true, false}},
		"works with it later":       {{fail(3), true, false}, {attempt{}, false, false}, {attempt{}, true, false}, {fail(3), true, false}},
		"another version meanwhile": {{fail(3), true, false}, {attempt{}, false, false}, {fail(4), true, false}, {attempt{}, false, false}, {fail(4), true, true}},
	} {
		b := cacheBlame{failed: noCache}
		for i, s := range steps {
			if got := b.after(s.res, s.tried); got != s.want {
				t.Errorf("%s, step %d: blame = %v, want %v", name, i, got, s.want)
			}
		}
	}
}

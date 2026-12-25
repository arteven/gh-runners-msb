package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/cachedisk"
	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/guest"
)

// Everything in this file is `up --cache`, experimental and local Backend only
// (ADR-0005). Each Runner gets a private copy of one saved disk with Docker's
// data, the download folders of package managers and the repository's history
// (listed in guest/prelude.sh). After a Trusted job that added something, its
// copy becomes the saved disk. Without a usable Cache a Runner gets the normal
// owned docker disk; nothing here stops the Pool but a sandbox it cannot remove.

// CacheConfig turns the Cache on.
type CacheConfig struct {
	Dir       string        // this Pool's cache directory
	MinGrowth int64         // bytes a job must add before its disk is saved
	SaveGap   time.Duration // least time between two saves
}

const (
	// formatTimeout bounds mkfs in the one-off sandbox.
	formatTimeout = 5 * time.Minute
	// jobPollFor and jobPollEvery: GitHub may show the job's result a little
	// after its Runner exits.
	jobPollFor   = 45 * time.Second
	jobPollEvery = 5 * time.Second
	// cacheFullPercent is how full a disk may be and still be saved. Past it
	// the cache starts over, so the next jobs do not run out of disk.
	cacheFullPercent = 80

	noCache = -1 // the cache version of a Runner without one
)

// openCache opens the cache, making its empty disk on first use. On any
// failure it warns and leaves the cache off.
func (p *runner) openCache(ctx context.Context) {
	if p.cfg.Cache == nil {
		return
	}
	store, err := cachedisk.Open(ctx, p.cfg.Cache.Dir, int64(p.spec.DockerMiB), p.cfg.Image, p.con.now, p.formatCache)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		p.con.warn("pool", "cache: %v; running without the cache", err)
		return
	}
	p.cache = store
	st := store.State()
	p.reg.mu.Lock()
	p.reg.cacheVersion = st.Version
	p.reg.mu.Unlock()
	p.con.info("pool", "cache (experimental): %s; in %s", describeState(st), store.Dir())
}

// formatCache makes an empty ext4 image in a one-off, unregistered sandbox
// built like a Runner. It only sees the image's own directory.
func (p *runner) formatCache(ctx context.Context, image string) error {
	// Slot 0, like the Self-test: the prefix and label let Cleanup find it.
	name := p.cfg.Identity.RunnerName(0)
	rd, err := p.logs.Runner(name)
	if err != nil {
		return err
	}
	defer rd.Close()
	l := &runnerLog{con: p.con, who: "pool", host: rd.Host}
	l.info("cache: formatting an empty %d MiB disk in %s", p.spec.DockerMiB, name)

	const dir = "/mnt/gh-runners-msb-format"
	opts := append(p.spec.Options(), microsandbox.WithMounts(map[string]microsandbox.MountConfig{
		dir: microsandbox.Mount.Bind(filepath.Dir(image), microsandbox.MountOptions{QuotaMiB: p.spec.DockerMiB}),
	}))
	// Never cancel a create: superradcompany/microsandbox#1687.
	sb, err := p.cfg.Sandboxes.Create(context.WithoutCancel(ctx), name, opts...)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	// Destroyed before the image is used; a failed removal is fatal as always.
	defer p.destroy(l, sb)
	ctx, cancel := context.WithTimeout(ctx, formatTimeout)
	defer cancel()
	logs := &tail{n: 5}
	if err := guest.FormatCache(ctx, sb, dir+"/"+filepath.Base(image), io.MultiWriter(rd.Host, logs)); err != nil {
		return fmt.Errorf("%w (logs: %s) %s", err, rd.Dir, strings.Join(logs.Lines(), "; "))
	}
	return nil
}

// leaseCache makes the private copy for the Runner called name. It returns nil
// when there is no cache or the copy failed: that Runner goes without.
func (p *runner) leaseCache(l *runnerLog, name string) *cachedisk.Lease {
	if p.cache == nil {
		return nil
	}
	lease, err := p.cache.Lease(name)
	// Leasing resets an expired cache, which makes the idle Runners' copies old.
	p.cacheChanged()
	if err != nil {
		l.warn("cache: %v; running %s without the cache", err, name)
		return nil
	}
	l.info("cache: %s for %s: %s", describeState(lease.Base), name, lease.Copy)
	return lease
}

// cacheBlame tells a Slot when its Runners fail because of the Cache: with one
// version of it twice, and not in between without it.
type cacheBlame struct {
	failed int64 // the version the last Runner with a copy failed with, or noCache
}

// after takes in how a Runner ended and reports whether the Cache is to blame.
// tried is whether the Runner was to have a copy.
func (b *cacheBlame) after(res attempt, tried bool) bool {
	switch {
	case res.err != nil && res.cache != noCache:
		again := res.cache == b.failed
		b.failed = res.cache
		if again {
			b.failed = noCache
		}
		return again
	case res.err != nil || tried:
		b.failed = noCache
	}
	return false
}

// dropCache starts the Cache over because Runners fail with this version of it
// and not without it.
func (p *runner) dropCache(who string, version int64) {
	dropped, err := p.cache.Drop(version)
	if err != nil {
		p.con.warn(who, "cache: could not start over: %v", err)
	}
	if dropped {
		p.con.warn(who, "cache: starting over: Runners failed with v%d and not without it", version)
		p.cacheChanged()
	}
}

// releaseCache deletes a Runner's copy; nil is fine. The sandbox must be gone.
func releaseCache(l *runnerLog, lease *cachedisk.Lease) {
	if lease == nil {
		return
	}
	if err := lease.Release(); err != nil {
		l.warn("cache: remove copy: %v", err)
	}
}

func describeState(st cachedisk.State) string {
	if st.Empty {
		return fmt.Sprintf("v%d (empty, %d MiB disk)", st.Version, st.SizeMiB)
	}
	return fmt.Sprintf("v%d (%d of %d MiB used)", st.Version, st.Used>>20, st.SizeMiB)
}

// saveFacts is everything the save decision looks at.
type saveFacts struct {
	base, current cachedisk.State
	usage         cachedisk.Usage // of the Runner's copy
	minGrowth     int64
	saveGap       time.Duration
	now           time.Time

	// job is nil when GitHub was not asked, or did not answer; jobErr says why.
	job    *github.Job
	jobErr error
}

// diskReason is why the copy itself is not worth saving, or "". It needs
// nothing from GitHub, so it is checked first.
func (f saveFacts) diskReason() string {
	growth := f.usage.Used - f.base.Used
	switch {
	case f.base.Version != f.current.Version:
		return "the cache changed since this Runner started"
	case growth < f.minGrowth:
		return fmt.Sprintf("grew less than %d MiB", f.minGrowth>>20)
	case !f.current.Saved.IsZero() && f.now.Sub(f.current.Saved) < f.saveGap:
		return fmt.Sprintf("last save was under %s ago", f.saveGap)
	}
	return ""
}

// trustedEvents run code that is on the default branch, for someone who can
// write to the repository. Events an outsider can cause (pull_request_target,
// issue_comment, workflow_run, ...) are left out even though they run there too.
var trustedEvents = map[string]bool{"push": true, "schedule": true, "workflow_dispatch": true}

// untrustedReason is why the job must not write the cache that every later job
// starts from, or "". Anything unknown is refused.
func untrustedReason(j *github.Job, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("could not learn the job's result from GitHub: %v", err)
	case j == nil:
		return "GitHub was not asked about the job"
	case j.Status != "completed":
		return "GitHub does not show the job as completed"
	case j.Conclusion != "success":
		return "the job did not succeed"
	case !trustedEvents[j.Event]:
		return "the event is not push, schedule or workflow_dispatch"
	case j.Repo == "" || !strings.EqualFold(j.HeadRepo, j.Repo):
		return "the code came from another repository"
	case j.DefaultBranch == "" || j.Branch != j.DefaultBranch:
		return "not on the default branch"
	case !j.OnDefaultBranch:
		return "the commit is not part of the default branch"
	}
	return ""
}

// decideSave is the whole rule for what happens to the saved cache.
func decideSave(f saveFacts) (cachedisk.Action, string) {
	if r := f.diskReason(); r != "" {
		return cachedisk.Keep, r
	}
	if r := untrustedReason(f.job, f.jobErr); r != "" {
		return cachedisk.Keep, r
	}
	if f.usage.Size <= 0 || f.usage.Used*100 > f.usage.Size*cacheFullPercent {
		return cachedisk.Reset, fmt.Sprintf("the disk is over %d%% full; raise --docker-disk (and --disk) if this repeats", cacheFullPercent)
	}
	return cachedisk.Save, "trusted job added to the cache"
}

// describeFacts is the state behind a decision, for the console.
func describeFacts(f saveFacts) string {
	s := fmt.Sprintf("base v%d, current v%d, used %d → %d of %d MiB",
		f.base.Version, f.current.Version, f.base.Used>>20, f.usage.Used>>20, f.base.SizeMiB)
	if f.job == nil {
		return s + ", job unknown"
	}
	j := f.job
	return s + fmt.Sprintf(", job %q in %s: %s on %s, %s", j.Name, j.Workflow, orUnknown(j.Event), orUnknown(j.Branch), orUnknown(j.Conclusion))
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// updateCache decides what the finished Runner's copy does to the saved cache,
// does it, and prints why. The sandbox must be gone. ctx is the kill level, so
// a Drain still lets the last job save.
func (p *runner) updateCache(ctx context.Context, l *runnerLog, lease *cachedisk.Lease, name string, id int64, began time.Time) {
	f := saveFacts{
		base: lease.Base, current: p.cache.State(), now: p.con.now(),
		minGrowth: p.cfg.Cache.MinGrowth, saveGap: p.cfg.Cache.SaveGap,
	}
	var err error
	if f.usage, err = lease.Usage(); err != nil {
		l.info("cache: not saved: %v (base v%d, current v%d)", err, f.base.Version, f.current.Version)
		return
	}
	// GitHub is asked only when the answer matters.
	if f.diskReason() == "" {
		f.job, f.jobErr = p.waitJob(ctx, name, id, began)
	}
	var action cachedisk.Action
	var reason string
	start := time.Now()
	err = p.cache.Update(lease, f.usage, func(current cachedisk.State) cachedisk.Action {
		f.current, f.now = current, p.con.now()
		action, reason = decideSave(f)
		return action
	})
	facts := describeFacts(f)
	switch {
	case err != nil:
		l.warn("cache: could not update: %v (%s)", err, facts)
		return
	case action == cachedisk.Keep:
		l.info("cache: not saved: %s (%s)", reason, facts)
		return
	case action == cachedisk.Save:
		l.info("cache: saved v%d in %s: %s (%s)", p.cache.State().Version, time.Since(start).Round(time.Millisecond), reason, facts)
	case action == cachedisk.Reset:
		l.info("cache: reset to empty v%d: %s (%s)", p.cache.State().Version, reason, facts)
	}
	p.cacheChanged()
}

// waitJob asks GitHub for the job Runner name ran, until it is completed or
// jobPollFor has passed. It returns the last answer.
func (p *runner) waitJob(ctx context.Context, name string, id int64, began time.Time) (*github.Job, error) {
	every, limit := p.cfg.jobPollEvery, p.cfg.jobPollFor
	if every == 0 {
		every, limit = jobPollEvery, jobPollFor
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		j, err := p.cfg.GitHub.RunnerJob(ctx, name, id, began)
		if err == nil && j.Status == "completed" {
			return &j, nil
		}
		// Only a job that is not there yet, or not done yet, is worth waiting for.
		if err != nil && !errors.Is(err, github.ErrJobNotFound) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return nil, err
			}
			return &j, nil
		case <-time.After(every):
		}
	}
}

// cacheChanged replaces the idle Runners whose copy is older than the current
// cache, so waiting Runners pick it up. As in a Drain only the DELETE status is
// trusted: success means idle, so the script is cancelled and the Slot refills;
// anything else leaves the Runner alone. A Drain may run at the same time: both
// may delete the same idle Runner, which is harmless, and a Slot whose Runner
// was removed finds the refill context ended and stops.
func (p *runner) cacheChanged() {
	version := p.cache.State().Version
	p.reg.mu.Lock()
	if version <= p.reg.cacheVersion {
		p.reg.mu.Unlock()
		return
	}
	// From here on track refuses older copies, so none slips past this sweep.
	p.reg.cacheVersion = version
	old := map[int]*activeRunner{}
	if !p.reg.draining {
		for n, a := range p.reg.active {
			if a.cache != noCache && a.cache < version {
				old[n] = a
			}
		}
	}
	p.reg.mu.Unlock()

	var wg sync.WaitGroup
	for n, a := range old {
		wg.Go(func() {
			if !p.removeIdle(a) {
				return
			}
			p.con.info(fmt.Sprintf("slot %d", n), "cache: replacing the idle runner; its copy was v%d and v%d is current", a.cache, version)
		})
	}
	wg.Wait()
}

// removeIdle deregisters a and ends its script if GitHub lets go of it.
func (p *runner) removeIdle(a *activeRunner) bool {
	return p.cfg.GitHub.DeleteRunner(context.Background(), a.id) == nil && p.removeDeleted(a)
}

// lineWatch passes everything on to w and calls seen when a line equals line.
type lineWatch struct {
	w    io.Writer
	line string
	seen func()
	part []byte // the start of the current line, no longer than needed
}

func (l *lineWatch) Write(b []byte) (int, error) {
	for _, c := range b {
		switch {
		case c == '\n':
			if string(bytes.TrimSuffix(l.part, []byte("\r"))) == l.line {
				l.seen()
			}
			l.part = l.part[:0]
		case len(l.part) < len(l.line)+2:
			l.part = append(l.part, c)
		}
	}
	return l.w.Write(b)
}

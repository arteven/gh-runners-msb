// Package pool keeps a fixed number of Slots filled with ephemeral Runners.
package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/cachedisk"
	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/guest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/runlog"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

// MsbInstallCmd is how a user installs msb (microsandbox README, v0.8.2). The
// extension itself never installs or upgrades it.
const MsbInstallCmd = "curl -fsSL https://install.microsandbox.dev | sh"

// Config is everything one Pool needs.
type Config struct {
	Slots    int
	Label    string
	Repo     string // shown in the banner: OWNER/REPO
	Identity identity.Pool
	Sizes    spec.Sizes
	Image    string
	// RefreshImage makes the Self-test pull Image with `always`, so a Pool start
	// picks up a re-published tag. Runners always use `if-missing`: they run on
	// whatever the Self-test just pulled. Empty Image means the default image
	// with RefreshImage on; a given Image is used as given.
	RefreshImage bool
	GitHub       github.Port
	// Backend is the resolved msb Backend, shown in the banner. Sandboxes must
	// already be a context pinned to it.
	Backend msbprofile.Backend
	// Plan is the banner's remote plan line; empty on local.
	Plan      string
	Sandboxes *microsandbox.Sandboxes
	Out, Err  io.Writer
	// StateDir holds the per-Pool lock file (identity.StateDir()).
	StateDir string
	// Lock is the Pool's lock when the caller already holds it (AcquireLock).
	// The caller releases it. Nil: Run and Cleanup take and release their own.
	Lock *identity.Lock
	// LogDir is where each Runner's directory goes. Required: Run creates it
	// 0700 when missing and uses it as-is otherwise.
	LogDir string
	// Drain starts a Drain when closed: no refills, idle Runners are removed,
	// and Run waits for busy ones. A nil channel never drains. Cancelling Run's
	// context instead is the kill: running jobs are cancelled too.
	Drain <-chan struct{}
	// Cache turns on the Cache (see cache.go). Nil: off. Local
	// Backend only.
	Cache *CacheConfig

	// Tests only.
	now            func() time.Time
	jobPollEvery   time.Duration // default jobPollEvery and jobPollFor
	jobPollFor     time.Duration
	createWait     time.Duration // default defaultCreateWait
	destroyTimeout time.Duration // default defaultDestroyTimeout
}

const (
	defaultDestroyTimeout = 60 * time.Second
	// copyTimeout bounds the diagnostics copy-out. It is best effort.
	copyTimeout = 20 * time.Second
	// logMaxAge and pruneEvery set retention: this Pool's directories older
	// than logMaxAge are removed at start and every pruneEvery.
	logMaxAge  = 7 * 24 * time.Hour
	pruneEvery = time.Hour
	tailLines  = 40
	// selfTestTimeout bounds the guest script: 90 s for Docker plus the curls,
	// with slack. A hung guest is a failed Self-test, not a hung Pool.
	selfTestTimeout = 3 * time.Minute
)

// Run fills all Slots together and refills each as its Runner exits. It
// returns nil once the Pool has stopped and every Slot has cleaned up, or the
// fatal error that stopped the Pool (see runner.fatal).
//
// There are two stop levels. Closing cfg.Drain is a Drain: nothing refills,
// idle Runners are removed, and a Runner running a job is waited for. Cancelling
// parent kills: running jobs are cancelled and every Runner is cleaned up.
func Run(parent context.Context, cfg Config) error {
	if cfg.Slots < 1 {
		return errors.New("pool needs at least one slot")
	}
	if cfg.createWait == 0 {
		cfg.createWait = defaultCreateWait
	}
	if cfg.destroyTimeout == 0 {
		cfg.destroyTimeout = defaultDestroyTimeout
	}
	if cfg.LogDir == "" {
		return errors.New("pool needs a log directory")
	}
	if cfg.Cache != nil && cfg.Backend.Kind == msbprofile.Remote {
		return errors.New("the cache works on the local Backend only")
	}
	if cfg.Image == "" {
		cfg.Image = spec.DefaultImage
		cfg.RefreshImage = true
	}
	if cfg.Sizes == (spec.Sizes{}) {
		cfg.Sizes = spec.Defaults
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	con := &console{out: cfg.Out, err: cfg.Err, now: now}
	logs, err := runlog.Open(cfg.LogDir)
	if err != nil {
		return err
	}

	// Before anything that can destroy a sandbox: one Pool per Pool ID.
	if cfg.Lock == nil {
		lock, err := AcquireLock(cfg)
		if err != nil {
			return err
		}
		defer lock.Release()
	}

	// kill ends running jobs; ctx, derived from it, only stops refilling (the
	// Drain level). Everything that means "stop refilling" uses ctx.
	kill, cancel := context.WithCancel(parent)
	ctx, stopDrain := context.WithCancel(kill)
	defer stopDrain()
	p := &runner{cfg: cfg, con: con, spec: newSpec(cfg), cancel: cancel, stopDrain: stopDrain, logs: logs}
	// Started before startup Cleanup so a Drain during it is seen. Its Wait is
	// deferred before cancel, so cancel runs first (LIFO) and unblocks it: it
	// cannot print after Run returned.
	var coord sync.WaitGroup
	defer coord.Wait()
	defer cancel()
	select {
	case <-cfg.Drain:
		// Already closed: drain before any startup step, not racing a goroutine.
		p.drain()
	default:
		coord.Go(func() {
			select {
			case <-cfg.Drain:
				p.drain()
			case <-kill.Done():
			}
		})
	}
	p.prune()
	// Startup Cleanup: remove a crashed Pool's leftovers. A Ctrl-C during it is a
	// clean stop once in-flight destroys finish.
	if ctx.Err() == nil {
		res, err := p.cleanup(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if res.found() > 0 {
			con.info("pool", "removed %d leftover sandboxes and %d registrations", res.sandboxes, res.registrations)
		}
	}
	// Prove a Runner can start before filling any Slot. A Ctrl-C during it is a
	// clean stop, with no banner.
	if ctx.Err() == nil {
		if err := p.startSelfTest(ctx); err != nil {
			return err
		}
	}
	// After the Self-test: it needs the image, and a VM of a crashed Pool that
	// might still use an old copy is gone.
	if ctx.Err() == nil {
		p.openCache(ctx)
	}
	// A Drain before the Pool started, or a Ctrl-C during startup, is a clean
	// stop with no banner; a failed removal in the Self-test is not.
	if ctx.Err() != nil {
		return p.fatalErr()
	}
	p.banner()

	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(pruneEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				p.prune()
			}
		}
	})
	for slot := 1; slot <= cfg.Slots; slot++ {
		wg.Go(func() { p.slot(kill, ctx, slot) })
	}
	wg.Wait()
	// A fatal stop returns at once: a hung create must not block exit 1. Startup
	// Cleanup removes what is left.
	if err := p.fatalErr(); err != nil {
		return err
	}
	// Any other stop waits for abandoned creates to be destroyed.
	p.bg.Wait()
	// A parent cancellation (Ctrl-C) is a clean stop; only our own fatal is an error.
	return p.fatalErr()
}

// banner is printed once the Pool has started: after the Self-test, never for
// a Pool that stopped before it got going.
func (p *runner) banner() {
	cfg := p.cfg
	p.con.info("pool", "Maintaining %d slots for %s; label %s", cfg.Slots, cfg.Repo, cfg.Label)
	p.con.info("pool", "backend: %s", cfg.Backend)
	if cfg.Plan != "" {
		p.con.info("pool", "%s", cfg.Plan)
	}
}

// newSpec picks the sandbox spec for the Backend. The zero Kind is local.
func newSpec(cfg Config) spec.Spec {
	if cfg.Backend.Kind == msbprofile.Remote {
		return spec.Remote(cfg.Sizes, cfg.Image, cfg.Identity.ID)
	}
	return spec.Local(cfg.Sizes, cfg.Image, cfg.Identity.ID)
}

type runner struct {
	cfg    Config
	con    *console
	spec   spec.Spec
	cancel context.CancelFunc // kill
	// stopDrain ends the context that keeps Slots filling.
	stopDrain context.CancelFunc
	logs      *runlog.Root
	cache     *cachedisk.Store // nil without a usable cache

	// reg is the running Runners, which a Drain or a save of the Cache sweeps.
	reg registry

	// bg tracks abandoned creates and their destroys, so a stop can wait for them.
	bg sync.WaitGroup

	fatalMu sync.Mutex
	stopErr error
}

// prune applies retention to this Pool's log directories. Failures are only
// warnings: stale logs must never stop the Pool.
func (p *runner) prune() {
	if _, err := runlog.Prune(p.logs.Dir(), p.cfg.Identity.Prefix(), logMaxAge, p.con.now()); err != nil {
		p.con.warn("pool", "prune logs: %v", err)
	}
}

// runnerLog is one Runner's event log: every line goes to the console and to
// that Runner's host.log, in the same format. It is used only from the
// Runner's own goroutine, so host needs no extra locking (console has its own).
type runnerLog struct {
	con  *console
	who  string
	host io.Writer
}

func (l *runnerLog) info(format string, args ...any) {
	l.con.info(l.who, format, args...)
	l.con.line(l.host, l.who, format, args...)
}

// warnFileOnly records a line in host.log only. The caller returns the error,
// and the Slot loop prints it on the console.
func (l *runnerLog) warnFileOnly(format string, args ...any) {
	l.con.line(l.host, l.who, format, args...)
}

func (l *runnerLog) warn(format string, args ...any) {
	l.con.warn(l.who, format, args...)
	l.con.line(l.host, l.who, format, args...)
}

// copyDiagnostics best-effort copies dockerd.log and _diag out of sb into the
// Runner's directory. It uses its own 20 s context, not the Pool's, so it also
// runs after Ctrl-C. Anything that goes wrong is one warning; whatever was
// extracted is kept.
func (p *runner) copyDiagnostics(l *runnerLog, rd *runlog.Runner, sb *microsandbox.Sandbox) {
	ctx, cancel := context.WithTimeout(context.Background(), copyTimeout)
	defer cancel()
	pr, pw := io.Pipe()
	var extractErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		extractErr = rd.ExtractDiagnostics(pr)
		// Unblock the guest side if extraction stopped early.
		pr.CloseWithError(errors.New("extraction stopped"))
	}()
	copyErr := guest.CopyDiagnostics(ctx, sb, pw, l.host)
	pw.CloseWithError(copyErr)
	<-done
	if err := errors.Join(copyErr, extractErr); err != nil {
		l.warn("copy diagnostics from %s: %v", sb.Name(), err)
	}
}

// dockerLoopMiB is the size of the loop-mounted docker file the guest script
// makes, or 0 when the Backend mounts a volume instead.
func (p *runner) dockerLoopMiB() uint32 {
	if p.spec.DockerLoop {
		return p.spec.DockerMiB
	}
	return 0
}

// fatal stops every Slot, and Run returns err once they have cleaned up. The
// first call wins. The error is kept here rather than as the context's cause: a
// parent cancellation that came first would otherwise hide a removal that
// failed during the stop.
func (p *runner) fatal(err error) {
	p.fatalMu.Lock()
	if p.stopErr == nil {
		p.stopErr = err
	}
	p.fatalMu.Unlock()
	p.cancel()
}

// fatalErr is the error that stopped the Pool, or nil if it was not fatal.
func (p *runner) fatalErr() error {
	p.fatalMu.Lock()
	defer p.fatalMu.Unlock()
	return p.stopErr
}

// slot keeps one Slot filled until ctx (the Drain level) ends.
func (p *runner) slot(kill, ctx context.Context, n int) {
	who := fmt.Sprintf("slot %d", n)
	var b backoff
	useCache := true
	blame := cacheBlame{failed: noCache}
	for ctx.Err() == nil {
		start := time.Now()
		res := p.iterate(kill, ctx, n, who, useCache)
		// A failed Runner that had a cache copy may have failed because of it:
		// the next one goes without, and the one after tries the cache again.
		if blame.after(res, useCache) {
			p.dropCache(who, res.cache)
		}
		useCache = res.err == nil || res.cache == noCache
		switch {
		case ctx.Err() != nil:
			return
		case res.err == nil:
			b.success()
		default:
			delay, first := b.failure(time.Since(start))
			p.reportFailure(who, res, delay, first)
			select {
			case <-ctx.Done():
			case <-time.After(delay):
			}
		}
	}
}

// attempt is how one iteration ended. err is nil for a clean end (a Runner
// that exited 0, or a stop).
type attempt struct {
	err  error
	dir  string   // the Runner's log directory; empty if none was made
	tail []string // the last lines of its host.log
	// cache is, for a failure, the version of the Runner's copy of the Cache, or
	// noCache.
	cache int64
}

// reportFailure prints one line for a failed Runner, with the reason and its
// log directory, and the tail of host.log only for the first failure of a
// streak: a permanent error must not repeat it on every retry.
func (p *runner) reportFailure(who string, res attempt, delay time.Duration, first bool) {
	logs := ""
	if res.dir != "" {
		logs = fmt.Sprintf(" (logs: %s)", res.dir)
	}
	p.con.warn(who, "%v%s; retrying in %s", res.err, logs, delay.Round(100*time.Millisecond))
	if first {
		for _, line := range res.tail {
			p.con.warn(who, "  | %s", line)
		}
	}
}

// iterate is one Runner's life: create, register, run, copy out diagnostics,
// destroy, deregister. ctx ends on a Drain and abandons the create and skips
// the JIT; kill ends the running job.
// useCache is whether to try the Cache, when the Pool has one.
func (p *runner) iterate(kill, ctx context.Context, n int, who string, useCache bool) attempt {
	name := p.cfg.Identity.RunnerName(n)

	// Opened before Create, so a create error is recorded too. If it cannot be
	// made nothing has been created yet, and the Slot retries.
	rd, err := p.logs.Runner(name)
	if err != nil {
		return attempt{err: fmt.Errorf("log directory for %s: %w", name, err), cache: noCache}
	}
	// rd is closed, and the cache copy deleted, here unless an abandoned create
	// took them over (see create).
	owned := true
	defer func() {
		if owned {
			rd.Close()
		}
	}()
	// The tail sees every host.log line, so it is exactly the file's tail: it
	// also covers create, JIT and abandon failures, not only script output.
	logs := &tail{n: tailLines}
	l := &runnerLog{con: p.con, who: who, host: io.MultiWriter(rd.Host, logs)}
	var lease *cachedisk.Lease
	if useCache {
		lease = p.leaseCache(l, name)
	}
	defer func() {
		if owned {
			releaseCache(l, lease)
		}
	}()
	fail := func(err error) attempt {
		version := int64(noCache)
		if lease != nil {
			version = lease.Base.Version
		}
		return attempt{err: err, dir: rd.Dir, tail: logs.Lines(), cache: version}
	}

	sb, abandoned, err := p.create(ctx, l, rd, lease, name)
	if abandoned {
		owned = false
		if ctx.Err() != nil {
			return attempt{}
		}
		return fail(err)
	}
	if err != nil {
		// Backstop for the CLI's pre-check: msb vanished after it passed.
		if microsandbox.IsKind(err, microsandbox.ErrRuntimeNotInstalled) {
			p.fatal(fmt.Errorf("msb is not installed; install it with: %s", MsbInstallCmd))
		}
		err = fmt.Errorf("create %s: %w", name, err)
		l.warnFileOnly("%v", err)
		return fail(err)
	}

	var runnerID int64
	var code int
	var runErr error
	var stopped string // why the Backend ended the sandbox, when it did
	// runCtx ends the job: on a kill, or when the Drain sweep finds this Runner
	// idle. It stays valid after guest.Run so the checks below can read it.
	runCtx, cancelRun := context.WithCancel(kill)
	defer cancelRun()
	deleted := false  // a sweep already deregistered this Runner
	oldCache := false // the cache changed before this Runner started
	ran := false      // the guest script was started
	var diskReady atomic.Bool
	var began time.Time
	cacheDir, cacheVersion := "", int64(noCache)
	if lease != nil {
		cacheDir, cacheVersion = spec.CacheMount, lease.Base.Version
	}
	if ctx.Err() == nil {
		var jit github.JITConfig
		// On kill, not ctx: a JIT aborted mid-flight would lose the runner ID
		// that has to be deleted.
		jit, runErr = p.cfg.GitHub.GenerateJITConfig(kill, name, []string{"self-hosted", p.cfg.Label})
		if runErr == nil {
			runnerID = jit.RunnerID
			// A Drain that began meanwhile skips the run: the Runner never
			// started, so the normal cleanup below removes it.
			err := p.track(n, runnerID, cacheVersion, cancelRun)
			oldCache = errors.Is(err, errOldCache)
			if err == nil {
				ran = true
				l.info("runner %s started", name)
				began = time.Now()
				out := &lineWatch{line: guest.JobOver, seen: func() { p.markFinishing(n) },
					w: &lineWatch{line: guest.DiskReady, seen: func() { diskReady.Store(true) }, w: l.host}}
				code, runErr = guest.Run(runCtx, sb, jit.Encoded, p.dockerLoopMiB(), cacheDir, p.cfg.Repo, out)
				deleted = p.untrack(n)
				// Ask before destroy, which erases the evidence. Only for an
				// abnormal end of the guest script, not for JIT or create errors.
				if (runErr != nil || code != 0) && runCtx.Err() == nil {
					stopped = p.probeStop(sb, time.Since(began))
				}
			}
		}
	}
	if runErr != nil {
		l.warnFileOnly("%v", runErr)
	}

	// Explicit order, not defers (LIFO would reverse it): copy the evidence out
	// while the VM exists, destroy it, then deregister. All use non-cancelled
	// contexts so Ctrl-C leaks nothing.
	p.copyDiagnostics(l, rd, sb)
	destroyed := p.destroy(l, sb)
	if !deleted {
		p.deregister(l, runnerID)
	}
	if lease != nil && ran && !deleted {
		switch {
		case !destroyed || runErr != nil || code != 0 || runCtx.Err() != nil:
			l.info("cache: not saved: the runner did not end cleanly (base v%d)", cacheVersion)
		case !diskReady.Load():
			l.info("cache: not saved: the disk could not be prepared; see the runner's log (base v%d)", cacheVersion)
		default:
			p.updateCache(kill, l, lease, name, runnerID, began)
		}
	}

	switch {
	case deleted, oldCache:
		// Idle: removed by a Drain, or to be replaced by one with the current
		// cache. Not a failure, so there is no backoff.
		return attempt{}
	case runErr != nil:
		return fail(withReason(runErr, stopped))
	case runCtx.Err() != nil, !ran && ctx.Err() != nil:
		// A kill, an idle Runner the Drain removed, or a Runner a Drain
		// stopped before it started.
		return attempt{}
	case code == 0:
		if ctx.Err() != nil {
			l.info("runner finished")
		} else {
			l.info("runner finished; replacing VM")
		}
		return attempt{}
	default:
		// An error, so the Slot backs off: a Runner that dies at once must not
		// turn the Slot into a hot create loop.
		err := withReason(fmt.Errorf("runner exited with status %d", code), stopped)
		l.warnFileOnly("%v", err)
		return fail(err)
	}
}

// createError marks a Self-test failure in Create itself (for example a failed
// image pull), as opposed to a sandbox that started and then failed its checks.
type createError struct{ err error }

func (e *createError) Error() string { return e.err.Error() }
func (e *createError) Unwrap() error { return e.err }

// imageCached reports whether image is in the local msb image cache. Any error
// counts as "not cached", so a surprise can only make startup stricter.
//
// Image.Get is a package-level SDK call with no context parameter to pin, so it
// resolves against msb's ambient local context (the default msb home), the same
// one the pinned LocalContext uses. That bends the "no package-level SDK calls"
// rule in pinBackend, which is acceptable here: it runs once, only for the local
// Backend, and a wrong answer only changes how a refresh failure is reported.
func imageCached(ctx context.Context, image string) bool {
	_, err := microsandbox.Image.Get(ctx, image)
	return err == nil
}

// startSelfTest runs the Self-test, refreshing the image first when asked.
//
// With RefreshImage the Self-test's create uses pull policy `always`. If that
// create fails on the local Backend, the cache decides: a cached image gets a
// warning and one more Self-test with `if-missing`; an uncached one is a startup
// error. A create that succeeded but whose guest script failed is not retried:
// the image is broken, not stale. On a remote Backend the pull is server-side,
// so a failed pull is just a failed Self-test.
func (p *runner) startSelfTest(ctx context.Context) error {
	if !p.cfg.RefreshImage {
		return p.selfTest(ctx, p.spec)
	}
	local := p.cfg.Backend.Kind == msbprofile.Local
	cached := local && imageCached(ctx, p.cfg.Image) // before the always create
	st := p.spec
	st.PullPolicy = microsandbox.PullPolicyAlways
	err := p.selfTest(ctx, st)
	// The create runs under WithoutCancel, so a Ctrl-C during a slow pull only
	// shows up here. It is a clean stop: no not-cached error, no second Self-test.
	if err != nil && ctx.Err() != nil {
		return nil
	}
	var ce *createError
	if err == nil || !local || !errors.As(err, &ce) {
		return err
	}
	if !cached {
		return fmt.Errorf("cannot pull Runner image %s and it is not in the local image cache: %w", p.cfg.Image, ce.err)
	}
	p.con.warn("pool", "could not refresh %s: %v; using the cached image", p.cfg.Image, ce.err)
	return p.selfTest(ctx, p.spec)
}

// withReason appends the Backend's stop reason to err; one line per failed
// Runner is what the Slot logs.
func withReason(err error, reason string) error {
	if reason == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, reason)
}

// selfTest runs the Self-test in one unregistered sandbox built exactly like a
// Runner (same image, sizes and network policy) from s. It returns nil when ctx
// ended first (Ctrl-C), and otherwise an error unless every check passed.
func (p *runner) selfTest(ctx context.Context, s spec.Spec) error {
	const who = "pool"
	// Slots count from 1, so slot 0 is never a Runner. The name carries the Pool
	// prefix, so startup Cleanup removes it if the Pool crashed mid-Self-test.
	name := p.cfg.Identity.RunnerName(0)
	rd, err := p.logs.Runner(name)
	if err != nil {
		return fmt.Errorf("self-test failed: log directory for %s: %w", name, err)
	}
	defer rd.Close()
	l := &runnerLog{con: p.con, who: who, host: rd.Host}
	l.info("self-test: starting (image %s, pull policy %s)", s.Image, s.PullPolicy)

	// Never cancel a create: superradcompany/microsandbox#1687.
	sb, err := p.cfg.Sandboxes.Create(context.WithoutCancel(ctx), name, s.Options()...)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrRuntimeNotInstalled) {
			return fmt.Errorf("msb is not installed; install it with: %s", MsbInstallCmd)
		}
		err = fmt.Errorf("self-test failed: create %s (logs: %s): %w", name, rd.Dir, err)
		l.warnFileOnly("%v", err)
		return &createError{err}
	}
	// Copy out before destroy: on a failure dockerd.log is the evidence.
	defer func() {
		p.copyDiagnostics(l, rd, sb)
		p.destroy(l, sb)
	}()

	logs := &tail{n: tailLines}
	runCtx, cancel := context.WithTimeout(ctx, selfTestTimeout)
	defer cancel()
	code, err := guest.SelfTest(runCtx, sb, p.dockerLoopMiB(), io.MultiWriter(rd.Host, logs))
	if ctx.Err() != nil {
		return nil
	}
	if err == nil && code == 0 {
		l.info("self-test passed")
		return nil
	}
	for _, line := range logs.Lines() {
		p.con.warn(who, "  | %s", line)
	}
	if err != nil {
		err = fmt.Errorf("self-test failed (logs: %s): %w", rd.Dir, err)
	} else {
		err = fmt.Errorf("self-test failed: script exited with status %d (logs: %s)", code, rd.Dir)
	}
	l.warnFileOnly("%v", err)
	return err
}

// destroy removes sb within destroyTimeout. A failed removal (anything but
// not-found, a timeout included) stops the Pool: a sandbox that cannot be
// removed would pile up replacement VMs. One rule here covers the Slot, the
// Self-test and abandoned creates. It reports whether sb is gone.
func (p *runner) destroy(l *runnerLog, sb *microsandbox.Sandbox) bool {
	if err := p.destroyOne(sb); err != nil {
		l.warn("destroy %s: %v", sb.Name(), err)
		p.fatal(fmt.Errorf("could not remove sandbox %s: %w", sb.Name(), err))
		return false
	}
	return true
}

// destroyOne destroys and closes sb on a non-cancellable, bounded context, so a
// signal never aborts it. A sandbox that is already gone counts as destroyed.
func (p *runner) destroyOne(sb *microsandbox.Sandbox) error {
	// Cleanup builds its runner without Run's defaults, so a zero timeout here
	// would expire at once.
	timeout := p.cfg.destroyTimeout
	if timeout == 0 {
		timeout = defaultDestroyTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	defer sb.Close()
	if err := sb.Destroy(ctx); err != nil && !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		return err
	}
	return nil
}

func (p *runner) deregister(l *runnerLog, id int64) {
	if id == 0 {
		return
	}
	// The port applies its own 30 s timeout.
	if err := p.cfg.GitHub.DeleteRunner(context.Background(), id); err != nil {
		l.warn("deregister runner %d: %v", id, err)
	}
}

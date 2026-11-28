// Package pool keeps a fixed number of Slots filled with ephemeral Runners.
package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/guest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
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
	GitHub   github.Port
	// Backend is the resolved msb Backend, shown in the banner. Sandboxes must
	// already be a context pinned to it.
	Backend   msbprofile.Backend
	Sandboxes *microsandbox.Sandboxes
	Out, Err  io.Writer
	// RetryDelay is the fixed wait after a failed iteration (default 5 s).
	RetryDelay time.Duration

	now func() time.Time // tests only
}

const (
	destroyTimeout = 60 * time.Second
	tailLines      = 40
	// selfTestTimeout bounds the guest script: 90 s for Docker plus the curls,
	// with slack. A hung guest is a failed Self-test, not a hung Pool.
	selfTestTimeout = 3 * time.Minute
)

// Run fills all Slots together and refills each as its Runner exits. It
// returns nil once ctx is cancelled and every Slot has cleaned up, or the
// fatal error that stopped the Pool (see runner.fatal).
func Run(parent context.Context, cfg Config) error {
	if cfg.Slots < 1 {
		return errors.New("pool needs at least one slot")
	}
	if cfg.RetryDelay == 0 {
		cfg.RetryDelay = 5 * time.Second
	}
	if cfg.Image == "" {
		cfg.Image = spec.DefaultImage
	}
	if cfg.Sizes == (spec.Sizes{}) {
		cfg.Sizes = spec.Defaults
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	con := &console{out: cfg.Out, err: cfg.Err, now: now}

	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	p := &runner{cfg: cfg, con: con, spec: newSpec(cfg), cancel: cancel}
	// Prove a Runner can start before filling any Slot. A Ctrl-C during it is a
	// clean stop, with no banner.
	if ctx.Err() == nil {
		if err := p.selfTest(ctx); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
	}
	con.info("pool", "Maintaining %d slots for %s; label %s", cfg.Slots, cfg.Repo, cfg.Label)
	con.info("pool", "backend: %s", cfg.Backend)

	var wg sync.WaitGroup
	for slot := 1; slot <= cfg.Slots; slot++ {
		wg.Go(func() { p.slot(ctx, slot) })
	}
	wg.Wait()
	// A parent cancellation (Ctrl-C) is a clean stop; only our own fatal is an error.
	var f *fatalError
	if errors.As(context.Cause(ctx), &f) {
		return f.err
	}
	return nil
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
	cancel context.CancelCauseFunc
}

// dockerLoopMiB is the size of the loop-mounted docker file the guest script
// makes, or 0 when the Backend mounts a volume instead.
func (p *runner) dockerLoopMiB() uint32 {
	if p.spec.DockerLoop {
		return p.spec.DockerMiB
	}
	return 0
}

// fatalError marks the cause of a Pool-wide stop, so Run can tell it from a
// parent cancellation.
type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }
func (e *fatalError) Unwrap() error { return e.err }

// fatal stops every Slot, and Run returns err once they have cleaned up. The
// first call wins.
func (p *runner) fatal(err error) { p.cancel(&fatalError{err}) }

func (p *runner) slot(ctx context.Context, n int) {
	who := fmt.Sprintf("slot %d", n)
	for ctx.Err() == nil {
		if err := p.iterate(ctx, n, who); err != nil && ctx.Err() == nil {
			p.con.warn(who, "%v; retrying in %s", err, p.cfg.RetryDelay)
			select {
			case <-ctx.Done():
			case <-time.After(p.cfg.RetryDelay):
			}
		}
	}
}

// iterate is one Runner's life: create, register, run, destroy, deregister.
func (p *runner) iterate(ctx context.Context, n int, who string) error {
	name := p.cfg.Identity.RunnerName(n)

	// Never cancel a create: superradcompany/microsandbox#1687. Abandoned
	// creates are handled by a later ticket (#36).
	sb, err := p.cfg.Sandboxes.Create(context.WithoutCancel(ctx), name, p.spec.Options()...)
	if err != nil {
		// Backstop for the CLI's pre-check: msb vanished after it passed.
		if microsandbox.IsKind(err, microsandbox.ErrRuntimeNotInstalled) {
			p.fatal(fmt.Errorf("msb is not installed; install it with: %s", MsbInstallCmd))
		}
		return fmt.Errorf("create %s: %w", name, err)
	}

	var runnerID int64
	var code int
	var runErr error
	var stopped string // why the Backend ended the sandbox, when it did
	logs := &tail{n: tailLines}
	if ctx.Err() == nil {
		var jit github.JITConfig
		jit, runErr = p.cfg.GitHub.GenerateJITConfig(ctx, name, []string{"self-hosted", p.cfg.Label})
		if runErr == nil {
			runnerID = jit.RunnerID
			p.con.info(who, "runner %s started", name)
			began := time.Now()
			code, runErr = guest.Run(ctx, sb, jit.Encoded, p.dockerLoopMiB(), logs)
			// Ask before destroy, which erases the evidence. Only for an
			// abnormal end of the guest script, not for JIT or create errors.
			if (runErr != nil || code != 0) && ctx.Err() == nil {
				stopped = p.probeStop(sb, time.Since(began))
			}
		}
	}

	// Explicit order, not defers (LIFO would reverse it): destroy the VM,
	// then deregister. Both use non-cancelled contexts so Ctrl-C leaks nothing.
	p.destroy(who, sb)
	p.deregister(who, runnerID)

	switch {
	case runErr != nil:
		return withReason(runErr, stopped)
	case ctx.Err() != nil:
		return nil
	case code == 0:
		p.con.info(who, "runner finished; replacing VM")
	default:
		for _, l := range logs.Lines() {
			p.con.warn(who, "  | %s", l)
		}
		// An error, so the slot waits RetryDelay: a Runner that dies at once
		// must not turn the Slot into a hot create loop.
		return withReason(fmt.Errorf("runner exited with status %d", code), stopped)
	}
	return nil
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
// Runner (same image, sizes and network policy). It returns nil when ctx ended
// first (Ctrl-C), and otherwise an error unless every check passed.
func (p *runner) selfTest(ctx context.Context) error {
	const who = "pool"
	// Slots count from 1, so slot 0 is never a Runner. The name carries the Pool
	// prefix, so startup Cleanup removes it if the Pool crashed mid-Self-test.
	name := p.cfg.Identity.RunnerName(0)
	p.con.info(who, "self-test: starting")

	// Never cancel a create: superradcompany/microsandbox#1687.
	sb, err := p.cfg.Sandboxes.Create(context.WithoutCancel(ctx), name, p.spec.Options()...)
	if err != nil {
		if microsandbox.IsKind(err, microsandbox.ErrRuntimeNotInstalled) {
			return fmt.Errorf("msb is not installed; install it with: %s", MsbInstallCmd)
		}
		return fmt.Errorf("self-test failed: create %s: %w", name, err)
	}
	defer p.destroy(who, sb)

	logs := &tail{n: tailLines}
	runCtx, cancel := context.WithTimeout(ctx, selfTestTimeout)
	defer cancel()
	code, err := guest.SelfTest(runCtx, sb, p.dockerLoopMiB(), logs)
	if ctx.Err() != nil {
		return nil
	}
	if err == nil && code == 0 {
		p.con.info(who, "self-test passed")
		return nil
	}
	for _, l := range logs.Lines() {
		p.con.warn(who, "  | %s", l)
	}
	if err != nil {
		return fmt.Errorf("self-test failed: %w", err)
	}
	return fmt.Errorf("self-test failed: script exited with status %d", code)
}

func (p *runner) destroy(who string, sb *microsandbox.Sandbox) {
	ctx, cancel := context.WithTimeout(context.Background(), destroyTimeout)
	defer cancel()
	if err := sb.Destroy(ctx); err != nil && !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		p.con.warn(who, "destroy %s: %v", sb.Name(), err)
	}
	sb.Close()
}

func (p *runner) deregister(who string, id int64) {
	if id == 0 {
		return
	}
	// The port applies its own 30 s timeout.
	if err := p.cfg.GitHub.DeleteRunner(context.Background(), id); err != nil {
		p.con.warn(who, "deregister runner %d: %v", id, err)
	}
}

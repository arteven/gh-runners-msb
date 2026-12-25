package pool

import (
	"context"
	"fmt"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/cachedisk"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/runlog"
)

const (
	// defaultCreateWait is how long a Slot waits for a create before it stops
	// waiting and backs off.
	defaultCreateWait = 10 * time.Minute
	// notFoundRetry is the pause before looking a second time for the sandbox of
	// a failed create: it may not be visible yet.
	notFoundRetry = time.Second
	// lookupTimeout bounds one lookup of that sandbox.
	lookupTimeout = 30 * time.Second
)

// created is the outcome of one Create call.
type created struct {
	sb  *microsandbox.Sandbox
	err error
}

// create makes the sandbox name in the background and waits for it for at most
// createWait, or until ctx ends. abandoned is true when it stopped waiting: the
// create goes on, and settle destroys whatever it leaves once it returns. The
// settle goroutine then owns rd and lease (nil without a cache) and closes and
// releases them, so the caller must not.
func (p *runner) create(ctx context.Context, l *runnerLog, rd *runlog.Runner, lease *cachedisk.Lease, name string) (sb *microsandbox.Sandbox, abandoned bool, err error) {
	s := p.spec
	if lease != nil {
		s.CacheImage = lease.Path
	}
	// Unbuffered on purpose: once the Slot closes abandon it never receives
	// again, so the goroutine is certain to take the settle branch. No race, no
	// mutex.
	res := make(chan created)
	abandon := make(chan struct{})
	p.bg.Go(func() {
		// Never cancel a create: superradcompany/microsandbox#1687.
		sb, err := p.cfg.Sandboxes.Create(context.Background(), name, s.Options()...)
		select {
		case res <- created{sb, err}:
		case <-abandon:
			p.settle(l, rd, name, sb, err)
			releaseCache(l, lease)
		}
	})

	timer := time.NewTimer(p.cfg.createWait)
	defer timer.Stop()
	select {
	case r := <-res:
		return r.sb, false, r.err
	case <-timer.C:
		err = fmt.Errorf("create %s: no result after %s; abandoned, it will be destroyed when it returns", name, p.cfg.createWait)
	case <-ctx.Done():
		err = fmt.Errorf("create %s: stopped waiting; it will be destroyed when it returns", name)
	}
	// Before the handoff: afterwards settle owns the log and may close it.
	l.warnFileOnly("%v", err)
	close(abandon)
	return nil, true, err
}

// settle finishes an abandoned create once it returns: a sandbox it made is
// destroyed, and after an error the sandbox is looked up by name and destroyed
// only if it carries this Pool's label. It closes rd.
func (p *runner) settle(l *runnerLog, rd *runlog.Runner, name string, sb *microsandbox.Sandbox, createErr error) {
	defer rd.Close()
	if createErr == nil {
		// No Runner ever ran in it, so there is nothing to copy out.
		l.warn("abandoned create of %s returned; destroying it", name)
		p.destroy(l, sb)
		return
	}
	l.warn("abandoned create of %s failed: %v", name, createErr)
	found, err := p.lookup(name)
	if err != nil {
		// Not a failed removal, so not fatal.
		l.warn("look up %s: %v", name, err)
		return
	}
	if found == nil {
		l.warn("no sandbox %s to remove", name)
		return
	}
	cfg, err := found.Config(context.Background())
	if err != nil {
		l.warn("inspect %s: %v", name, err)
		found.Close()
		return
	}
	if cfg.Spec.Labels[identity.LabelKey] != p.cfg.Identity.ID {
		l.warn("leaving %s: it does not carry this Pool's label", name)
		found.Close()
		return
	}
	p.destroy(l, found)
}

// lookup finds a sandbox by name, looking a second time after notFoundRetry. It
// returns nil when there is none.
func (p *runner) lookup(name string) (*microsandbox.Sandbox, error) {
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
		sb, err := p.cfg.Sandboxes.Get(ctx, name)
		cancel()
		switch {
		case err == nil:
			return sb, nil
		case !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound):
			return nil, err
		case attempt == 1:
			return nil, nil
		}
		time.Sleep(notFoundRetry)
	}
}

package pool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/identity"
)

// AcquireLock takes the Pool's lock, or returns the "already running" error.
// It uses cfg's StateDir, Identity, Repo and Label. The `up` and `cleanup` verbs
// call it right after flag validation and hand the lock to Run or Cleanup in
// Config.Lock; Run and Cleanup take their own when Config.Lock is nil.
func AcquireLock(cfg Config) (*identity.Lock, error) {
	if cfg.StateDir == "" {
		return nil, errors.New("pool needs a state directory for its lock")
	}
	l, err := identity.AcquireLock(cfg.StateDir, cfg.Identity.ID)
	var le *identity.LockedError
	if errors.As(err, &le) {
		return nil, lockedMessage(cfg, le)
	}
	if err != nil {
		return nil, fmt.Errorf("lock Pool %s: %w", cfg.Identity.ID, err)
	}
	return l, nil
}

func lockedMessage(cfg Config, le *identity.LockedError) error {
	pid := "pid unknown"
	if le.PID > 0 {
		pid = fmt.Sprintf("pid %d", le.PID)
	}
	return fmt.Errorf("another Pool for %s / label %s is already running (%s)", cfg.Repo, cfg.Label, pid)
}

// Cleanup removes this Pool ID's leftover sandboxes and Runner registrations
// on the pinned Backend, holding the Pool lock throughout. It uses Config's
// Repo, Label, Identity, Backend, Sandboxes, GitHub, StateDir and Out/Err;
// the rest is ignored.
func Cleanup(ctx context.Context, cfg Config) error {
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	con := &console{out: cfg.Out, err: cfg.Err, now: now}
	if cfg.Lock == nil {
		lock, err := AcquireLock(cfg)
		if err != nil {
			return err
		}
		defer lock.Release()
	}

	const who = "pool"
	con.info(who, "cleanup: Pool %s for %s; label %s", cfg.Identity.ID, cfg.Repo, cfg.Label)
	con.info(who, "backend: %s", cfg.Backend)
	p := &runner{cfg: cfg, con: con}
	res, err := p.cleanup(ctx)
	if err != nil {
		return err
	}
	if res.found() == 0 {
		con.info(who, "nothing to clean")
		return nil
	}
	con.info(who, "cleaned Pool %s (%s / label %s) on %s: %d sandboxes destroyed, %d registrations deleted",
		cfg.Identity.ID, cfg.Repo, cfg.Label, cfg.Backend.Kind, res.sandboxes, res.registrations)
	return nil
}

// cleanupResult counts what a cleanup found and what it removed. Found counts
// leftovers whether or not removing them worked.
type cleanupResult struct {
	sandboxes, registrations           int // removed
	sandboxesFound, registrationsFound int
}

func (r cleanupResult) found() int { return r.sandboxesFound + r.registrationsFound }

// cleanup destroys every sandbox of this Pool, then deletes its Runner
// registrations. The caller holds the Pool lock. If any sandbox survives it
// stops before touching registrations: that sandbox may still be running its
// registered Runner. Failing to list or delete registrations is only logged.
// A cancelled ctx starts no further work; in-flight destroys finish.
func (p *runner) cleanup(ctx context.Context) (res cleanupResult, err error) {
	const who = "pool"
	owned, err := p.listOwned(ctx)
	if err != nil {
		return res, err
	}
	res.sandboxesFound = len(owned)

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed []string
	)
	for _, sb := range owned {
		if ctx.Err() != nil {
			sb.Close()
			continue
		}
		wg.Go(func() {
			derr := p.destroyOne(sb)
			mu.Lock()
			defer mu.Unlock()
			if derr != nil {
				failed = append(failed, sb.Name())
				p.con.warn(who, "destroy %s: %v", sb.Name(), derr)
			} else {
				res.sandboxes++
			}
		})
	}
	wg.Wait()
	if len(failed) > 0 {
		slices.Sort(failed)
		return res, fmt.Errorf("could not destroy leftover sandboxes: %s; re-run to retry", strings.Join(failed, ", "))
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	runners, err := p.cfg.GitHub.ListRunners(ctx)
	if err != nil {
		p.con.warn(who, "skipping registration cleanup: %v", err)
		return res, nil
	}
	for _, r := range runners {
		if !p.cfg.Identity.Owns(r.Name) {
			continue
		}
		res.registrationsFound++
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if derr := p.cfg.GitHub.DeleteRunner(ctx, r.ID); derr != nil {
			p.con.warn(who, "delete registration %s (%d): %v", r.Name, r.ID, derr)
			continue
		}
		res.registrations++
	}
	return res, nil
}

// listOwned returns open handles to this Pool's sandboxes on the pinned
// Backend: the Pool label narrows the list, the name prefix confirms it. The
// caller must Close every handle.
func (p *runner) listOwned(ctx context.Context) ([]*microsandbox.Sandbox, error) {
	var owned []*microsandbox.Sandbox
	labels := microsandbox.WithListLabels(map[string]string{identity.LabelKey: p.cfg.Identity.ID})
	opts := []microsandbox.SandboxListOption{labels}
	for {
		page, err := p.cfg.Sandboxes.List(ctx, opts...)
		if err != nil {
			for _, sb := range owned {
				sb.Close()
			}
			return nil, fmt.Errorf("list sandboxes: %w", err)
		}
		for _, sb := range page.Sandboxes {
			if p.cfg.Identity.Owns(sb.Name()) {
				owned = append(owned, sb)
			} else {
				sb.Close()
			}
		}
		if page.NextCursor == nil {
			return owned, nil
		}
		opts = []microsandbox.SandboxListOption{labels, microsandbox.WithListCursor(*page.NextCursor)}
	}
}

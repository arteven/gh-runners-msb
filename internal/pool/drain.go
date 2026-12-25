package pool

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/arteven/gh-runners-msb/internal/github"
)

// activeRunner is a Runner whose guest script is running, as the Drain sweep
// sees it.
type activeRunner struct {
	id      int64
	cancel  context.CancelFunc // ends the guest script
	deleted bool               // a sweep already deregistered it
	cache   int64              // version its cache copy is based on, or noCache
}

// registry is the Runners a Drain has to look at, and whether one has started.
// One mutex covers both, so a Slot either lands in the sweep's snapshot or
// learns from track that the Drain has begun.
type registry struct {
	mu       sync.Mutex
	active   map[int]*activeRunner
	draining bool
	// cacheVersion is the current cache (up --cache): a Runner with a copy of an
	// older one must not start.
	cacheVersion int64
}

var (
	errDraining = errors.New("a Drain has started")
	errOldCache = errors.New("the cache changed while the Runner was being created")
)

// track registers Slot n's running Runner; cache is the version of its cache
// copy, or noCache. It returns an error when a Drain has already started or that
// version is no longer current: the Slot must not run the script. The Runner
// never started, so it is idle, and the normal destroy and deregister path
// removes it.
func (p *runner) track(n int, id, cache int64, cancel context.CancelFunc) error {
	p.reg.mu.Lock()
	defer p.reg.mu.Unlock()
	if p.reg.draining {
		return errDraining
	}
	if cache != noCache && cache < p.reg.cacheVersion {
		return errOldCache
	}
	if p.reg.active == nil {
		p.reg.active = map[int]*activeRunner{}
	}
	p.reg.active[n] = &activeRunner{id: id, cancel: cancel, cache: cache}
	return nil
}

// untrack forgets Slot n's Runner after its script returned. deleted reports
// that a sweep already deregistered it, so the caller must not.
func (p *runner) untrack(n int) (deleted bool) {
	p.reg.mu.Lock()
	defer p.reg.mu.Unlock()
	if a := p.reg.active[n]; a != nil {
		deleted = a.deleted
	}
	delete(p.reg.active, n)
	return deleted
}

// isDraining reports whether a Drain has started.
func (p *runner) isDraining() bool {
	p.reg.mu.Lock()
	defer p.reg.mu.Unlock()
	return p.reg.draining
}

// drain starts a Drain: nothing refills, and every tracked Runner is asked to
// deregister. Only the DELETE status is trusted, never the runner list's busy
// field: success means idle, so its script is cancelled and the Slot cleans up;
// ErrBusy means a job is running, and the Slot waits for it. Any other error
// leaves the Runner running too, because a Runner not proven idle is never
// killed; the second Ctrl-C is the way out.
func (p *runner) drain() {
	p.reg.mu.Lock()
	p.reg.draining = true
	snapshot := make(map[int]*activeRunner, len(p.reg.active))
	for n, a := range p.reg.active {
		snapshot[n] = a
	}
	p.reg.mu.Unlock()
	p.stopDrain()

	var mu sync.Mutex
	busy := 0
	var wg sync.WaitGroup
	for n, a := range snapshot {
		wg.Go(func() {
			// The port applies its own 30 s timeout.
			err := p.cfg.GitHub.DeleteRunner(context.Background(), a.id)
			if err == nil {
				p.reg.mu.Lock()
				a.deleted = true
				p.reg.mu.Unlock()
				a.cancel()
				return
			}
			if !errors.Is(err, github.ErrBusy) {
				p.con.warn(fmt.Sprintf("slot %d", n), "drain: could not tell whether runner %d is idle: %v; waiting for it (Ctrl-C again to cancel it)", a.id, err)
			}
			mu.Lock()
			busy++
			mu.Unlock()
		})
	}
	wg.Wait()
	p.con.info("pool", "draining: %d jobs running; Ctrl-C again to cancel them", busy)
}

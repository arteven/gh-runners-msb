// Package githubtest provides a fake github.Port.
package githubtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/arteven/gh-runners-msb/internal/github"
)

// Registration is one JIT registration the Fake handed out.
type Registration struct {
	ID      int64
	Name    string
	Labels  []string
	Encoded string
}

// Fake records registrations and deletions and refuses to delete busy Runners.
type Fake struct {
	// Zero value is the happy path: an admin of a private repository.
	NotAdmin    bool
	Public      bool
	RepoInfoErr error
	// Jobs is what RunnerJob answers, by Runner ID; others are not found.
	Jobs map[int64]github.Job

	mu      sync.Mutex
	nextID  int64
	regs    []Registration
	busy    map[int64]bool
	deleted []int64
}

var _ github.Port = (*Fake)(nil)

func (f *Fake) GenerateJITConfig(_ context.Context, name string, labels []string) (github.JITConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	buf := make([]byte, 8)
	rand.Read(buf)
	enc := fmt.Sprintf("fake-jit-%d-%s", f.nextID, hex.EncodeToString(buf))
	f.regs = append(f.regs, Registration{ID: f.nextID, Name: name, Labels: slices.Clone(labels), Encoded: enc})
	return github.JITConfig{Encoded: enc, RunnerID: f.nextID}, nil
}

func (f *Fake) DeleteRunner(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy[id] {
		return fmt.Errorf("delete runner %d: %w", id, github.ErrBusy)
	}
	f.deleted = append(f.deleted, id) // unknown IDs act like a 404: success
	return nil
}

// ListRunners returns the registrations not yet deleted.
func (f *Fake) ListRunners(context.Context) ([]github.Runner, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []github.Runner
	for _, r := range f.regs {
		if !slices.Contains(f.deleted, r.ID) {
			out = append(out, github.Runner{ID: r.ID, Name: r.Name})
		}
	}
	return out, nil
}

func (f *Fake) RepoInfo(context.Context) (github.RepoInfo, error) {
	if f.RepoInfoErr != nil {
		return github.RepoInfo{}, f.RepoInfoErr
	}
	return github.RepoInfo{Admin: !f.NotAdmin, Public: f.Public}, nil
}

func (f *Fake) RunnerJob(_ context.Context, _ string, id int64, _ time.Time) (github.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j, ok := f.Jobs[id]; ok {
		return j, nil
	}
	return github.Job{}, github.ErrJobNotFound
}

// SetBusy makes DeleteRunner return ErrBusy for id while busy is true.
func (f *Fake) SetBusy(id int64, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busy == nil {
		f.busy = map[int64]bool{}
	}
	f.busy[id] = busy
}

// Registrations returns the registrations so far, oldest first.
func (f *Fake) Registrations() []Registration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.regs)
}

// Deleted returns the IDs deleted so far, in order.
func (f *Fake) Deleted() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

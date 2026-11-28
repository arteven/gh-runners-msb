package pool

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
)

// A cancelled parent context is a clean stop (exit 0), and the banner names
// the Backend, never the key.
func TestBannerShowsBackendAndParentCancellationIsACleanStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	b := msbprofile.Backend{Kind: msbprofile.Remote, Source: msbprofile.SourceSaved, Profile: "work", URL: msbprofile.DefaultURL}
	err := Run(ctx, Config{
		Slots: 1, Label: "l", Repo: "o/r", Identity: identity.NewPool("id", "github.com/o/r", "l"),
		GitHub: &githubtest.Fake{}, Backend: b, Out: &out, Err: &out, StateDir: t.TempDir(),
	})
	if err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	want := `backend: remote (profile "work", saved) → https://api.microsandbox.dev`
	if !strings.Contains(out.String(), want) {
		t.Errorf("banner lacks %q:\n%s", want, out.String())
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
		StateDir: dir, Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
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

func TestLockedMessageWithUnknownPID(t *testing.T) {
	err := lockedMessage(Config{Repo: "o/r", Label: "l"}, &identity.LockedError{})
	if want := "another Pool for o/r / label l is already running (pid unknown)"; err.Error() != want {
		t.Errorf("got %q, want %q", err, want)
	}
}

func TestRunNeedsStateDir(t *testing.T) {
	err := Run(t.Context(), Config{Slots: 1, Identity: identity.NewPool("i", "r", "l")})
	if err == nil || !strings.Contains(err.Error(), "state directory") {
		t.Errorf("Run = %v", err)
	}
}

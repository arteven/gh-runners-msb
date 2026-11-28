package pool

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/identity"
)

// flakyGitHub fails ListRunners and/or DeleteRunner on top of the fake.
type flakyGitHub struct {
	*githubtest.Fake
	listErr, deleteErr error
}

func (f flakyGitHub) ListRunners(ctx context.Context) ([]github.Runner, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.Fake.ListRunners(ctx)
}

func (f flakyGitHub) DeleteRunner(ctx context.Context, id int64) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.Fake.DeleteRunner(ctx, id)
}

func cleanupConfig(t *testing.T, gh github.Port, id identity.Pool) (Config, *bytes.Buffer) {
	t.Helper()
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	return Config{
		Label: "l", Repo: "o/r", Identity: id, GitHub: gh, Sandboxes: lc.Sandboxes(),
		StateDir: t.TempDir(), Out: &out, Err: &out,
	}, &out
}

// Leftover registrations that cannot be deleted are still leftovers: Cleanup
// warns and never claims there was nothing to clean.
func TestCleanupDoesNotSayNothingWhenRegistrationDeletesFail(t *testing.T) {
	id := identity.NewPool("unit-cleanup-delete-fails", "github.com/o/r", "l")
	fake := &githubtest.Fake{}
	if _, err := fake.GenerateJITConfig(t.Context(), id.RunnerName(1), nil); err != nil {
		t.Fatal(err)
	}
	cfg, out := cleanupConfig(t, flakyGitHub{Fake: fake, deleteErr: errors.New("422 unprocessable")}, id)
	if err := Cleanup(t.Context(), cfg); err != nil {
		t.Fatalf("Cleanup = %v, want nil (registration failures are logged only)", err)
	}
	if strings.Contains(out.String(), "nothing to clean") {
		t.Errorf("claimed nothing to clean with a leftover registration:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "0 sandboxes destroyed, 0 registrations deleted") {
		t.Errorf("output lacks the cleaned summary:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "delete registration") {
		t.Errorf("output lacks the delete warning:\n%s", out.String())
	}
}

// A ListRunners failure is a warning: Cleanup still succeeds, and startup
// Cleanup still lets Run go on.
func TestCleanupSurvivesListRunnersFailure(t *testing.T) {
	id := identity.NewPool("unit-cleanup-list-fails", "github.com/o/r", "l")
	cfg, out := cleanupConfig(t, flakyGitHub{Fake: &githubtest.Fake{}, listErr: errors.New("list runners: 502 bad gateway")}, id)
	if err := Cleanup(t.Context(), cfg); err != nil {
		t.Fatalf("Cleanup = %v, want nil", err)
	}
	if !strings.Contains(out.String(), "skipping registration cleanup: list runners: 502 bad gateway") || strings.Contains(out.String(), "list runners: list runners") {
		t.Errorf("want one list-runners warning:\n%s", out.String())
	}
}

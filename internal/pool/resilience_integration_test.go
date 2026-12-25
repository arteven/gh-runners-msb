//go:build integration

package pool_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/pool"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

func resilienceSetup(t *testing.T, repo string) (pool.Config, *microsandbox.Sandboxes, *githubtest.Fake, identity.Pool, *syncBuf, *syncBuf) {
	t.Helper()
	backend, err := msbprofile.Resolve(msbprofile.Input{Env: os.LookupEnv, ManagedPath: filepath.Join(t.TempDir(), "none.json")})
	if err != nil {
		t.Fatal(err)
	}
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gh := &githubtest.Fake{}
	id := identity.NewPool("integration-install", "github.com/"+repo, "msb-docker")
	var out, errOut syncBuf
	logOnFailure(t, &out, &errOut)
	cfg := pool.Config{
		LogDir: filepath.Join(t.TempDir(), "logs"),
		Slots:  1, Label: "msb-docker", Repo: repo, Identity: id, Image: testImage,
		GitHub: gh, Backend: backend, Sandboxes: lc.Sandboxes(), Out: &out, Err: &errOut,
		StateDir: t.TempDir(),
	}
	return cfg, lc.Sandboxes(), gh, id, &out, &errOut
}

// removeLabelled removes every sandbox of the Pool id, for cleanup.
func removeLabelled(t *testing.T, sandboxes *microsandbox.Sandboxes, id string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	page, err := sandboxes.List(ctx, microsandbox.WithListLabels(map[string]string{identity.LabelKey: id}))
	if err != nil {
		t.Errorf("list for cleanup: %v", err)
		return
	}
	for _, sb := range page.Sandboxes {
		// Destroy, not Remove: Remove refuses a running sandbox, and a failed
		// removal leaves one running on purpose.
		h, err := sandboxes.Get(ctx, sb.Name())
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			continue
		}
		if err != nil {
			t.Errorf("cleanup %s: %v", sb.Name(), err)
			continue
		}
		if err := h.Destroy(ctx); err != nil && !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			t.Errorf("cleanup %s: %v", sb.Name(), err)
		}
		h.Close()
	}
}

// With createWait at 1 ms every create is abandoned and every attempt is a
// quick failure. The sandboxes are still destroyed once their creates return,
// Run waits for that before returning nil, and the host.log tail prints once for
// the streak, not on every retry.
func TestAbandonedCreatesAreDestroyedAndTheTailPrintsOncePerStreak(t *testing.T) {
	cfg, sandboxes, gh, id, _, errOut := resilienceSetup(t, "o/abandon")
	t.Cleanup(func() { removeLabelled(t, sandboxes, id.ID) })
	cfg = pool.WithHooks(cfg, time.Millisecond, 0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx, cfg) }()

	retries := func() int { return strings.Count(errOut.String(), "retrying in") }
	// Backoff is 2 s, then 4 s: the second retry line comes after about 6 s.
	eventually(t, "two retrying lines", 5*time.Minute, func() bool { return retries() >= 2 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Minute):
		t.Fatal("Run did not return")
	}

	e := errOut.String()
	second := strings.Index(e[strings.Index(e, "retrying in")+1:], "retrying in") + strings.Index(e, "retrying in") + 1
	if !strings.Contains(e, "  | ") {
		t.Errorf("no log tail on the first failure:\n%s", e)
	}
	if i := strings.LastIndex(e, "  | "); i > second {
		t.Errorf("a log tail printed after the second failure:\n%s", e)
	}
	if n := len(gh.Registrations()); n != 0 {
		t.Errorf("%d registrations, want none", n)
	}
	page, err := sandboxes.List(context.Background(), microsandbox.WithListLabels(map[string]string{identity.LabelKey: id.ID}))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sandboxes) != 0 {
		t.Errorf("%d sandboxes left behind", len(page.Sandboxes))
	}
}

// After a failed create the sandbox is destroyed only if it carries this Pool's
// label. settle is called directly: real msb cannot be made to fail a create
// and leave a sandbox on demand.
func TestSettleDestroysOnlyASandboxWithThePoolsLabel(t *testing.T) {
	cfg, sandboxes, _, id, _, _ := resilienceSetup(t, "o/label")
	other := identity.NewPool("integration-install", "github.com/o/other", "msb-docker")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	mine, theirs := id.RunnerName(7), other.RunnerName(7)
	for name, poolID := range map[string]string{mine: id.ID, theirs: other.ID} {
		sb, err := sandboxes.Create(ctx, name, spec.Local(spec.Defaults, testImage, poolID).Options()...)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the handle open: the sandboxes are ephemeral, so closing it would
		// end them and remove their rows before settle looks (see seedLeftover).
		t.Cleanup(func() {
			sb.Destroy(context.Background())
			sb.Close()
		})
	}

	for _, name := range []string{mine, theirs} {
		if err := pool.Settle(cfg, name, nil, errors.New("create failed")); err != nil {
			t.Fatalf("settle %s: %v", name, err)
		}
	}
	if sb, err := sandboxes.Get(ctx, mine); err == nil {
		sb.Close()
		t.Errorf("%s still exists", mine)
	} else if !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		t.Errorf("Get %s: %v", mine, err)
	}
	sb, err := sandboxes.Get(ctx, theirs)
	if err != nil {
		t.Fatalf("a sandbox of another Pool was removed: %v", err)
	}
	sb.Close()
}

// A failed sandbox removal stops the Pool: Run returns the error and no Slot
// starts. The Self-test's destroy is the first removal.
func TestFailedRemovalStopsThePool(t *testing.T) {
	cfg, sandboxes, gh, id, out, _ := resilienceSetup(t, "o/remove")
	t.Cleanup(func() { removeLabelled(t, sandboxes, id.ID) })
	cfg = pool.WithHooks(cfg, 0, time.Nanosecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx, cfg) }()

	var err error
	deadline := time.After(5 * time.Minute)
	for stopped := false; !stopped; {
		select {
		case err = <-done:
			stopped = true
		case <-time.After(500 * time.Millisecond):
			if strings.Contains(out.String(), "Maintaining") {
				// The FFI finished the destroy despite the expired deadline, so
				// this host cannot make a removal fail this way.
				cancel()
				<-done
				t.Skip("destroy succeeded despite an expired deadline; the unit-level rule (destroy calls fatal on any non-not-found error) still holds")
			}
		case <-deadline:
			t.Fatal("Run did not return")
		}
	}
	if err == nil || !strings.Contains(err.Error(), "could not remove sandbox") {
		t.Fatalf("Run = %v, want a removal error", err)
	}
	if strings.Contains(out.String(), "Maintaining") {
		t.Errorf("a Slot started despite the failed removal:\n%s", out.String())
	}
	if n := len(gh.Registrations()); n != 0 {
		t.Errorf("%d registrations, want none", n)
	}
}

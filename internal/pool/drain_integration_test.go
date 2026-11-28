//go:build integration

package pool_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/pool"
)

// startPool runs the Pool in the background. cancel is the kill; the returned
// channel gets Run's result.
func startPool(t *testing.T, cfg pool.Config) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Minute):
		}
	})
	return cancel, done
}

func labelledCount(t *testing.T, sandboxes *microsandbox.Sandboxes, id identity.Pool) int {
	t.Helper()
	page, err := sandboxes.List(context.Background(), microsandbox.WithListLabels(map[string]string{identity.LabelKey: id.ID}))
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Sandboxes)
}

func sandboxGone(sandboxes *microsandbox.Sandboxes, name string) bool {
	sb, err := sandboxes.Get(context.Background(), name)
	if err == nil {
		sb.Close()
		return false
	}
	return microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound)
}

// waitListening waits until the stand-in runner in the sandbox called name is
// listening. That happens inside guest.Run, so the Pool has tracked it by then.
// The returned handle is closed by the test's cleanup.
func waitListening(t *testing.T, sandboxes *microsandbox.Sandboxes, name string) *microsandbox.Sandbox {
	t.Helper()
	var sb *microsandbox.Sandbox
	eventually(t, name+" to exist", 3*time.Minute, func() bool {
		var err error
		sb, err = sandboxes.Get(context.Background(), name)
		return err == nil
	})
	t.Cleanup(func() { sb.Close() })
	eventually(t, name+" listening", 3*time.Minute, func() bool {
		o, err := sb.Exec(context.Background(), "test", []string{"-f", "/tmp/fake-runner/listening"})
		return err == nil && o.Success()
	})
	return sb
}

func takeJob(t *testing.T, sb *microsandbox.Sandbox) {
	t.Helper()
	if _, err := sb.Exec(context.Background(), "touch", []string{"/tmp/fake-runner/take-job"}); err != nil {
		t.Fatal(err)
	}
}

// A Drain removes idle Runners at once, waits for a busy one (the fake returns
// 422 for it), refills nothing, and cleans up the busy one when its job ends.
func TestDrainRemovesIdleRunnersAndWaitsForBusyOnes(t *testing.T) {
	cfg, sandboxes, gh, id, out, errOut := resilienceSetup(t, "o/drain")
	t.Cleanup(func() { removeLabelled(t, sandboxes, id.ID) })
	drain := make(chan struct{})
	cfg.Slots, cfg.Drain = 2, drain
	_, done := startPool(t, cfg)

	eventually(t, "two registrations", 5*time.Minute, func() bool { return len(gh.Registrations()) >= 2 })
	regs := gh.Registrations()
	busy, idle := regs[0], regs[1]
	busySB := waitListening(t, sandboxes, busy.Name)
	waitListening(t, sandboxes, idle.Name)

	gh.SetBusy(busy.ID, true)
	close(drain)

	eventually(t, "the draining line", time.Minute, func() bool { return strings.Contains(out.String(), "draining: 1 jobs running") })
	eventually(t, "the idle Runner's sandbox to go", 3*time.Minute, func() bool { return sandboxGone(sandboxes, idle.Name) })
	if !slices.Contains(gh.Deleted(), idle.ID) {
		t.Errorf("idle runner %d was not deregistered: %v", idle.ID, gh.Deleted())
	}
	if slices.Contains(gh.Deleted(), busy.ID) {
		t.Errorf("busy runner %d was deregistered", busy.ID)
	}
	if sandboxGone(sandboxes, busy.Name) {
		t.Error("the busy Runner's sandbox was destroyed during the Drain")
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned %v while a job was running", err)
	default:
	}
	if n := len(gh.Registrations()); n != 2 {
		t.Errorf("%d registrations, want 2: a Drain must not refill", n)
	}

	// The job ends: the script exits, and the normal cleanup runs.
	gh.SetBusy(busy.ID, false)
	takeJob(t, busySB)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Minute):
		t.Fatal("Run did not return after the job ended")
	}
	if !slices.Contains(gh.Deleted(), busy.ID) {
		t.Errorf("busy runner %d was not deregistered after its job: %v", busy.ID, gh.Deleted())
	}
	if n := labelledCount(t, sandboxes, id); n != 0 {
		t.Errorf("%d sandboxes left behind", n)
	}
	if n := len(gh.Registrations()); n != 2 {
		t.Errorf("%d registrations, want 2", n)
	}
	if strings.Contains(errOut.String(), "retrying in") {
		t.Errorf("a Drain is not a failure:\n%s", errOut.String())
	}
}

// With createWait at 1 ms every create is abandoned at once. A Drain waits for
// those creates to return and be destroyed before Run returns.
func TestDrainWaitsForAbandonedCreates(t *testing.T) {
	cfg, sandboxes, gh, id, _, errOut := resilienceSetup(t, "o/drain-abandon")
	t.Cleanup(func() { removeLabelled(t, sandboxes, id.ID) })
	drain := make(chan struct{})
	cfg.Drain = drain
	cfg = pool.WithHooks(cfg, time.Millisecond, 0)
	_, done := startPool(t, cfg)

	eventually(t, "the first retrying line", 5*time.Minute, func() bool { return strings.Contains(errOut.String(), "retrying in") })
	close(drain)

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Minute):
		t.Fatal("Run did not return")
	}
	// Already there when Run returns: that proves the Drain waited for it.
	if e := errOut.String(); !strings.Contains(e, "abandoned create of") || !strings.Contains(e, "returned; destroying it") {
		t.Errorf("Run returned before the abandoned create was settled:\n%s", e)
	}
	if n := labelledCount(t, sandboxes, id); n != 0 {
		t.Errorf("%d sandboxes left behind", n)
	}
	time.Sleep(5 * time.Second)
	if n := labelledCount(t, sandboxes, id); n != 0 {
		t.Errorf("%d sandboxes appeared later", n)
	}
	if n := len(gh.Registrations()); n != 0 {
		t.Errorf("%d registrations, want none", n)
	}
}

// The second stop kills a Drain that is waiting on a busy Runner: diagnostics
// are copied, the sandbox destroyed and the Runner deregistered.
func TestSecondStopKillsWithDiagnostics(t *testing.T) {
	cfg, sandboxes, gh, id, out, _ := resilienceSetup(t, "o/drain-kill")
	t.Cleanup(func() { removeLabelled(t, sandboxes, id.ID) })
	drain := make(chan struct{})
	cfg.Drain = drain
	kill, done := startPool(t, cfg)

	eventually(t, "a registration", 5*time.Minute, func() bool { return len(gh.Registrations()) >= 1 })
	reg := gh.Registrations()[0]
	waitListening(t, sandboxes, reg.Name)

	gh.SetBusy(reg.ID, true)
	close(drain)
	eventually(t, "the draining line", time.Minute, func() bool { return strings.Contains(out.String(), "draining: 1 jobs running") })

	// So the kill's deregister succeeds.
	gh.SetBusy(reg.ID, false)
	kill()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Minute):
		t.Fatal("Run did not return after the kill")
	}
	assertRunnerLogs(t, cfg.LogDir, reg.Name)
	if !slices.Contains(gh.Deleted(), reg.ID) {
		t.Errorf("runner %d was not deregistered: %v", reg.ID, gh.Deleted())
	}
	if n := labelledCount(t, sandboxes, id); n != 0 {
		t.Errorf("%d sandboxes left behind", n)
	}
}

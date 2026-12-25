//go:build integration

// Drives the Pool in-process with the fake GitHub port and real local msb
// microVMs. Needs KVM and a Docker daemon to build the test image. Locally:
//
//	docker build --build-arg RUNNER_VERSION=2.x.y -t grm-base image/
//	docker build --build-arg BASE=grm-base -t grm-it internal/pool/testdata/fake-runner
//	docker save -o /tmp/it.tar grm-it
//	INTEGRATION_IMAGE_TAR=/tmp/it.tar go test -tags integration -timeout 20m ./internal/pool/
//
// TestSelfTestFailureStopsThePool also needs a non-conforming image (no dockerd):
//
//	docker build --build-arg BASE=grm-base -t grm-bad internal/pool/testdata/broken-runner
//	docker save -o /tmp/bad.tar grm-bad
//	INTEGRATION_BAD_IMAGE_TAR=/tmp/bad.tar ... (as above)
package pool_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/pool"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

// A localhost/ tag keeps msb from ever looking up registry credentials.
const (
	testImage    = "localhost/gh-runners-msb-test:ci"
	testBadImage = "localhost/gh-runners-msb-test:bad"
)

// badImageLoaded is set when INTEGRATION_BAD_IMAGE_TAR was loaded as testBadImage.
var badImageLoaded bool

// msbConfigPath is the msb config the tests resolve their Backend from. It has
// no active_profile, so the Backend is local until a test flips it.
var msbConfigPath string

func TestMain(m *testing.M) { os.Exit(testMain(m)) }

func testMain(m *testing.M) int {
	tar := os.Getenv("INTEGRATION_IMAGE_TAR")
	if tar == "" {
		os.Stderr.WriteString("INTEGRATION_IMAGE_TAR unset; skipping integration tests\n")
		return 0
	}
	// Not MSB_BACKEND=local: that would beat any saved profile and make the
	// profile-flip test prove nothing. Image.Load uses the default context, which
	// resolves to local through this config.
	dir, err := os.MkdirTemp("", "msb-config-")
	if err != nil {
		os.Stderr.WriteString("MkdirTemp: " + err.Error() + "\n")
		return 1
	}
	defer os.RemoveAll(dir)
	msbConfigPath = filepath.Join(dir, "config.json")
	if err := os.WriteFile(msbConfigPath, []byte(`{"version":1}`), 0o644); err != nil {
		os.Stderr.WriteString("write config: " + err.Error() + "\n")
		return 1
	}
	os.Setenv("MSB_CONFIG_PATH", msbConfigPath)
	for _, k := range []string{"MSB_BACKEND", "MSB_PROFILE", "MSB_API_KEY", "MSB_API_URL"} {
		os.Unsetenv(k)
	}
	ctx := context.Background()
	// Test-only: the Pool itself never installs msb.
	if _, err := microsandbox.EnsureRuntime(ctx, microsandbox.RuntimeConfig{}, microsandbox.InstallOptions{}); err != nil {
		os.Stderr.WriteString("EnsureRuntime: " + err.Error() + "\n")
		return 1
	}
	if _, err := microsandbox.Image.Load(ctx, tar, testImage); err != nil {
		os.Stderr.WriteString("Image.Load: " + err.Error() + "\n")
		return 1
	}
	if bad := os.Getenv("INTEGRATION_BAD_IMAGE_TAR"); bad != "" {
		if _, err := microsandbox.Image.Load(ctx, bad, testBadImage); err != nil {
			os.Stderr.WriteString("Image.Load (bad): " + err.Error() + "\n")
			return 1
		}
		badImageLoaded = true
	}
	return m.Run()
}

func eventually(t *testing.T, what string, timeout time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// assertRunnerLogs checks that a finished Runner left its evidence behind, in
// private directories and files, in a log root the Pool created.
func assertRunnerLogs(t *testing.T, logRoot, runner string) {
	t.Helper()
	perm := func(p string) os.FileMode {
		fi, err := os.Stat(p)
		if err != nil {
			t.Errorf("missing %s: %v", p, err)
			return 0
		}
		return fi.Mode().Perm()
	}
	dir := filepath.Join(logRoot, runner)
	for _, d := range []string{logRoot, dir, filepath.Join(dir, "_diag")} {
		if m := perm(d); m != 0o700 {
			t.Errorf("%s mode = %o, want 700", d, m)
		}
	}
	for _, f := range []string{"host.log", "dockerd.log", filepath.Join("_diag", "Runner_fake.log")} {
		if m := perm(filepath.Join(dir, f)); m != 0o600 {
			t.Errorf("%s mode = %o, want 600", f, m)
		}
	}
	host, _ := os.ReadFile(filepath.Join(dir, "host.log"))
	for _, want := range []string{"runner " + runner + " started", "Docker ready; starting GitHub listener"} {
		if !strings.Contains(string(host), want) {
			t.Errorf("host.log lacks %q:\n%s", want, host)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "dockerd.log")); len(b) == 0 {
		t.Error("dockerd.log is empty")
	}
}

func TestOneSlotFullLifecycle(t *testing.T) {
	const tokenSentinel = "gh-token-sentinel"
	t.Setenv("GH_TOKEN", tokenSentinel)

	// Resolve and pin exactly as `up` does.
	backend, err := msbprofile.Resolve(msbprofile.Input{Env: os.LookupEnv, ManagedPath: filepath.Join(t.TempDir(), "none.json")})
	if err != nil {
		t.Fatal(err)
	}
	if backend.Kind != msbprofile.Local {
		t.Fatalf("backend = %v, want local", backend)
	}
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sandboxes := lc.Sandboxes()
	gh := &githubtest.Fake{}
	id := identity.NewPool("integration-install", "github.com/o/r", "msb-docker")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut syncBuf
	logOnFailure(t, &out, &errOut)
	// Missing on purpose: Run must create it 0700.
	logRoot := filepath.Join(t.TempDir(), "logs")
	done := make(chan error, 1)
	go func() {
		done <- pool.Run(ctx, pool.Config{
			LogDir: logRoot,
			Slots:  1, Label: "msb-docker", Repo: "o/r", Identity: id, Image: testImage,
			// A localhost/ ref cannot be pulled, so the always create fails and the
			// Pool must warn and fall back to the cached image: that warning proves
			// the Self-test used `always`.
			RefreshImage: true,
			GitHub:       gh, Backend: backend, Sandboxes: sandboxes, Out: &out, Err: &errOut,
			StateDir: t.TempDir(),
		})
	}()
	stopped := false
	t.Cleanup(func() {
		cancel()
		if !stopped {
			<-done
		}
	})

	// 1. A Runner registers.
	eventually(t, "first registration", 3*time.Minute, func() bool { return len(gh.Registrations()) >= 1 })
	reg1 := gh.Registrations()[0]
	// The Self-test ran first, unregistered, and passed: Docker works, GitHub is
	// reachable and the metadata endpoint is blocked, so the policy is enforced.
	if e := errOut.String(); !strings.Contains(e, "could not refresh "+testImage) {
		t.Errorf("stderr lacks the refresh warning:\n%s", e)
	}
	if o := out.String(); !strings.Contains(o, "self-test passed") ||
		strings.Index(o, "self-test passed") > strings.Index(o, "Maintaining") {
		t.Errorf("console lacks self-test passed before the banner:\n%s", o)
	}
	for _, r := range gh.Registrations() {
		if strings.HasPrefix(strings.TrimPrefix(r.Name, id.Prefix()), "0-") {
			t.Errorf("the Self-test registered %q", r.Name)
		}
	}
	if got := strings.Join(reg1.Labels, ","); got != "self-hosted,msb-docker" {
		t.Errorf("labels = %s", got)
	}
	if !id.Owns(reg1.Name) || !strings.HasPrefix(strings.TrimPrefix(reg1.Name, id.Prefix()), "1-") {
		t.Errorf("name %q is not slot 1 of this pool", reg1.Name)
	}

	// 2. The stand-in runner is listening in the VM.
	sb, err := sandboxes.Get(ctx, reg1.Name)
	if err != nil {
		t.Fatalf("Get %s: %v", reg1.Name, err)
	}
	defer sb.Close()
	sh := func(cmd string) string {
		t.Helper()
		o, err := sb.Exec(ctx, "bash", []string{"-c", cmd})
		if err != nil {
			t.Fatalf("exec %q: %v", cmd, err)
		}
		return o.Stdout()
	}
	eventually(t, "stand-in runner listening", 3*time.Minute, func() bool {
		o, err := sb.Exec(ctx, "test", []string{"-f", "/tmp/fake-runner/listening"})
		return err == nil && o.Success()
	})

	// 3. What the runner saw: JIT config via stdin only, right user and cwd,
	// no JIT config or gh token in its environment.
	if got := sh("cat /tmp/fake-runner/jitconfig"); got != reg1.Encoded {
		t.Errorf("jitconfig in guest = %q, want %q", got, reg1.Encoded)
	}
	if got := strings.TrimSpace(sh("cat /tmp/fake-runner/user")); got != "runner" {
		t.Errorf("user = %q", got)
	}
	if got := strings.TrimSpace(sh("cat /tmp/fake-runner/cwd")); got != "/home/runner" {
		t.Errorf("cwd = %q", got)
	}
	env := sh("cat /tmp/fake-runner/env")
	for _, secret := range []string{reg1.Encoded, tokenSentinel} {
		if strings.Contains(env, secret) {
			t.Errorf("runner environment contains %q", secret)
		}
	}
	for _, want := range []string{"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1", "RUNNER_MANUALLY_TRAP_SIG=0"} {
		if !strings.Contains(env, want) {
			t.Errorf("runner environment lacks %s", want)
		}
	}

	// 4. Flip the saved profile to a dead remote Backend mid-run, then take the
	// "job": the Runner exits, is destroyed, deregistered, replaced. The refill
	// registers and is found on the pinned local context only if every SDK call
	// goes through that context; an unpinned call would chase the dead URL.
	flipped := `{"version":1,"active_profile":"dead","profiles":{"dead":{"kind":"remote","url":"http://127.0.0.1:1","api_key_ref":"inline:x"}}}`
	// The config is shared by every test in the process: put it back so later
	// tests still resolve the local Backend.
	t.Cleanup(func() {
		if err := os.WriteFile(msbConfigPath, []byte(`{"version":1}`), 0o644); err != nil {
			t.Errorf("restoring msb config: %v", err)
		}
	})
	if err := os.WriteFile(msbConfigPath, []byte(flipped), 0o644); err != nil {
		t.Fatal(err)
	}
	if flippedTo, err := msbprofile.Resolve(msbprofile.Input{Env: os.LookupEnv, ManagedPath: filepath.Join(t.TempDir(), "none.json")}); err != nil || flippedTo.Kind != msbprofile.Remote {
		t.Fatalf("flip did not take effect: %v, %v", flippedTo, err)
	}
	sh("touch /tmp/fake-runner/take-job")
	eventually(t, "VM destroyed, runner deregistered and slot refilled", 3*time.Minute, func() bool {
		_, err := sandboxes.Get(ctx, reg1.Name)
		if !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			return false
		}
		deleted := false
		for _, d := range gh.Deleted() {
			deleted = deleted || d == reg1.ID
		}
		return deleted && len(gh.Registrations()) >= 2
	})
	assertRunnerLogs(t, logRoot, reg1.Name)
	reg2 := gh.Registrations()[1]
	if _, err := sandboxes.Get(ctx, reg2.Name); err != nil {
		t.Errorf("refill %s is not on the pinned context after the profile flip: %v", reg2.Name, err)
	}
	if reg2.Name == reg1.Name || !id.Owns(reg2.Name) {
		t.Errorf("replacement name %q (first %q)", reg2.Name, reg1.Name)
	}
	if !strings.Contains(out.String(), "backend: local (default)") {
		t.Errorf("banner lacks the backend line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "runner finished; replacing VM") {
		t.Errorf("console lacks the finished line:\n%s", out.String())
	}

	// 5. Stopping the Pool returns nil and leaves no sandbox behind.
	cancel()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("Run did not return after cancel")
	}
	page, err := sandboxes.List(context.Background(), microsandbox.WithListLabels(map[string]string{identity.LabelKey: id.ID}))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sandboxes) != 0 {
		t.Errorf("%d sandboxes left behind", len(page.Sandboxes))
	}
}

// An image that cannot start Docker fails the Self-test: the Pool returns an
// error, prints a readable log tail, registers nothing and leaves no sandbox.
func TestSelfTestFailureStopsThePool(t *testing.T) {
	if !badImageLoaded {
		t.Skip("INTEGRATION_BAD_IMAGE_TAR unset")
	}
	backend, err := msbprofile.Resolve(msbprofile.Input{Env: os.LookupEnv, ManagedPath: filepath.Join(t.TempDir(), "none.json")})
	if err != nil {
		t.Fatal(err)
	}
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sandboxes := lc.Sandboxes()
	gh := &githubtest.Fake{}
	id := identity.NewPool("integration-install", "github.com/o/bad", "msb-docker")

	var out, errOut syncBuf
	logOnFailure(t, &out, &errOut)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	logRoot := filepath.Join(t.TempDir(), "logs")
	err = pool.Run(ctx, pool.Config{
		LogDir: logRoot,
		Slots:  1, Label: "msb-docker", Repo: "o/bad", Identity: id, Image: testBadImage,
		GitHub: gh, Backend: backend, Sandboxes: sandboxes, Out: &out, Err: &errOut,
		StateDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "self-test failed") {
		t.Fatalf("Run = %v, want a self-test failure", err)
	}
	if !strings.Contains(errOut.String(), "self-test: FAIL docker ready") {
		t.Errorf("stderr lacks the log tail:\n%s", errOut.String())
	}
	// The failure is recorded in the Self-test sandbox's host.log too.
	hosts, _ := filepath.Glob(filepath.Join(logRoot, "*", "host.log"))
	if len(hosts) != 1 {
		t.Fatalf("host.log files = %v, want exactly one", hosts)
	}
	if host, _ := os.ReadFile(hosts[0]); !strings.Contains(string(host), "self-test failed") {
		t.Errorf("host.log lacks the self-test failure:\n%s", host)
	}
	if strings.Contains(out.String(), "Maintaining") {
		t.Errorf("banner printed despite the failed self-test:\n%s", out.String())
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

// seedLeftover creates an idle sandbox named for slot of id, built with the
// real spec so it carries the Pool label, and registers the same name on gh.
// Nothing runs in it: the start-up script only runs through ExecStream.
func seedLeftover(t *testing.T, sandboxes *microsandbox.Sandboxes, gh *githubtest.Fake, id identity.Pool, slot int) (name string, regID int64) {
	t.Helper()
	name = id.RunnerName(slot)
	sb, err := sandboxes.Create(context.Background(), name, spec.Local(spec.Defaults, testImage, id.ID).Options()...)
	if err != nil {
		t.Fatalf("create leftover %s: %v", name, err)
	}
	t.Cleanup(func() {
		sb.Destroy(context.Background())
		sb.Close()
	})
	jit, err := gh.GenerateJITConfig(context.Background(), name, []string{"self-hosted", "msb-docker"})
	if err != nil {
		t.Fatal(err)
	}
	return name, jit.RunnerID
}

func localSandboxes(t *testing.T) (*microsandbox.Sandboxes, msbprofile.Backend) {
	t.Helper()
	backend, err := msbprofile.Resolve(msbprofile.Input{Env: os.LookupEnv, ManagedPath: filepath.Join(t.TempDir(), "none.json")})
	if err != nil {
		t.Fatal(err)
	}
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return lc.Sandboxes(), backend
}

func contains(ids []int64, id int64) bool {
	for _, d := range ids {
		if d == id {
			return true
		}
	}
	return false
}

// Cleanup removes only this Pool ID's leftovers: another Pool's sandbox and
// registration survive. A second Cleanup finds nothing.
func TestCleanupRemovesOnlyThisPoolsLeftovers(t *testing.T) {
	sandboxes, backend := localSandboxes(t)
	gh := &githubtest.Fake{}
	a := identity.NewPool("integration-install-a", "github.com/o/r", "msb-docker")
	b := identity.NewPool("integration-install-b", "github.com/o/r", "msb-docker")
	nameA, regA := seedLeftover(t, sandboxes, gh, a, 1)
	nameB, regB := seedLeftover(t, sandboxes, gh, b, 1)

	var out, errOut syncBuf
	logOnFailure(t, &out, &errOut)
	cfg := pool.Config{
		Label: "msb-docker", Repo: "o/r", Identity: a, GitHub: gh, Backend: backend, Sandboxes: sandboxes,
		StateDir: t.TempDir(), Out: &out, Err: &errOut,
	}
	if err := pool.Cleanup(context.Background(), cfg); err != nil {
		t.Fatalf("Cleanup: %v\n%s", err, errOut.String())
	}

	if _, err := sandboxes.Get(context.Background(), nameA); !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		t.Errorf("Pool A's leftover still exists (Get err %v)", err)
	}
	sbB, err := sandboxes.Get(context.Background(), nameB)
	if err != nil {
		t.Fatalf("Pool B's sandbox was touched: %v", err)
	}
	sbB.Close()
	if d := gh.Deleted(); !contains(d, regA) || contains(d, regB) {
		t.Errorf("deleted registrations = %v, want only %d (not %d)", d, regA, regB)
	}
	want := fmt.Sprintf("cleaned Pool %s (o/r / label msb-docker) on local: 1 sandboxes destroyed, 1 registrations deleted", a.ID)
	if !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	if !strings.Contains(out.String(), "backend: local") {
		t.Errorf("output lacks the backend header:\n%s", out.String())
	}

	out.buf.Reset()
	if err := pool.Cleanup(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to clean") {
		t.Errorf("second Cleanup output:\n%s", out.String())
	}
}

// Startup Cleanup removes a leftover and its registration before the Pool
// fills its Slots (leaving another Pool ID's sandbox alone), and the Pool's lock refuses a second Run and a Cleanup
// without destroying the live Runner.
func TestStartupCleanupAndLock(t *testing.T) {
	sandboxes, backend := localSandboxes(t)
	gh := &githubtest.Fake{}
	id := identity.NewPool("integration-install", "github.com/o/startup", "msb-docker")
	leftover, leftoverReg := seedLeftover(t, sandboxes, gh, id, 2)
	other := identity.NewPool("integration-install-other", "github.com/o/startup", "msb-docker")
	otherName, otherReg := seedLeftover(t, sandboxes, gh, other, 1)
	stateDir := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errOut syncBuf
	logOnFailure(t, &out, &errOut)
	cfg := pool.Config{
		Slots: 1, Label: "msb-docker", Repo: "o/startup", Identity: id, Image: testImage,
		GitHub: gh, Backend: backend, Sandboxes: sandboxes, Out: &out, Err: &errOut,
		StateDir: stateDir, LogDir: t.TempDir(),
	}
	done := make(chan error, 1)
	go func() { done <- pool.Run(ctx, cfg) }()
	stopped := false
	t.Cleanup(func() {
		cancel()
		if !stopped {
			<-done
		}
	})

	// The leftover and the other Pool's sandbox were registered first (IDs 1 and
	// 2); the live Runner is the next one.
	eventually(t, "the live Runner to register", 3*time.Minute, func() bool { return len(gh.Registrations()) >= 3 })
	live := gh.Registrations()[2]
	if _, err := sandboxes.Get(ctx, leftover); !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		t.Errorf("leftover sandbox survived startup Cleanup (Get err %v)", err)
	}
	if !contains(gh.Deleted(), leftoverReg) {
		t.Errorf("leftover registration %d not deleted; deleted = %v", leftoverReg, gh.Deleted())
	}
	// Another Pool ID's sandbox and registration survive startup Cleanup.
	sbOther, err := sandboxes.Get(ctx, otherName)
	if err != nil {
		t.Fatalf("startup Cleanup touched another Pool's sandbox: %v", err)
	}
	sbOther.Close()
	if contains(gh.Deleted(), otherReg) {
		t.Errorf("startup Cleanup deleted another Pool's registration %d; deleted = %v", otherReg, gh.Deleted())
	}
	if !strings.Contains(out.String(), "removed 1 leftover sandboxes and 1 registrations") {
		t.Errorf("console lacks the startup Cleanup line:\n%s", out.String())
	}

	// While the Pool holds the lock, both a second Run and Cleanup refuse.
	wantErr := fmt.Sprintf("already running (pid %d)", os.Getpid())
	if err := pool.Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("second Run = %v, want it to contain %q", err, wantErr)
	}
	if err := pool.Cleanup(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("Cleanup = %v, want it to contain %q", err, wantErr)
	}
	sb, err := sandboxes.Get(ctx, live.Name)
	if err != nil {
		t.Fatalf("the refused Run or Cleanup destroyed the live Runner: %v", err)
	}
	sb.Close()

	cancel()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("Run did not return after cancel")
	}
	// The lock is released with the Pool.
	if err := pool.Cleanup(context.Background(), cfg); err != nil {
		t.Errorf("Cleanup after the Pool stopped: %v", err)
	}
}

// logOnFailure shows what the Pool printed when the test failed: a Pool that
// stopped early otherwise looks like a timeout.
func logOnFailure(t *testing.T, out, errOut *syncBuf) {
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("Pool output:\n%s\nPool errors:\n%s", out, errOut)
		}
	})
}

// syncBuf is a bytes.Buffer safe for the Pool to write while the test reads.
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// An uncached image that cannot be pulled is a startup error, with nothing left
// behind. The localhost/ ref cannot be pulled (nothing listens on localhost:443),
// which stands in for "no network".
func TestRefreshWithoutCachedImageFailsStartup(t *testing.T) {
	const absent = "localhost/gh-runners-msb-test:absent"
	sandboxes, backend := localSandboxes(t)
	if err := microsandbox.Image.Remove(context.Background(), absent, true); err != nil && !microsandbox.IsKind(err, microsandbox.ErrImageNotFound) {
		t.Fatal(err)
	}
	gh := &githubtest.Fake{}
	id := identity.NewPool("integration-install", "github.com/o/absent", "msb-docker")

	var out, errOut syncBuf
	logOnFailure(t, &out, &errOut)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	err := pool.Run(ctx, pool.Config{
		LogDir: filepath.Join(t.TempDir(), "logs"), StateDir: t.TempDir(),
		Slots: 1, Label: "msb-docker", Repo: "o/absent", Identity: id, Image: absent, RefreshImage: true,
		GitHub: gh, Backend: backend, Sandboxes: sandboxes, Out: &out, Err: &errOut,
	})
	if err == nil || !strings.Contains(err.Error(), "not in the local image cache") {
		t.Fatalf("Run = %v, want a 'not in the local image cache' error", err)
	}
	if strings.Contains(out.String(), "Maintaining") {
		t.Errorf("banner printed despite the failed startup:\n%s", out.String())
	}
	page, err := sandboxes.List(context.Background(), microsandbox.WithListLabels(map[string]string{identity.LabelKey: id.ID}))
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sandboxes) != 0 {
		t.Errorf("%d sandboxes left behind", len(page.Sandboxes))
	}
}

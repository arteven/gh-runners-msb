package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/spf13/pflag"
	microsandbox "github.com/superradcompany/microsandbox/sdk/go"
)

func TestVersionFlagReportsExtensionSDKAndImageContract(t *testing.T) {
	// Keep the embedded FFI library out of the real ~/.microsandbox.
	t.Setenv("MSB_HOME", t.TempDir())

	var out bytes.Buffer
	cmd := NewRootCmd("v9.9.9")
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--version"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("--version failed: %v", err)
	}

	got := out.String()
	for _, want := range []string{"v9.9.9", microsandbox.SDKVersion(), "Image contract 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("--version output missing %q:\n%s", want, got)
		}
	}
}

// emptyHome points every place up or cleanup could touch at one empty dir.
func emptyHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "MSB_HOME"} {
		t.Setenv(k, home)
	}
	return home
}

func TestCleanupRejectsUpOnlyFlags(t *testing.T) {
	home := emptyHome(t)
	for _, flag := range [][]string{
		{"--slots", "2"}, {"--cpus", "1"}, {"--memory", "1G"}, {"--disk", "3G"}, {"--docker-disk", "1G"},
		{"--allow-public-repo"}, {"--image", "x"}, {"--logs", "d"},
	} {
		cmd := NewRootCmd("dev")
		cmd.SetArgs(append([]string{"cleanup", "-R", "o/r"}, flag...))
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "unknown flag") {
			t.Errorf("cleanup %v: err = %v, want unknown flag", flag, err)
		}
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("cleanup touched the filesystem: %v", entries)
	}
}

func TestCleanupDeclaresOnlyRepoAndLabel(t *testing.T) {
	cmd := newCleanupCmd()
	var got []string
	cmd.Flags().VisitAll(func(f *pflag.Flag) { got = append(got, f.Name) })
	slices.Sort(got)
	if want := []string{"label", "repo"}; !slices.Equal(got, want) {
		t.Errorf("flags = %v, want %v", got, want)
	}
}

func TestCleanupValidatesBeforeAnyIO(t *testing.T) {
	home := emptyHome(t)
	for _, args := range [][]string{
		{"cleanup", "-R", "o/r", "--label", " "},
		{"cleanup", "-R", "ghe.example.com/o/r"},
	} {
		cmd := NewRootCmd("dev")
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("cleanup touched the filesystem: %v", entries)
	}
}

func TestUpRejectsBadFlagsBeforeAnyIO(t *testing.T) {
	// Point every place up could touch at an empty dir, then check nothing appears.
	home := emptyHome(t)

	for _, args := range [][]string{
		{"up", "-R", "o/r", "--slots", "0"},
		{"up", "-R", "o/r", "--slots", "-3"},
		{"up", "-R", "o/r", "--label", " "},
		{"up", "-R", "o/r", "--cpus", "0"},
		{"up", "-R", "o/r", "--memory", "4X"},
		{"up", "-R", "o/r", "--disk", "0G"},
		{"up", "-R", "o/r", "--disk", "2G", "--docker-disk", "2G"},
		{"up", "-R", "ghe.example.com/o/r"},
	} {
		cmd := NewRootCmd("dev")
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 0 {
		t.Errorf("up touched the filesystem before validating flags: %v", entries)
	}
}

func TestUpWithoutLocalMsbStopsBeforeCreatingAnything(t *testing.T) {
	// An empty home holds no msb runtime; an empty MSB_HOME also hides any
	// profile the developer has saved.
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("MSB_HOME", home)
	t.Setenv("MSB_CONFIG_PATH", "")
	for _, k := range []string{"MSB_BACKEND", "MSB_PROFILE", "MSB_API_KEY", "MSB_API_URL", "MSB_PATH", "MSB_LIBKRUNFW_PATH"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}

	var out bytes.Buffer
	cmd := NewRootCmd("dev")
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"up", "-R", "o/r"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "curl -fsSL https://install.microsandbox.dev | sh") {
		t.Fatalf("want an error carrying the msb install command, got %v", err)
	}
	if strings.Contains(out.String(), "Maintaining") {
		t.Errorf("the Pool started despite a missing msb:\n%s", out.String())
	}
}

func TestUpRefusesNonGitHubHost(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("HOME", home)
	cmd := NewRootCmd("dev")
	cmd.SetArgs([]string{"up", "-R", "ghe.example.com/o/r"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "github.com") {
		t.Errorf("err = %v, want it to name github.com", err)
	}
}

func TestUpRemoteQuotaRefusalStopsBeforeCreatingAnything(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("MSB_HOME", home)
	for _, k := range []string{"MSB_PROFILE", "GH_TOKEN", "GITHUB_TOKEN"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}

	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		fmt.Fprint(w, `{"max_sandboxes": 3, "max_concurrent_running": 1, "max_vcpus_per_sandbox": 2,
			"max_memory_mib_per_sandbox": 1024, "max_disk_size_mib_per_sandbox": 32768}`)
	}))
	defer srv.Close()
	t.Setenv("MSB_BACKEND", "remote")
	t.Setenv("MSB_API_URL", srv.URL)
	t.Setenv("MSB_API_KEY", "k")
	t.Setenv("MSB_CONFIG_PATH", filepath.Join(home, "config.json"))

	var out bytes.Buffer
	cmd := NewRootCmd("dev")
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"up", "-R", "o/r"}) // default --slots 5 and --memory 4G
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--slots") || !strings.Contains(err.Error(), "--memory") {
		t.Fatalf("want a refusal naming --slots and --memory, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "GET /v1/quotas" {
		t.Errorf("server saw %q, want only GET /v1/quotas", seen)
	}
	if strings.Contains(out.String(), "Maintaining") {
		t.Errorf("the Pool started despite the refusal:\n%s", out.String())
	}
}

func TestUpHelpMentionsTheFreePlanSettings(t *testing.T) {
	var out bytes.Buffer
	cmd := NewRootCmd("dev")
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"up", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--slots 1 --cpus 1 --memory 1G") {
		t.Errorf("help lacks the Free-plan settings:\n%s", out.String())
	}
}

// A second `up` or `cleanup` for a held Pool ID is refused straight after flag
// validation: before the Backend is resolved or anything is asked of msb or
// GitHub, and without the "Pool stopped:" prefix.
func TestHeldLockRefusesUpAndCleanupBeforeTheBackend(t *testing.T) {
	emptyHome(t)
	for _, k := range []string{"MSB_BACKEND", "MSB_PROFILE", "MSB_API_KEY", "MSB_API_URL", "MSB_CONFIG_PATH"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	// A profile that cannot resolve: reaching the Backend would fail differently.
	t.Setenv("MSB_BACKEND", "bogus")

	cfgDir, err := identity.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	installID, err := identity.LoadOrCreateInstallID(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	id := identity.NewPool(installID, "github.com/o/r", "msb-docker")
	stateDir, err := identity.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	held, err := identity.AcquireLock(stateDir, id.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	want := fmt.Sprintf("another Pool for o/r / label msb-docker is already running (pid %d)", os.Getpid())
	for _, verb := range []string{"up", "cleanup"} {
		cmd := NewRootCmd("dev")
		cmd.SetArgs([]string{verb, "-R", "o/r"})
		if err := cmd.Execute(); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", verb, err, want)
		}
	}
}

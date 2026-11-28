package quotas

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

// freePlan is the measured Free-plan response (issue #13).
const freePlan = `{
  "ephemeral_only": true,
  "max_sandboxes": 3,
  "max_concurrent_running": 1,
  "max_vcpus_per_sandbox": 2,
  "max_memory_mib_per_sandbox": 1024,
  "max_disk_size_mib_per_sandbox": 32768,
  "max_total_storage_gib": 1,
  "max_snapshot_storage_gib": null,
  "max_uptime_minutes_per_sandbox": 60,
  "max_services": 100,
  "max_services_per_sandbox": 20,
  "hard_cap": false,
  "total_sandboxes": 0,
  "concurrent_ephemeral_running": 0,
  "concurrent_persistent_running": 0,
  "is_suspended": false,
  "compute_types": ["shared"]
}`

const freePlanLine = "remote plan: 1 running / 3 total, ≤2 vCPU, ≤1 GiB RAM, ≤32 GiB disk, 60 min uptime"

type hit struct{ method, path, auth string }

// serve answers every request with status and body and records them.
func serve(t *testing.T, status int, body string) (*httptest.Server, func() []hit) {
	t.Helper()
	var mu sync.Mutex
	var hits []hit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits = append(hits, hit{r.Method, r.URL.Path, r.Header.Get("Authorization")})
		mu.Unlock()
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []hit {
		mu.Lock()
		defer mu.Unlock()
		return append([]hit(nil), hits...)
	}
}

// remote resolves a remote Backend the way production does: from MSB_BACKEND
// and MSB_API_URL, with no process env touched.
func remote(t *testing.T, url string) msbprofile.Backend {
	t.Helper()
	dir := t.TempDir()
	env := map[string]string{
		"MSB_BACKEND":     "remote",
		"MSB_API_URL":     url,
		"MSB_API_KEY":     "k",
		"MSB_CONFIG_PATH": filepath.Join(dir, "config.json"),
	}
	b, err := msbprofile.Resolve(msbprofile.Input{
		Env:         func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		ManagedPath: filepath.Join(dir, "managed.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.Kind != msbprofile.Remote {
		t.Fatalf("Backend = %v, want remote", b)
	}
	return b
}

func sizes(cpus uint8, memMiB, diskMiB uint32) spec.Sizes {
	return spec.Sizes{CPUs: cpus, MemoryMiB: memMiB, DiskMiB: diskMiB, DockerMiB: 2048}
}

func TestPreflightAgainstTheFreePlan(t *testing.T) {
	t.Parallel()
	free := sizes(1, 1024, 5120)
	tests := []struct {
		name    string
		slots   int
		sizes   spec.Sizes
		wantErr []string // every substring must appear
		okErr   bool     // want no error
	}{
		{name: "free settings pass", slots: 1, sizes: free, okErr: true},
		{name: "memory above plan", slots: 1, sizes: sizes(1, 2048, 5120), wantErr: []string{"--memory 2 GiB is above the remote plan's 1 GiB per sandbox; lower --memory"}},
		{name: "cpus above plan", slots: 1, sizes: sizes(3, 3072, 5120), wantErr: []string{"--memory 3 GiB is above", "--cpus 3 is above the remote plan's 2 vCPUs per sandbox; lower --cpus"}},
		{name: "disk just fits", slots: 1, sizes: sizes(1, 1024, 30*1024), okErr: true},
		{name: "disk one GiB over", slots: 1, sizes: sizes(1, 1024, 31*1024), wantErr: []string{"--disk 31 GiB needs a 33 GiB root on remote (--disk + 2 GiB), above the plan's 32 GiB; lower --disk"}},
		{name: "ratio too low", slots: 1, sizes: sizes(2, 1024, 5120), wantErr: []string{"under 1 GiB per vCPU with --cpus 2; lower --cpus"}},
		{name: "1 vCPU 256M", slots: 1, sizes: sizes(1, 256, 5120), okErr: true},
		{name: "1 vCPU 512M", slots: 1, sizes: sizes(1, 512, 5120), okErr: true},
		{name: "1 vCPU 768M", slots: 1, sizes: sizes(1, 768, 5120), wantErr: []string{"not a whole number of GiB"}},
		{name: "slots above running limit", slots: 2, sizes: free, wantErr: []string{"--slots 2 is above the remote plan's limit of 1 sandbox at once; lower --slots"}},
		{name: "defaults name memory and slots", slots: 5, sizes: spec.Defaults, wantErr: []string{"--memory", "--slots 5"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, _ := serve(t, 200, freePlan)
			res, err := Preflight(t.Context(), remote(t, srv.URL), tt.slots, tt.sizes)
			if tt.okErr {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				if res.Plan != freePlanLine {
					t.Errorf("Plan = %q, want %q", res.Plan, freePlanLine)
				}
				return
			}
			if err == nil {
				t.Fatal("want a refusal")
			}
			for _, w := range tt.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err lacks %q:\n%v", w, err)
				}
			}
		})
	}
}

func TestRatioBoundaries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		cpus, mem int64
		want      string // substring; empty means allowed
	}{
		{1, 1024, ""},
		{1, 8192, ""},
		{1, 9216, "over 8 GiB per vCPU with --cpus 1; lower --memory"},
		{2, 2048, ""},
		{2, 16384, ""},
		{2, 17408, "over 8 GiB per vCPU"},
		{2, 1024, "under 1 GiB per vCPU"},
		{2, 512, "not a whole number of GiB"},
		{1, 1536, "not a whole number of GiB"},
	}
	for _, tt := range tests {
		got := ratio(tt.cpus, tt.mem)
		if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
			t.Errorf("ratio(%d, %d) = %q, want %q", tt.cpus, tt.mem, got, tt.want)
		}
	}
}

func TestSlotsAgainstMaxSandboxes(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, `{"max_sandboxes": 2, "max_concurrent_running": 10}`)
	_, err := Preflight(t.Context(), remote(t, srv.URL), 3, sizes(1, 1024, 5120))
	if err == nil || !strings.Contains(err.Error(), "--slots 3 is above the remote plan's limit of 2 sandboxes at once") {
		t.Errorf("err = %v", err)
	}
}

func TestOpenAPINameForTheConcurrencyCapIsHonoured(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, `{"max_concurrent_ephemeral_running": 1}`)
	_, err := Preflight(t.Context(), remote(t, srv.URL), 2, sizes(1, 1024, 5120))
	if err == nil || !strings.Contains(err.Error(), "--slots 2") {
		t.Errorf("err = %v", err)
	}
	// The live name wins when both are present.
	srv, _ = serve(t, 200, `{"max_concurrent_running": 4, "max_concurrent_ephemeral_running": 1}`)
	if _, err := Preflight(t.Context(), remote(t, srv.URL), 2, sizes(1, 1024, 5120)); err != nil {
		t.Errorf("err = %v, want none", err)
	}
}

func TestHeadroomWarning(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, `{"max_sandboxes": 5, "max_concurrent_running": 3, "total_sandboxes": 2, "concurrent_ephemeral_running": 2, "concurrent_persistent_running": 0}`)
	res, err := Preflight(t.Context(), remote(t, srv.URL), 2, sizes(1, 1024, 5120))
	if err != nil {
		t.Fatal(err)
	}
	want := "--slots 2 fits the plan but only 1 more sandbox can run now given the sandboxes already in the account; some Slots will retry until capacity frees up"
	if len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Errorf("Warnings = %q, want [%q]", res.Warnings, want)
	}
}

func TestHeadroomWarningWhenSandboxLimitIsUsedUp(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, `{"max_sandboxes": 3, "max_concurrent_running": 3, "total_sandboxes": 3, "concurrent_ephemeral_running": 0, "concurrent_persistent_running": 0}`)
	res, err := Preflight(t.Context(), remote(t, srv.URL), 1, sizes(1, 1024, 5120))
	if err != nil {
		t.Fatal(err)
	}
	want := "--slots 1 fits the plan but only 0 more sandboxes can run now given the sandboxes already in the account; some Slots will retry until capacity frees up"
	if len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Errorf("Warnings = %q, want [%q]", res.Warnings, want)
	}
	if strings.Contains(res.Warnings[0], "already running") {
		t.Errorf("warning blames running sandboxes: %q", res.Warnings[0])
	}
}

func TestNoHeadroomWarningWhenSlotsFitOrWhenRefused(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, `{"max_concurrent_running": 3, "concurrent_ephemeral_running": 1}`)
	res, err := Preflight(t.Context(), remote(t, srv.URL), 2, sizes(1, 1024, 5120))
	if err != nil || len(res.Warnings) != 0 {
		t.Errorf("res = %+v, err = %v, want neither", res, err)
	}
	// Over-subscribed account: headroom clamps at 0.
	srv, _ = serve(t, 200, `{"max_concurrent_running": 3, "concurrent_ephemeral_running": 5}`)
	res, err = Preflight(t.Context(), remote(t, srv.URL), 1, sizes(1, 1024, 5120))
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "only 0 more sandboxes") {
		t.Errorf("res = %+v, err = %v", res, err)
	}
}

func TestNullLimitsAreUnlimited(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, `{"max_sandboxes": null, "max_concurrent_running": null, "max_vcpus_per_sandbox": null,
		"max_memory_mib_per_sandbox": null, "max_disk_size_mib_per_sandbox": null, "max_uptime_minutes_per_sandbox": null}`)
	res, err := Preflight(t.Context(), remote(t, srv.URL), 50, sizes(8, 16384, 100*1024))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("Warnings = %q", res.Warnings)
	}
	if want := "remote plan: unlimited running / unlimited total"; res.Plan != want {
		t.Errorf("Plan = %q, want %q", res.Plan, want)
	}
}

func TestPlanLineShowsSubGiBSizes(t *testing.T) {
	t.Parallel()
	got := planLine(response{MaxMemoryMiB: ptr(1536), EphemeralRunning: 1, PersistentRunning: 1})
	if want := "remote plan: unlimited running / unlimited total, ≤1536 MiB RAM"; got != want {
		t.Errorf("planLine = %q, want %q", got, want)
	}
}

func ptr(v int64) *int64 { return &v }

func TestCallFailuresWarnAndContinue(t *testing.T) {
	t.Parallel()
	const prefix = "could not read plan limits: "
	const suffix = "; skipping quota checks"
	tests := []struct {
		name   string
		status int
		body   string
		reason string // substring of the reason
	}{
		{"cloud error body", 500, `{"error":{"code":"boom","message":"database is down"}}`, "HTTP 500: database is down"},
		{"older server", 404, `not found`, "HTTP 404"},
		{"bad key", 401, `{"error":{"code":"unauthorized","message":"invalid API key"}}`, "HTTP 401: invalid API key"},
		{"garbage JSON", 200, `<html>`, "not the expected JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, _ := serve(t, tt.status, tt.body)
			res, err := Preflight(t.Context(), remote(t, srv.URL), 5, spec.Defaults)
			if err != nil {
				t.Fatalf("err = %v, want none", err)
			}
			if len(res.Warnings) != 1 || !strings.HasPrefix(res.Warnings[0], prefix) || !strings.HasSuffix(res.Warnings[0], suffix) || !strings.Contains(res.Warnings[0], tt.reason) {
				t.Errorf("Warnings = %q", res.Warnings)
			}
			if want := "remote plan: unknown (could not read plan limits)"; res.Plan != want {
				t.Errorf("Plan = %q, want %q", res.Plan, want)
			}
		})
	}
}

func TestUnreachableServerWarns(t *testing.T) {
	t.Parallel()
	srv, _ := serve(t, 200, freePlan)
	b := remote(t, srv.URL)
	srv.Close()
	res, err := Preflight(t.Context(), b, 5, spec.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.HasPrefix(res.Warnings[0], "could not read plan limits: ") {
		t.Errorf("Warnings = %q", res.Warnings)
	}
}

func TestRequestShapeAndKeyNeverLeaks(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, 500, `{"error":{"message":"nope"}}`)
	// A trailing slash on the URL must not double up.
	b := remote(t, srv.URL+"/")
	res, err := Preflight(t.Context(), b, 1, spec.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	got := hits()
	if len(got) != 1 || got[0] != (hit{"GET", "/v1/quotas", "Bearer k"}) {
		t.Errorf("hits = %+v", got)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "Bearer") || strings.Contains(w, `"k"`) {
			t.Errorf("warning leaks the key: %q", w)
		}
	}
}

func TestLocalBackendMakesNoRequest(t *testing.T) {
	t.Parallel()
	srv, hits := serve(t, 200, freePlan)
	// The URL is set so that a request, if one were made, would reach srv.
	b := msbprofile.Backend{Kind: msbprofile.Local, Source: msbprofile.SourceDefault, URL: srv.URL}
	res, err := Preflight(t.Context(), b, 5, spec.Defaults)
	if err != nil || res.Plan != "" || len(res.Warnings) != 0 {
		t.Errorf("res = %+v, err = %v, want zero", res, err)
	}
	if n := len(hits()); n != 0 {
		t.Errorf("%d requests, want 0", n)
	}
}

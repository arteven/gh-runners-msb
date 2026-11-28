// Package quotas reads the remote plan's limits before a Pool creates
// anything, so settings that can never fit are refused up front instead of
// retried forever.
//
// The SDK has no quotas call, so this is a plain GET /v1/quotas with the
// resolved URL and key.
package quotas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

const (
	fetchTimeout = 10 * time.Second
	maxBody      = 1 << 20
)

// Result is what a passed preflight hands back.
type Result struct {
	// Plan is the banner's plan line; empty on local.
	Plan string
	// Warnings are for the user; none of them stops the Pool.
	Warnings []string
}

// response holds the fields of GET /v1/quotas that are used. A nil limit is
// not checked: null means unlimited for counts.
type response struct {
	MaxVCPUs     *int64 `json:"max_vcpus_per_sandbox"`
	MaxMemoryMiB *int64 `json:"max_memory_mib_per_sandbox"`
	MaxDiskMiB   *int64 `json:"max_disk_size_mib_per_sandbox"`
	MaxUptimeMin *int64 `json:"max_uptime_minutes_per_sandbox"`
	MaxRunning   *int64 `json:"max_concurrent_running"`
	// MaxEphemeralRunning is the name the OpenAPI document uses for
	// MaxRunning; the live API was measured returning max_concurrent_running.
	MaxEphemeralRunning *int64 `json:"max_concurrent_ephemeral_running"`
	MaxSandboxes        *int64 `json:"max_sandboxes"`

	TotalSandboxes    *int64 `json:"total_sandboxes"`
	EphemeralRunning  int64  `json:"concurrent_ephemeral_running"`
	PersistentRunning int64  `json:"concurrent_persistent_running"`
}

func (q response) maxRunning() *int64 {
	if q.MaxRunning != nil {
		return q.MaxRunning
	}
	return q.MaxEphemeralRunning
}

func (q response) running() int64 { return q.EphemeralRunning + q.PersistentRunning }

// Preflight checks the flags against the remote plan. On a local Backend it
// does nothing and makes no request. Any failure to read the plan is a warning
// and never an error; only settings the plan can never run are refused, with
// one line per flag to lower.
func Preflight(ctx context.Context, b msbprofile.Backend, slots int, s spec.Sizes) (Result, error) {
	if b.Kind != msbprofile.Remote {
		return Result{}, nil
	}
	q, err := fetch(ctx, b.URL, b.APIKey())
	if err != nil {
		return Result{
			Plan:     "remote plan: unknown (could not read plan limits)",
			Warnings: []string{fmt.Sprintf("could not read plan limits: %v; skipping quota checks", err)},
		}, nil
	}
	warnings, err := check(q, slots, s)
	return Result{Plan: planLine(q), Warnings: warnings}, err
}

// fetch never includes the key in its errors.
func fetch(ctx context.Context, baseURL, key string) (response, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/quotas", nil)
	if err != nil {
		return response{}, errors.New("bad API URL")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// url.Error carries the URL, which is not secret, but not the key.
		return response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return response{}, fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
			return response{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, e.Error.Message)
		}
		return response{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var q response
	if err := json.Unmarshal(body, &q); err != nil {
		return response{}, errors.New("response is not the expected JSON")
	}
	return q, nil
}

// check is the pure evaluation: every refusal in one joined error, headroom
// warnings only when nothing is refused.
func check(q response, slots int, s spec.Sizes) (warnings []string, err error) {
	var errs []error
	refuse := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	mem, cpus := int64(s.MemoryMiB), int64(s.CPUs)
	root := int64(s.DiskMiB) + spec.RemoteImageAllowanceMiB

	if q.MaxMemoryMiB != nil && mem > *q.MaxMemoryMiB {
		refuse("--memory %s is above the remote plan's %s per sandbox; lower --memory", sizeText(mem), sizeText(*q.MaxMemoryMiB))
	}
	if q.MaxVCPUs != nil && cpus > *q.MaxVCPUs {
		refuse("--cpus %d is above the remote plan's %d vCPUs per sandbox; lower --cpus", cpus, *q.MaxVCPUs)
	}
	if q.MaxDiskMiB != nil && root > *q.MaxDiskMiB {
		refuse("--disk %s needs a %s root on remote (--disk + %s), above the plan's %s; lower --disk",
			sizeText(int64(s.DiskMiB)), sizeText(root), sizeText(spec.RemoteImageAllowanceMiB), sizeText(*q.MaxDiskMiB))
	}
	if msg := ratio(cpus, mem); msg != "" {
		refuse("%s", msg)
	}
	if limit, ok := slotLimit(q); ok && int64(slots) > limit {
		refuse("--slots %d is above the remote plan's limit of %d %s at once; lower --slots", slots, limit, plural(limit, "sandbox", "sandboxes"))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	if room, ok := headroom(q); ok && int64(slots) > room {
		warnings = append(warnings, fmt.Sprintf(
			"--slots %d fits the plan but only %d more %s can run now given the sandboxes already in the account; some Slots will retry until capacity frees up",
			slots, room, plural(room, "sandbox", "sandboxes")))
	}
	return warnings, nil
}

// slotLimit is min(max_concurrent_running, max_sandboxes) over the limits
// that are set.
func slotLimit(q response) (int64, bool) {
	return minOf(q.maxRunning(), q.MaxSandboxes)
}

// headroom is how many more sandboxes can run now, clamped at 0.
func headroom(q response) (int64, bool) {
	var terms []*int64
	if m := q.maxRunning(); m != nil {
		v := *m - q.running()
		terms = append(terms, &v)
	}
	if q.MaxSandboxes != nil && q.TotalSandboxes != nil {
		v := *q.MaxSandboxes - *q.TotalSandboxes
		terms = append(terms, &v)
	}
	n, ok := minOf(terms...)
	return max(n, 0), ok
}

func minOf(vs ...*int64) (int64, bool) {
	var m int64
	found := false
	for _, v := range vs {
		if v != nil && (!found || *v < m) {
			m, found = *v, true
		}
	}
	return m, found
}

// ratio is the platform's vCPU/memory rule, which needs nothing from the
// response: 1 vCPU may have exactly 256 or 512 MiB; otherwise memory is a
// whole number of GiB with cpus <= GiB <= 8*cpus. It returns "" when the pair
// is allowed, else the refusal naming the flag to lower.
func ratio(cpus, memMiB int64) string {
	if cpus == 1 && (memMiB == 256 || memMiB == 512) {
		return ""
	}
	if memMiB%1024 != 0 {
		return fmt.Sprintf("--memory %s is not a whole number of GiB; remote needs whole GiB (or 256M/512M with --cpus 1); change --memory", sizeText(memMiB))
	}
	gib := memMiB / 1024
	switch {
	case gib < cpus:
		return fmt.Sprintf("--memory %s is under 1 GiB per vCPU with --cpus %d; lower --cpus", sizeText(memMiB), cpus)
	case gib > 8*cpus:
		return fmt.Sprintf("--memory %s is over 8 GiB per vCPU with --cpus %d; lower --memory", sizeText(memMiB), cpus)
	}
	return ""
}

func planLine(q response) string {
	count := func(v *int64) string {
		if v == nil {
			return "unlimited"
		}
		return fmt.Sprint(*v)
	}
	line := fmt.Sprintf("remote plan: %s running / %s total", count(q.maxRunning()), count(q.MaxSandboxes))
	if q.MaxVCPUs != nil {
		line += fmt.Sprintf(", ≤%d vCPU", *q.MaxVCPUs)
	}
	if q.MaxMemoryMiB != nil {
		line += ", ≤" + sizeText(*q.MaxMemoryMiB) + " RAM"
	}
	if q.MaxDiskMiB != nil {
		line += ", ≤" + sizeText(*q.MaxDiskMiB) + " disk"
	}
	if q.MaxUptimeMin != nil {
		line += fmt.Sprintf(", %d min uptime", *q.MaxUptimeMin)
	}
	return line
}

func sizeText(mib int64) string {
	if mib%1024 == 0 {
		return fmt.Sprintf("%d GiB", mib/1024)
	}
	return fmt.Sprintf("%d MiB", mib)
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

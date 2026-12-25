package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/pool"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

func TestParseSizesDefaultsMatchSpecDefaults(t *testing.T) {
	// The flag defaults are strings; pin them to spec.Defaults so they can't drift.
	cmd := newUpCmd()
	f := cmd.Flags()
	cpus, _ := f.GetInt("cpus")
	memory, _ := f.GetString("memory")
	disk, _ := f.GetString("disk")
	dockerDisk, _ := f.GetString("docker-disk")
	got, err := parseSizes(cpus, memory, disk, dockerDisk)
	if err != nil {
		t.Fatal(err)
	}
	if got != spec.Defaults {
		t.Errorf("flag defaults give %+v, want spec.Defaults %+v", got, spec.Defaults)
	}
}

func TestParseSizes(t *testing.T) {
	tests := []struct {
		name                     string
		cpus                     int
		memory, disk, dockerDisk string
		want                     spec.Sizes
		wantErr                  string // substring; empty means success
	}{
		{name: "custom", cpus: 4, memory: "8GiB", disk: "20G", dockerDisk: "10g",
			want: spec.Sizes{CPUs: 4, MemoryMiB: 8192, DiskMiB: 20480, DockerMiB: 10240}},
		{name: "max cpus", cpus: 255, memory: "4G", disk: "5G", dockerDisk: "2G",
			want: spec.Sizes{CPUs: 255, MemoryMiB: 4096, DiskMiB: 5120, DockerMiB: 2048}},
		{name: "cpus zero", cpus: 0, memory: "4G", disk: "5G", dockerDisk: "2G",
			wantErr: "--cpus must be at least 1, got 0"},
		{name: "cpus negative", cpus: -1, memory: "4G", disk: "5G", dockerDisk: "2G",
			wantErr: "--cpus must be at least 1, got -1"},
		{name: "cpus too many", cpus: 256, memory: "4G", disk: "5G", dockerDisk: "2G",
			wantErr: "--cpus must be at most 255, got 256"},
		{name: "bad memory", cpus: 2, memory: "4X", disk: "5G", dockerDisk: "2G",
			wantErr: `--memory: invalid size "4X"`},
		{name: "bad disk", cpus: 2, memory: "4G", disk: "0G", dockerDisk: "2G",
			wantErr: `--disk: invalid size "0G"`},
		{name: "bad docker-disk", cpus: 2, memory: "4G", disk: "5G", dockerDisk: "1.5G",
			wantErr: `--docker-disk: invalid size "1.5G"`},
		{name: "docker-disk equals disk", cpus: 2, memory: "4G", disk: "2G", dockerDisk: "2G",
			wantErr: "--docker-disk (2G) must be smaller than --disk (2G)"},
		{name: "docker-disk equals disk in MiB", cpus: 2, memory: "4G", disk: "2048M", dockerDisk: "2G",
			wantErr: "--docker-disk (2G) must be smaller than --disk (2048M)"},
		{name: "docker-disk greater than disk", cpus: 2, memory: "4G", disk: "2048M", dockerDisk: "3G",
			wantErr: "--docker-disk (3G) must be smaller than --disk (2048M)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSizes(tt.cpus, tt.memory, tt.disk, tt.dockerDisk)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestResolveLogDir(t *testing.T) {
	if f := newUpCmd().Flags().Lookup("logs"); f == nil || f.DefValue != "" {
		t.Fatalf("--logs flag = %v, want one defaulting to empty", f)
	}
	got, err := resolveLogDir("rel/logs")
	if err != nil || !filepath.IsAbs(got) || !strings.HasSuffix(got, filepath.FromSlash("rel/logs")) {
		t.Errorf("resolveLogDir(rel/logs) = %q, %v; want an absolute path", got, err)
	}
	t.Setenv("XDG_CACHE_HOME", "/cache")
	t.Setenv("HOME", "/home/x")
	got, err = resolveLogDir("")
	if err != nil || got != filepath.Join(userCache(t), "gh-runners-msb", "logs") {
		t.Errorf("resolveLogDir(\"\") = %q, %v", got, err)
	}
}

func userCache(t *testing.T) string {
	t.Helper()
	d, err := os.UserCacheDir()
	if err != nil {
		t.Skip(err)
	}
	return d
}

func TestImageConfig(t *testing.T) {
	tests := []struct {
		name, flag  string
		wantImage   string
		wantRefresh bool
	}{
		{"no flag refreshes the default", "", spec.DefaultImage, true},
		{"given image is used as given", "x/y:z", "x/y:z", false},
		{"the default ref passed by hand is never refreshed", spec.DefaultImage, spec.DefaultImage, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			image, refresh := imageConfig(tt.flag)
			if image != tt.wantImage || refresh != tt.wantRefresh {
				t.Errorf("imageConfig(%q) = (%q, %v), want (%q, %v)", tt.flag, image, refresh, tt.wantImage, tt.wantRefresh)
			}
		})
	}
}

func TestPoolStopped(t *testing.T) {
	if err := poolStopped(nil); err != nil {
		t.Errorf("poolStopped(nil) = %v, want nil", err)
	}
	cause := errors.New("self-test failed")
	err := poolStopped(cause)
	if err == nil || err.Error() != "Pool stopped: self-test failed" || !errors.Is(err, cause) {
		t.Errorf("poolStopped(err) = %v, want a wrapped %q", err, "Pool stopped: self-test failed")
	}
}

func TestParseCache(t *testing.T) {
	if c, err := parseCache(false, "nonsense", -1); c != nil || err != nil {
		t.Errorf("off = %+v, %v; want nothing", c, err)
	}
	f := newUpCmd().Flags()
	if on, _ := f.GetBool("cache"); on {
		t.Error("--cache must be off by default")
	}
	growth, _ := f.GetString("cache-min-growth")
	gap, _ := f.GetDuration("cache-save-gap")
	c, err := parseCache(true, growth, gap)
	if err != nil || c.MinGrowth != 100<<20 || c.SaveGap != 30*time.Minute {
		t.Errorf("defaults = %+v, %v", c, err)
	}
	if _, err := parseCache(true, "x", gap); err == nil || !strings.Contains(err.Error(), "--cache-min-growth") {
		t.Errorf("bad growth: %v", err)
	}
	if _, err := parseCache(true, growth, -time.Second); err == nil || !strings.Contains(err.Error(), "--cache-save-gap") {
		t.Errorf("negative gap: %v", err)
	}
}

func TestPlaceCache(t *testing.T) {
	remote := msbprofile.Backend{Kind: msbprofile.Remote, Source: msbprofile.SourceSaved, Profile: "work", URL: msbprofile.DefaultURL}
	if err := placeCache(nil, remote, "abc"); err != nil {
		t.Errorf("without --cache: %v", err)
	}
	if err := placeCache(&pool.CacheConfig{}, remote, "abc"); err == nil || !strings.Contains(err.Error(), "--cache works on the local Backend only") {
		t.Errorf("remote: %v", err)
	}
	c := &pool.CacheConfig{}
	if err := placeCache(c, msbprofile.Backend{Kind: msbprofile.Local}, "abc"); err != nil || c.Dir != filepath.Join(userCache(t), "gh-runners-msb", "cache", "abc") {
		t.Errorf("local: %q, %v", c.Dir, err)
	}
}

func TestCacheRaisesTheDefaultSizes(t *testing.T) {
	for args, want := range map[string]string{
		"--cache --disk 5G":                  "--docker-disk (10G) must be smaller than --disk (5G)",
		"--cache --docker-disk 20G":          "--docker-disk (20G) must be smaller than --disk (14G)",
		"--docker-disk 6G":                   "--docker-disk (6G) must be smaller than --disk (5G)",
		"--cache --disk 5G --docker-disk 5G": "--docker-disk (5G) must be smaller than --disk (5G)",
	} {
		cmd := newUpCmd()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		cmd.SetArgs(append([]string{"-R", "o/r"}, strings.Fields(args)...))
		if err := cmd.Execute(); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
}

func TestPublicRule(t *testing.T) {
	for _, tc := range []struct {
		o    upOptions
		want publicRule
	}{
		{upOptions{}, publicRefuse},
		{upOptions{allowPublic: true}, publicAllow},
		{upOptions{cache: &pool.CacheConfig{}}, publicNoCache},
		{upOptions{cache: &pool.CacheConfig{}, allowPublic: true}, publicNoCache},
	} {
		if got := publicRuleFor(tc.o); got != tc.want {
			t.Errorf("cache %v, allowPublic %v: rule = %d, want %d", tc.o.cache != nil, tc.o.allowPublic, got, tc.want)
		}
	}
}

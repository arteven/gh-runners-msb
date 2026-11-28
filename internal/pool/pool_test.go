package pool

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

func TestNewSpecFollowsTheBackend(t *testing.T) {
	cfg := Config{Sizes: spec.Defaults, Image: "img:1", Identity: identity.NewPool("id", "github.com/o/r", "l")}
	p := &runner{spec: newSpec(cfg)}
	if p.spec.DockerLoop || p.dockerLoopMiB() != 0 {
		t.Errorf("zero Backend must be local: %+v", p.spec)
	}
	cfg.Backend.Kind = msbprofile.Remote
	p = &runner{spec: newSpec(cfg)}
	if !p.spec.DockerLoop || p.dockerLoopMiB() != spec.Defaults.DockerMiB {
		t.Errorf("remote must loop-mount docker storage: %+v", p.spec)
	}
}

// A cancelled parent context is a clean stop (exit 0), and the banner names
// the Backend, never the key.
func TestBannerShowsBackendAndParentCancellationIsACleanStop(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	b := msbprofile.Backend{Kind: msbprofile.Remote, Source: msbprofile.SourceSaved, Profile: "work", URL: msbprofile.DefaultURL}
	err := Run(ctx, Config{
		Slots: 1, Label: "l", Repo: "o/r", Identity: identity.NewPool("id", "github.com/o/r", "l"),
		GitHub: &githubtest.Fake{}, Backend: b, Plan: "remote plan: 1 running / 3 total", LogDir: t.TempDir(), Out: &out, Err: &out,
	})
	if err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	for _, w := range []string{
		`backend: remote (profile "work", saved) → https://api.microsandbox.dev`,
		"[pool] remote plan: 1 running / 3 total",
	} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("banner lacks %q:\n%s", w, out.String())
		}
	}
	if strings.Index(out.String(), "remote plan:") < strings.Index(out.String(), "backend:") {
		t.Errorf("plan line should follow the backend line:\n%s", out.String())
	}
}

func TestRunNeedsALogDir(t *testing.T) {
	err := Run(t.Context(), Config{Slots: 1, Identity: identity.NewPool("id", "github.com/o/r", "l"), GitHub: &githubtest.Fake{}})
	if err == nil || !strings.Contains(err.Error(), "log directory") {
		t.Errorf("Run = %v, want a log directory error", err)
	}
}

func TestRunCreatesAMissingLogDirPrivate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := filepath.Join(t.TempDir(), "x", "logs")
	var out bytes.Buffer
	err := Run(ctx, Config{
		Slots: 1, Identity: identity.NewPool("id", "github.com/o/r", "l"),
		GitHub: &githubtest.Fake{}, LogDir: dir, Out: &out, Err: &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("log dir = %v, %v; want 0700", fi, err)
	}
}

func TestWarnfWritesAPoolLine(t *testing.T) {
	var buf bytes.Buffer
	Warnf(&buf, "plan %s", "x")
	ok, _ := regexp.MatchString(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d \[pool\] plan x\n$`, buf.String())
	if !ok {
		t.Errorf("Warnf wrote %q", buf.String())
	}
}

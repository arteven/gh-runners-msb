package pool

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		GitHub: &githubtest.Fake{}, Backend: b, LogDir: t.TempDir(), Out: &out, Err: &out,
	})
	if err != nil {
		t.Errorf("Run = %v, want nil", err)
	}
	want := `backend: remote (profile "work", saved) → https://api.microsandbox.dev`
	if !strings.Contains(out.String(), want) {
		t.Errorf("banner lacks %q:\n%s", want, out.String())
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

func newTestRunner(out *bytes.Buffer) *runner {
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	_, cancel := context.WithCancel(context.Background())
	return &runner{con: &console{out: out, err: out, now: now}, cancel: cancel}
}

// The tail prints on the first failure of a streak only, and every failure is
// one line with the reason and its log directory.
func TestReportFailurePrintsTheTailOnlyForTheFirstFailure(t *testing.T) {
	var out bytes.Buffer
	p := newTestRunner(&out)
	res := attempt{err: errors.New("runner exited with status 3"), dir: "/logs/r1", tail: []string{"boom", "bang"}}

	p.reportFailure("slot 1", res, 2300*time.Millisecond, true)
	want := "2026-01-02 03:04:05 [slot 1] runner exited with status 3 (logs: /logs/r1); retrying in 2.3s\n" +
		"2026-01-02 03:04:05 [slot 1]   | boom\n" +
		"2026-01-02 03:04:05 [slot 1]   | bang\n"
	if out.String() != want {
		t.Errorf("first failure:\n%s\nwant:\n%s", out.String(), want)
	}

	out.Reset()
	p.reportFailure("slot 1", res, 4*time.Second, false)
	if strings.Contains(out.String(), "|") || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("later failure printed a tail:\n%s", out.String())
	}

	out.Reset()
	p.reportFailure("slot 1", attempt{err: errors.New("log directory for x: denied")}, time.Second, false)
	if strings.Contains(out.String(), "logs:") {
		t.Errorf("no directory, yet: %s", out.String())
	}
}

// The first fatal wins, even when a parent cancellation came before it.
func TestFatalKeepsTheFirstError(t *testing.T) {
	var out bytes.Buffer
	p := newTestRunner(&out)
	if p.fatalErr() != nil {
		t.Fatal("fatalErr before any fatal")
	}
	first := errors.New("first")
	p.fatal(first)
	p.fatal(errors.New("second"))
	if !errors.Is(p.fatalErr(), first) {
		t.Errorf("fatalErr = %v, want first", p.fatalErr())
	}
}

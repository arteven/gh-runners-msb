package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/repository"
)

// jobServer answers each path (with its query dropped) from routes, else 404.
func jobServer(t *testing.T, routes map[string]string) (*adapter, *[]string) {
	t.Helper()
	paths := new([]string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		body, ok := routes[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			body = `{"message":"Not Found"}`
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return newAdapter(repository.Repository{Host: "github.com", Owner: "o", Name: "r"}, func(string) string { return "t" }, rewrite{u}), paths
}

var began = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func run(id int, event, branch, headRepo string) string {
	return fmt.Sprintf(`{"id":%d,"path":".github/workflows/ci.yml","event":%q,"status":"in_progress","head_branch":%q,"head_sha":"abc","updated_at":"2026-01-01T12:10:00Z","repository":{"full_name":"o/r"},"head_repository":%s}`, id, event, branch, headRepo)
}

func job(name, runner string, id int) string {
	return fmt.Sprintf(`{"name":%q,"status":"completed","conclusion":"success","runner_id":%d,"runner_name":%q}`, name, id, runner)
}

func TestRunnerJob(t *testing.T) {
	const own = `{"full_name":"o/r"}`
	routes := func(run2, compare string) map[string]string {
		return map[string]string{
			// Run 1 ended long before the Runner started: never opened.
			"/repos/o/r/actions/runs": `{"workflow_runs":[{"id":1,"status":"completed","updated_at":"2026-01-01T09:00:00Z"},` +
				run(3, "push", "main", own) + `,` + run2 + `]}`,
			// Same name with another ID, and same ID with another name, are other jobs.
			"/repos/o/r/actions/runs/3/jobs": `{"jobs":[` + job("a", "me", 8) + `,` + job("b", "you", 7) + `]}`,
			"/repos/o/r/actions/runs/2/jobs": `{"jobs":[` + job("build", "me", 7) + `]}`,
			"/repos/o/r":                     `{"default_branch":"main"}`,
			"/repos/o/r/branches/main":       `{"commit":{"sha":"tip"}}`,
			"/repos/o/r/compare/tip...abc":   `{"status":"` + compare + `"}`,
		}
	}
	base := Job{
		Name: "build", Workflow: ".github/workflows/ci.yml", Event: "push", Status: "completed", Conclusion: "success",
		Branch: "main", DefaultBranch: "main", Repo: "o/r", HeadRepo: "o/r", OnDefaultBranch: true,
	}
	with := func(f func(*Job)) Job { j := base; f(&j); return j }
	tests := []struct {
		name, run, compare string
		want               Job
	}{
		{"tip of the default branch", run(2, "push", "main", own), "identical", base},
		{"older commit of it", run(2, "push", "main", own), "behind", base},
		{"tag named like it", run(2, "push", "main", own), "diverged", with(func(j *Job) { j.OnDefaultBranch = false })},
		{"unmerged commit under its name", run(2, "push", "main", own), "ahead", with(func(j *Job) { j.OnDefaultBranch = false })},
		{"fork pull request from its main", run(2, "pull_request", "main", `{"full_name":"evil/r"}`), "ahead",
			with(func(j *Job) { j.Event, j.HeadRepo, j.OnDefaultBranch = "pull_request", "evil/r", false })},
		{"deleted fork", run(2, "pull_request", "x", `null`), "",
			with(func(j *Job) { j.Event, j.Branch, j.HeadRepo, j.OnDefaultBranch = "pull_request", "x", "", false })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, paths := jobServer(t, routes(tt.run, tt.compare))
			got, err := a.RunnerJob(t.Context(), "me", 7, began)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got  %+v\nwant %+v", got, tt.want)
			}
			if strings.Contains(strings.Join(*paths, " "), "/runs/1/") {
				t.Error("looked into a run that ended before the Runner started")
			}
		})
	}
}

func TestRunnerJobNotFoundAndErrors(t *testing.T) {
	a, _ := jobServer(t, map[string]string{"/repos/o/r/actions/runs": `{"workflow_runs":[]}`})
	if _, err := a.RunnerJob(t.Context(), "me", 7, began); !errors.Is(err, ErrJobNotFound) {
		t.Errorf("err = %v, want ErrJobNotFound", err)
	}
	// A lookup that breaks half way is an error, never a job with gaps.
	a, _ = jobServer(t, map[string]string{
		"/repos/o/r/actions/runs":        `{"workflow_runs":[` + run(2, "push", "main", `{"full_name":"o/r"}`) + `]}`,
		"/repos/o/r/actions/runs/2/jobs": `{"jobs":[` + job("build", "me", 7) + `]}`,
		"/repos/o/r":                     `{"default_branch":"main"}`,
	})
	if j, err := a.RunnerJob(t.Context(), "me", 7, began); err == nil || errors.Is(err, ErrJobNotFound) || j != (Job{}) {
		t.Errorf("got %+v, %v; want only an error", j, err)
	}
}

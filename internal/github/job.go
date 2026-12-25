package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// PROTOTYPE, used only by `up --cache`.

// ErrJobNotFound is returned when GitHub lists no job for a Runner.
var ErrJobNotFound = errors.New("no job found for the runner")

// Job is the job one Runner ran and where it came from, as GitHub reports it.
// Nothing in it comes from the Runner. A field GitHub left out is empty, which
// no trust rule accepts.
type Job struct {
	Name       string
	Workflow   string // path of the workflow file
	Event      string
	Status     string // "completed" once Conclusion is final
	Conclusion string

	Branch        string // the run's head branch; for a tag push, the tag
	DefaultBranch string
	Repo          string // OWNER/REPO the run belongs to
	HeadRepo      string // OWNER/REPO the code came from; a fork's for its pull requests
	// OnDefaultBranch is whether the run's commit is part of the default
	// branch. It tells a push to the branch from a push of a tag of that name.
	// Looked up only for a completed job whose Branch is DefaultBranch.
	OnDefaultBranch bool
}

const (
	jobTimeout  = 30 * time.Second
	jobRunPages = 2 // of 100 runs, newest first
	// clockSlack allows for a host clock ahead of GitHub's.
	clockSlack = 5 * time.Minute
)

func (a *adapter) RunnerJob(ctx context.Context, name string, id int64, since time.Time) (Job, error) {
	ctx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	c, err := a.client()
	if err != nil {
		return Job{}, err
	}
	repo := fmt.Sprintf("repos/%s/%s", a.repo.Owner, a.repo.Name)
	since = since.Add(-clockSlack)
	type fullName struct {
		FullName string `json:"full_name"`
	}
	for page := 1; page <= jobRunPages; page++ {
		var runs struct {
			Runs []struct {
				ID         int64     `json:"id"`
				Path       string    `json:"path"`
				Event      string    `json:"event"`
				Status     string    `json:"status"`
				HeadBranch string    `json:"head_branch"`
				HeadSHA    string    `json:"head_sha"`
				UpdatedAt  time.Time `json:"updated_at"`
				Repo       fullName  `json:"repository"`
				HeadRepo   fullName  `json:"head_repository"`
			} `json:"workflow_runs"`
		}
		if err := getJSON(ctx, c, fmt.Sprintf("%s/actions/runs?per_page=100&page=%d", repo, page), &runs); err != nil {
			return Job{}, fmt.Errorf("list workflow runs: %w", err)
		}
		for _, r := range runs.Runs {
			// A run that ended before this Runner started cannot hold its job.
			if r.Status == "completed" && r.UpdatedAt.Before(since) {
				continue
			}
			j, ok, err := findJob(ctx, c, fmt.Sprintf("%s/actions/runs/%d/jobs", repo, r.ID), name, id)
			if err != nil {
				return Job{}, err
			}
			if !ok {
				continue
			}
			j.Workflow, j.Event, j.Branch = r.Path, r.Event, r.HeadBranch
			j.Repo, j.HeadRepo = r.Repo.FullName, r.HeadRepo.FullName
			return a.checkBranch(ctx, c, repo, r.HeadSHA, j)
		}
		if len(runs.Runs) < 100 {
			break
		}
	}
	return Job{}, ErrJobNotFound
}

// findJob looks for the job that ran on the Runner with this name and ID.
func findJob(ctx context.Context, c *api.RESTClient, path, name string, id int64) (Job, bool, error) {
	for page := 1; ; page++ {
		var resp struct {
			Jobs []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				RunnerID   int64  `json:"runner_id"`
				RunnerName string `json:"runner_name"`
			} `json:"jobs"`
		}
		if err := getJSON(ctx, c, fmt.Sprintf("%s?filter=latest&per_page=100&page=%d", path, page), &resp); err != nil {
			return Job{}, false, fmt.Errorf("list jobs: %w", err)
		}
		for _, j := range resp.Jobs {
			if j.RunnerName == name && j.RunnerID == id {
				return Job{Name: j.Name, Status: j.Status, Conclusion: j.Conclusion}, true, nil
			}
		}
		if len(resp.Jobs) < 100 {
			return Job{}, false, nil
		}
	}
}

// checkBranch fills in DefaultBranch and OnDefaultBranch.
func (a *adapter) checkBranch(ctx context.Context, c *api.RESTClient, repo, sha string, j Job) (Job, error) {
	var info struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := getJSON(ctx, c, repo, &info); err != nil {
		return Job{}, fmt.Errorf("get repository: %w", err)
	}
	j.DefaultBranch = info.DefaultBranch
	if j.Status != "completed" || j.Branch == "" || j.Branch != j.DefaultBranch || sha == "" {
		return j, nil
	}
	// By commit, not by name: a tag may share the branch's name.
	var branch struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := getJSON(ctx, c, repo+"/branches/"+url.PathEscape(j.DefaultBranch), &branch); err != nil {
		return Job{}, fmt.Errorf("get default branch: %w", err)
	}
	if branch.Commit.SHA == "" {
		return Job{}, errors.New("get default branch: response lacks its commit")
	}
	var cmp struct {
		Status string `json:"status"`
	}
	if err := getJSON(ctx, c, fmt.Sprintf("%s/compare/%s...%s?per_page=1", repo, branch.Commit.SHA, sha), &cmp); err != nil {
		return Job{}, fmt.Errorf("compare with default branch: %w", err)
	}
	j.OnDefaultBranch = cmp.Status == "identical" || cmp.Status == "behind"
	return j, nil
}

func getJSON(ctx context.Context, c *api.RESTClient, path string, v any) error {
	return c.DoWithContext(ctx, http.MethodGet, path, nil, v)
}

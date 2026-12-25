//go:build cacheprobe

// PROBE for #62, throwaway, never merge.
//
// Runs the real Pool with `up --cache` on real local microVMs, against the fake
// GitHub and a Runner image whose run.sh does real "jobs" (testdata/runner). It
// needs Linux, KVM and that image; .github/workflows/cache-probe.yml runs it:
//
//	PROBE_IMAGE_TAR=/tmp/probe.tar PROBE_TOKEN=... PROBE_REPO=OWNER/REPO PROBE_REF=refs/heads/...
//	PROBE_SHA_1=<older> PROBE_SHA_2=<newer> PROBE_PR_REF=refs/pull/N/merge PROBE_PR_SHA=... go test -tags cacheprobe -timeout 36m -v ./internal/cacheprobe/
//
// Results are lines "PROBE <question> <key>=<value> ...". An answer the probe
// could not get has failed=<cause> and turns the test red: timeout, guest-exit
// (the command failed), missing-prerequisite (an earlier step failed), pool (the
// Pool or msb returned an error) or probe-broken. A bad but valid answer, such
// as ok=false, is an observation and does not.
//
//	pool     the Pool's own lines, with seconds since the Pool started
//	runner   one Runner's life, timed on the host
//	tool     one step of a job, timed and metered in the guest
//	action   how a real action got its tool, from its own log
//	git, leak   actions/checkout and the kept .git folder; numbers of files with the token
//	contributor the steps that received most
//	apt, docker-build, owner, folder, missed, background, leftovers, rules, rustup, env
//	         findings of a job; see testdata/runner/job.sh
//	expect   what the prototype promises, and whether it held
package cacheprobe

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/github/githubtest"
	"github.com/arteven/gh-runners-msb/internal/guest"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/pool"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

// A localhost/ tag keeps msb from ever looking up registry credentials.
const image = "localhost/gh-runners-msb-cacheprobe:ci"

var (
	big   = spec.Sizes{CPUs: 2, MemoryMiB: 4096, DiskMiB: 16 << 10, DockerMiB: 10 << 10}
	small = spec.Sizes{CPUs: 2, MemoryMiB: 2048, DiskMiB: 6 << 10, DockerMiB: 2 << 10}

	summary *os.File
	outMu   sync.Mutex

	token string // the workflow's own, for actions/checkout in the jobs
	// redact removes it from everything this test prints.
	redact = strings.NewReplacer()
)

// ---- output ----------------------------------------------------------------

// say prints one result line; rest is already formatted.
func say(question, rest string) {
	outMu.Lock()
	defer outMu.Unlock()
	rest = redact.Replace(rest)
	fmt.Printf("PROBE %s %s\n", question, rest)
	if summary != nil {
		s := strings.NewReplacer("|", `\|`, "<", "&lt;").Replace(rest)
		if len(s) > 600 {
			s = strings.ToValidUTF8(s[:600], "") + " ..."
		}
		fmt.Fprintf(summary, "| %s | %s |\n", question, s)
	}
}

func kv(pairs ...any) string {
	var out []string
	for i := 0; i+1 < len(pairs); i += 2 {
		v := fmt.Sprint(pairs[i+1])
		if d, ok := pairs[i+1].(time.Duration); ok {
			v = "none"
			if d >= 0 {
				v = strconv.FormatFloat(d.Seconds(), 'f', 1, 64)
			}
		}
		if v == "" || strings.ContainsAny(v, " \t\r\n\"") {
			v = strconv.Quote(v)
		}
		out = append(out, fmt.Sprintf("%v=%s", pairs[i], v))
	}
	return strings.Join(out, " ")
}

func plain(prefix, line string) {
	outMu.Lock()
	defer outMu.Unlock()
	fmt.Printf("  %s| %s\n", prefix, redact.Replace(line))
}

// ---- setup -----------------------------------------------------------------

func TestMain(m *testing.M) { os.Exit(testMain(m)) }

func testMain(m *testing.M) int {
	tar := os.Getenv("PROBE_IMAGE_TAR")
	if tar == "" {
		fmt.Println("PROBE_IMAGE_TAR unset; skipping the probe")
		return 0
	}
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			summary = f
			defer f.Close()
			fmt.Fprint(f, "## Cache probe\n\n| Question | Result |\n|---|---|\n")
		}
	}
	token = os.Getenv("PROBE_TOKEN")
	os.Unsetenv("PROBE_TOKEN") // msb and the VMs' host processes do not need it
	if token != "" {
		redact = strings.NewReplacer(token, "***", base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)), "***")
	}
	if err := setup(tar); err != nil {
		say("setup", kv("failed", "probe-broken", "error", err))
		return 1
	}
	return m.Run()
}

func setup(tar string) error {
	if token == "" {
		return errors.New("PROBE_TOKEN is empty")
	}
	for _, k := range []string{"PROBE_REPO", "PROBE_REF", "PROBE_SHA_1", "PROBE_SHA_2", "PROBE_PR_REF", "PROBE_PR_SHA"} {
		if os.Getenv(k) == "" {
			return fmt.Errorf("%s is empty", k)
		}
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("KVM is not usable: %w", err)
	}
	f.Close()
	// Local Backend whatever the machine has configured, as the Pool's tests do.
	dir, err := os.MkdirTemp("", "msb-config-")
	if err != nil {
		return err
	}
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"version":1}`), 0o644); err != nil {
		return err
	}
	os.Setenv("MSB_CONFIG_PATH", cfg)
	for _, k := range []string{"MSB_BACKEND", "MSB_PROFILE", "MSB_API_KEY", "MSB_API_URL"} {
		os.Unsetenv(k)
	}
	// Bounded by the test binary's own timeout; neither call may be cancelled.
	begin := time.Now()
	if _, err := microsandbox.EnsureRuntime(context.Background(), microsandbox.RuntimeConfig{}, microsandbox.InstallOptions{}); err != nil {
		return fmt.Errorf("EnsureRuntime: %w", err)
	}
	install := time.Since(begin)
	begin = time.Now()
	if _, err := microsandbox.Image.Load(context.Background(), tar, image); err != nil {
		return fmt.Errorf("Image.Load: %w", err)
	}
	version, _ := microsandbox.RuntimeVersion()
	say("setup", kv("msb", version, "install_s", install, "image_load_s", time.Since(begin)))
	return nil
}

// ---- jobs and the fake GitHub ----------------------------------------------

type job struct {
	args string     // what run.sh gets
	gh   github.Job // what GitHub says about it afterwards
	// Promises of the prototype; empty is not checked.
	sees    string // the markers the job finds
	verdict string // part of the Pool's save line
	stopped bool   // a process it left behind is stopped and the disk unmounted
}

// push is a successful job for a push to the default branch: trusted.
func push() github.Job {
	return github.Job{
		Name: "probe", Workflow: ".github/workflows/probe.yml", Event: "push", Status: "completed", Conclusion: "success",
		Branch: "main", DefaultBranch: "main", Repo: "o/r", HeadRepo: "o/r", OnDefaultBranch: true,
	}
}

// port gives the k-th Runner that registers the k-th job, and "idle" after the
// last. As on GitHub, a Runner is busy until its job is over and gone after
// that, when deleting it succeeds (404).
type port struct {
	*githubtest.Fake
	jobs []job

	mu     sync.Mutex
	next   int
	byID   map[int64]int
	byName map[string]int
	ids    map[string]int64
	// deletes counts DeleteRunner calls that succeeded, by Runner ID.
	deletes map[int64]int
}

func (p *port) DeleteRunner(ctx context.Context, id int64) error {
	err := p.Fake.DeleteRunner(ctx, id)
	if err == nil {
		p.mu.Lock()
		p.deletes[id]++
		p.mu.Unlock()
	}
	return err
}

func (p *port) GenerateJITConfig(ctx context.Context, name string, labels []string) (github.JITConfig, error) {
	c, err := p.Fake.GenerateJITConfig(ctx, name, labels)
	if err != nil {
		return c, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	c.Encoded = "idle"
	if p.next < len(p.jobs) {
		c.Encoded = "token=" + token + " " + p.jobs[p.next].args
		p.byID[c.RunnerID], p.byName[name], p.ids[name] = p.next, p.next, c.RunnerID
		p.next++
		p.SetBusy(c.RunnerID, true)
	}
	return c, nil
}

func (p *port) RunnerJob(_ context.Context, _ string, id int64, _ time.Time) (github.Job, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k, ok := p.byID[id]; ok {
		return p.jobs[k].gh, nil
	}
	return github.Job{}, github.ErrJobNotFound
}

func (p *port) jobOf(name string) (k int, id int64, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k, ok = p.byName[name]
	return k, p.ids[name], ok
}

// ---- one Pool --------------------------------------------------------------

type scenario struct {
	name  string
	slots int
	sizes spec.Sizes
	cache *pool.CacheConfig
	jobs  []job
	limit time.Duration // for all jobs together
	// drain starts the Drain as soon as the first job is over, while its Runner
	// still cleans up the cache.
	drain bool
}

// runner is what the host saw of one Runner, from its host.log.
type runner struct {
	name, slot string
	dir        string
	off        int64
	at         map[string]time.Time
	lease      string // the Pool's line about the copy
	verdict    string // the Pool's line about the save
	unmount    string // the prelude's line
	stopped    int    // processes the prelude stopped
	sees       string
	replaced   bool // the Slot moved on and this Runner has no "finished" line
}

func (r *runner) between(a, b string) time.Duration {
	if r.at[a].IsZero() || r.at[b].IsZero() {
		return -1
	}
	return r.at[b].Sub(r.at[a])
}

func (r *runner) over() bool { return r.replaced || !r.at["finished"].IsZero() }

type watch struct {
	t       *testing.T
	sc      scenario
	gh      *port
	prefix  string
	logs    string
	runners []*runner
}

// scan reads what is new in every host.log. Polled, so times are up to 50 ms late.
func (w *watch) scan() {
	now := time.Now()
	dirs, _ := filepath.Glob(filepath.Join(w.logs, w.prefix+"*"))
	for _, dir := range dirs {
		name := filepath.Base(dir)
		slot, _, _ := strings.Cut(strings.TrimPrefix(name, w.prefix), "-")
		var r *runner
		for _, x := range w.runners {
			if x.name == name {
				r = x
			}
		}
		if r == nil {
			r = &runner{name: name, slot: slot, dir: dir, at: map[string]time.Time{"seen": now}}
			for _, x := range w.runners {
				if slot != "0" && x.slot == slot && !x.over() {
					w.read(x, now) // its last lines
					x.replaced = !x.over()
				}
			}
			w.runners = append(w.runners, r)
		}
		w.read(r, now)
	}
}

func (w *watch) read(r *runner, now time.Time) {
	b, err := os.ReadFile(filepath.Join(r.dir, "host.log"))
	if err != nil || int64(len(b)) <= r.off {
		return
	}
	b = b[r.off:]
	end := strings.LastIndexByte(string(b), '\n') + 1
	r.off += int64(end)
	mark := func(k string) {
		if r.at[k].IsZero() {
			r.at[k] = now
		}
	}
	for line := range strings.Lines(string(b[:end])) {
		line = strings.TrimRight(line, "\r\n")
		_, msg, fromPool := strings.Cut(line, "] ")
		if fromPool = fromPool && strings.HasPrefix(line, "20"); !fromPool {
			msg = line
		}
		switch {
		case strings.HasPrefix(msg, "@probe "):
			q, rest, _ := strings.Cut(strings.TrimPrefix(msg, "@probe "), " ")
			say(q, "scenario="+w.sc.name+" "+rest)
			if strings.Contains(rest, " failed=") || strings.HasPrefix(rest, "failed=") {
				w.t.Errorf("%s: %s", q, redact.Replace(rest))
			}
			if _, s, ok := strings.Cut(rest, " sees="); ok {
				r.sees, _, _ = strings.Cut(s, " ")
			}
		case msg == "@event listening":
			mark("listening")
		case msg == "@event done":
			mark("done")
			if _, id, ok := w.gh.jobOf(r.name); ok {
				w.gh.SetBusy(id, false)
			}
		case msg == guest.JobOver:
			plain(w.sc.name, msg)
			mark("job-over")
		case msg == "Docker ready; starting GitHub listener":
			mark("docker")
		case fromPool && strings.HasPrefix(msg, "cache: v"):
			mark("lease")
			r.lease = msg
		case fromPool && msg == "runner "+r.name+" started":
			mark("started")
		case fromPool && strings.HasPrefix(msg, "runner finished"):
			mark("finished")
		case fromPool && strings.HasPrefix(msg, "cache: "):
			r.verdict = strings.TrimPrefix(msg, "cache: ")
		case strings.HasPrefix(msg, "cache: "):
			plain(w.sc.name, msg)
			if strings.HasPrefix(msg, "cache: stopped process") {
				r.stopped++
			}
			if strings.Contains(msg, "unmount") || strings.Contains(msg, "did not stop") {
				mark("unmounted")
				r.unmount = strings.TrimPrefix(msg, "cache: ")
			}
		case strings.HasPrefix(msg, "  ") && r.slot != "0": // a failed step's output
			plain(w.sc.name, strings.TrimSpace(msg))
		}
	}
}

// ofJob is the Runner that got job k, or nil.
func (w *watch) ofJob(k int) *runner {
	for _, r := range w.runners {
		if n, _, ok := w.gh.jobOf(r.name); ok && n == k {
			return r
		}
	}
	return nil
}

func (w *watch) allOver() bool {
	for k := range w.sc.jobs {
		if r := w.ofJob(k); r == nil || !r.over() {
			return false
		}
	}
	return true
}

// stuck is a Pool that keeps failing before a Runner gets its job.
func (w *watch) stuck() bool {
	n := 0
	for _, r := range w.runners {
		if _, _, ok := w.gh.jobOf(r.name); !ok && r.replaced {
			n++
		}
	}
	return n > 2
}

// console prints the Pool's own lines as they come, those about the cache as results.
type console struct {
	mu    sync.Mutex
	name  string
	begin time.Time
	part  string
}

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.part += string(p)
	for {
		line, rest, ok := strings.Cut(c.part, "\n")
		if !ok {
			return len(p), nil
		}
		c.part = rest
		if len(line) > 20 && strings.HasPrefix(line, "20") {
			line = line[20:] // the date
		}
		if strings.Contains(line, "] cache") {
			say("pool", kv("scenario", c.name, "t", time.Since(c.begin), "line", line))
		} else {
			plain(c.name, line)
		}
	}
}

// play runs sc's Pool until every job is over, drains it and reports.
func play(t *testing.T, sc scenario) {
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		say("scenario", kv("scenario", sc.name, "failed", "pool", "error", err))
		t.Fatal(err)
	}
	sandboxes := lc.Sandboxes()
	repo := os.Getenv("PROBE_REPO")
	id := identity.NewPool("cacheprobe", "github.com/"+repo, sc.name) // each scenario its own Pool ID
	gh := &port{Fake: &githubtest.Fake{}, jobs: sc.jobs, byID: map[int64]int{}, byName: map[string]int{}, ids: map[string]int64{}, deletes: map[int64]int{}}
	w := &watch{t: t, sc: sc, gh: gh, prefix: id.Prefix(), logs: filepath.Join(t.TempDir(), "logs")}
	con := &console{name: sc.name, begin: time.Now()}

	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	drain := make(chan struct{})
	done := make(chan error, 1)
	state := t.TempDir()
	go func() {
		done <- pool.Run(ctx, pool.Config{
			Slots: sc.slots, Label: "probe", Repo: repo, Identity: id, Sizes: sc.sizes, Image: image,
			GitHub: gh, Backend: msbprofile.Backend{Kind: msbprofile.Local}, Sandboxes: sandboxes,
			Out: con, Err: con, StateDir: state, LogDir: w.logs, Drain: drain, Cache: sc.cache,
		})
	}()

	fail := func(cause string, err error) {
		say("scenario", kv("scenario", sc.name, "failed", cause, "error", err))
		t.Errorf("%s: %v", sc.name, err)
	}
	returned, draining := false, false
	// until scans until ok, or the Pool returned, or limit passed.
	until := func(limit time.Duration, ok func() bool) bool {
		for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			w.scan()
			if r := w.ofJob(0); sc.drain && !draining && r != nil && !r.at["job-over"].IsZero() {
				draining = true
				say("drain", kv("scenario", sc.name, "t", time.Since(con.begin), "started_after_job_over_s", time.Since(r.at["job-over"])))
				close(drain)
			}
			if ok() {
				return true
			}
			select {
			case err := <-done:
				returned = true
				w.scan()
				if err != nil {
					fail("pool", fmt.Errorf("Run: %w", err))
				}
				return ok()
			default:
			}
		}
		return false
	}
	never := func() bool { return returned }
	until(sc.limit, func() bool { return w.allOver() || w.stuck() })
	switch {
	case w.allOver():
	case returned:
		fail("pool", errors.New("the Pool stopped before every job was over"))
	case w.stuck():
		fail("pool", errors.New("Runners keep failing before they start"))
	default:
		fail("timeout", fmt.Errorf("not every job was over after %s", sc.limit))
		kill()
	}
	if !draining {
		close(drain)
	}
	if !returned && !until(3*time.Minute, never) {
		fail("timeout", errors.New("the Pool did not stop 3 min after the Drain"))
		kill()
		until(2*time.Minute, never)
	}

	if t.Failed() {
		w.tails()
	}
	w.leftovers(sandboxes, id)
	out := make([]*runner, len(sc.jobs))
	for k := range sc.jobs {
		out[k] = w.ofJob(k)
	}
	w.report(out)
	if sc.drain {
		// Twice: the sweep of the Drain, then the Pool's normal deregistration.
		say("drain", kv("scenario", sc.name, "deletes_of_the_finishing_runner", w.deletes(0)))
	}
}

func (w *watch) report(jobs []*runner) {
	for k, r := range jobs {
		if r == nil {
			continue
		}
		lease := r.lease
		if lease == "" {
			lease = "no cache"
		}
		say("runner", kv("scenario", w.sc.name, "job", k+1, "slot", r.slot,
			// Start: directory made -> stand-in runner listening.
			"start_s", r.between("seen", "listening"), "copy_s", r.between("seen", "lease"), "create_s", r.between(either(r, "lease", "seen"), "started"),
			"docker_s", r.between("started", "docker"), "job_s", r.between("listening", "done"),
			// End: guest's cleanup, then copy-out, destroy and save.
			"guest_cleanup_s", r.between("done", "unmounted"), "end_s", r.between("done", "finished"),
			"stopped_processes", r.stopped, "replaced_without_result", r.replaced, "unmount", r.unmount, "copy", lease, "verdict", r.verdict))
		j := w.sc.jobs[k]
		if j.sees != "" {
			say("expect", kv("scenario", w.sc.name, "job", k+1, "sees", r.sees, "want", j.sees, "ok", r.sees == j.sees))
		}
		if j.stopped {
			say("expect", kv("scenario", w.sc.name, "job", k+1, "stopped_processes", r.stopped, "unmount", r.unmount, "want", "at least one stopped, disk unmounted",
				"ok", r.stopped > 0 && r.unmount == "disk unmounted"))
		}
		if j.verdict != "" {
			say("expect", kv("scenario", w.sc.name, "job", k+1, "verdict", r.verdict, "want", j.verdict, "ok", strings.Contains(r.verdict, j.verdict)))
		}
	}
}

// deletes is how often GitHub let go of job k's Runner.
func (w *watch) deletes(k int) int {
	w.gh.mu.Lock()
	defer w.gh.mu.Unlock()
	for id, n := range w.gh.byID {
		if n == k {
			return w.gh.deletes[id]
		}
	}
	return 0
}

func either(r *runner, a, b string) string {
	if r.at[a].IsZero() {
		return b
	}
	return a
}

func (w *watch) tails() {
	for _, r := range w.runners {
		for _, f := range []string{"host.log", "dockerd.log"} {
			b, err := os.ReadFile(filepath.Join(r.dir, f))
			if err != nil {
				continue
			}
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			lines = lines[max(0, len(lines)-25):]
			plain(r.name, "---- tail of "+f)
			for _, l := range lines {
				plain(r.name, strings.ToValidUTF8(l[:min(len(l), 400)], ""))
			}
		}
	}
}

// leftovers reports and removes sandboxes the Pool left behind.
func (w *watch) leftovers(sandboxes *microsandbox.Sandboxes, id identity.Pool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	page, err := sandboxes.List(ctx, microsandbox.WithListLabels(map[string]string{identity.LabelKey: id.ID}))
	if err != nil {
		say("scenario", kv("scenario", w.sc.name, "failed", "pool", "error", fmt.Errorf("list sandboxes: %w", err)))
		w.t.Errorf("list sandboxes: %v", err)
		return
	}
	say("scenario", kv("scenario", w.sc.name, "sandboxes_left", len(page.Sandboxes)))
	for _, s := range page.Sandboxes {
		if sb, err := sandboxes.Get(ctx, s.Name()); err == nil {
			sb.Destroy(ctx)
			sb.Close()
		}
	}
}

// ---- the questions ---------------------------------------------------------

func TestCacheProbe(t *testing.T) {
	base := os.Getenv("PROBE_DIR") // on the disk with more room
	if base == "" {
		base = t.TempDir()
	}
	dir := func(t *testing.T, name string) string {
		d := filepath.Join(base, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}

	env := os.Getenv
	pr := push()
	pr.Event, pr.Branch, pr.OnDefaultBranch = "pull_request", "feature", false

	// The reference for Runner start time, alone on the host.
	t.Run("nocache", func(t *testing.T) {
		play(t, scenario{name: "nocache", slots: 1, sizes: big, limit: 5 * time.Minute, jobs: []job{{args: "noop", gh: push()}}})
	})

	// Real actions and every package manager, twice, the second time on a newer
	// commit. Then a Gradle daemon that outlives its job, and the Runner after
	// it. Production's defaults; one Slot and nothing in parallel.
	t.Run("tools", func(t *testing.T) {
		play(t, scenario{name: "tools", slots: 1, sizes: big, limit: 22 * time.Minute,
			cache: &pool.CacheConfig{Dir: dir(t, "tools"), MinGrowth: 100 << 20},
			jobs: []job{
				{args: "tools 1 600 " + env("PROBE_SHA_1") + " " + env("PROBE_REF"), gh: push(), verdict: "saved v"},
				{args: "tools 2 360 " + env("PROBE_SHA_2") + " " + env("PROBE_REF"), gh: push()},
				{args: "gradle-daemon", gh: push(), verdict: "saved v", stopped: true},
				{args: "gradle-after", gh: push(), sees: "gradle-daemon=intact,"},
			}})
	})

	// actions/checkout with the whole history, then a pull request with the
	// default depth on top of it.
	t.Run("history", func(t *testing.T) {
		play(t, scenario{name: "history", slots: 1, sizes: small, limit: 5 * time.Minute,
			cache: &pool.CacheConfig{Dir: dir(t, "history")},
			jobs: []job{
				{args: "checkout 1 0 " + env("PROBE_SHA_1") + " " + env("PROBE_REF"), gh: push(), verdict: "saved v"},
				{args: "checkout 2 0 " + env("PROBE_SHA_2") + " " + env("PROBE_REF"), gh: push()},
				{args: "checkout 3 1 " + env("PROBE_PR_SHA") + " " + env("PROBE_PR_REF"), gh: pr, verdict: "not saved"},
			}})
	})

	// Who may write the cache, a root process that outlives its job, and a Drain
	// that starts while the cache is being cleaned up; the last Pool looks at
	// what that one saved.
	t.Run("rules", func(t *testing.T) {
		cache := &pool.CacheConfig{Dir: dir(t, "rules"), MinGrowth: 20 << 20}
		const base = "base=intact,"
		const root = "root-only-readable=true,"
		play(t, scenario{name: "rules", slots: 1, sizes: small, cache: cache, limit: 6 * time.Minute, jobs: []job{
			{args: "rules base base", gh: push(), sees: "nothing", verdict: "saved v"},
			{args: "rules pull_request pull_request", gh: pr, sees: base + root, verdict: "not saved: the event is not"},
			{args: "rules survivor survivor", gh: push(), sees: base + root, verdict: "saved v", stopped: true},
			{args: "rules after-survivor -", gh: push(), sees: base + "survivor=intact," + root, verdict: "not saved: grew less"},
		}})
		play(t, scenario{name: "drain", slots: 1, sizes: small, cache: cache, limit: 3 * time.Minute, drain: true, jobs: []job{
			{args: "rules drain drain", gh: push(), sees: base + "survivor=intact," + root, verdict: "saved v"},
		}})
		play(t, scenario{name: "after-drain", slots: 1, sizes: small, cache: cache, limit: 3 * time.Minute, jobs: []job{
			{args: "rules after-drain -", gh: push(), sees: base + "survivor=intact,drain=intact," + root},
		}})
	})
}

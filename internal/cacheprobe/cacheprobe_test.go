//go:build cacheprobe

// PROBE for #62, throwaway, never merge.
//
// Runs the real Pool with `up --cache` on real local microVMs, against the fake
// GitHub and a Runner image whose run.sh does real "jobs" (testdata/runner). It
// needs Linux, KVM and that image; .github/workflows/cache-probe.yml runs it:
//
//	PROBE_IMAGE_TAR=/tmp/probe.tar go test -tags cacheprobe -timeout 36m -v ./internal/cacheprobe/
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
//	links, apt, docker-build, owner, folder, missed, background, leftovers, rules, env
//	         findings of a job; see testdata/runner/job.sh
//	expect   what the prototype promises, and whether it held
package cacheprobe

import (
	"context"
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
)

// ---- output ----------------------------------------------------------------

// say prints one result line; rest is already formatted.
func say(question, rest string) {
	outMu.Lock()
	defer outMu.Unlock()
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
	fmt.Printf("  %s| %s\n", prefix, line)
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
	if err := setup(tar); err != nil {
		say("setup", kv("failed", "probe-broken", "error", err))
		return 1
	}
	return m.Run()
}

func setup(tar string) error {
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
	args func() string // what run.sh gets; called when the Runner registers
	gh   github.Job    // what GitHub says about it afterwards
	// Promises of the prototype; empty is not checked.
	sees    string // the markers the job finds
	verdict string // part of the Pool's save line
}

func do(format string, a ...any) func() string {
	return func() string { return fmt.Sprintf(format, a...) }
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
		c.Encoded = p.jobs[p.next].args()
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
				w.t.Errorf("%s: %s", q, rest)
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

// play runs sc's Pool until every job is over, drains it, and returns the
// Runner of each job (nil where there was none).
func play(t *testing.T, sc scenario) []*runner {
	lc, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		say("scenario", kv("scenario", sc.name, "failed", "pool", "error", err))
		t.Fatal(err)
	}
	sandboxes := lc.Sandboxes()
	id := identity.NewPool("cacheprobe", "github.com/o/"+sc.name, "probe")
	gh := &port{Fake: &githubtest.Fake{}, jobs: sc.jobs, byID: map[int64]int{}, byName: map[string]int{}, ids: map[string]int64{}}
	w := &watch{t: t, sc: sc, gh: gh, prefix: id.Prefix(), logs: filepath.Join(t.TempDir(), "logs")}
	con := &console{name: sc.name, begin: time.Now()}

	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	drain := make(chan struct{})
	done := make(chan error, 1)
	state := t.TempDir()
	go func() {
		done <- pool.Run(ctx, pool.Config{
			Slots: sc.slots, Label: "probe", Repo: "o/" + sc.name, Identity: id, Sizes: sc.sizes, Image: image,
			GitHub: gh, Backend: msbprofile.Backend{Kind: msbprofile.Local}, Sandboxes: sandboxes,
			Out: con, Err: con, StateDir: state, LogDir: w.logs, Drain: drain, Cache: sc.cache,
		})
	}()

	fail := func(cause string, err error) {
		say("scenario", kv("scenario", sc.name, "failed", cause, "error", err))
		t.Errorf("%s: %v", sc.name, err)
	}
	returned := false
	// until scans until ok, or the Pool returned, or limit passed.
	until := func(limit time.Duration, ok func() bool) bool {
		for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			w.scan()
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
	close(drain)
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
	return out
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
			"replaced_without_result", r.replaced, "unmount", r.unmount, "copy", lease, "verdict", r.verdict))
		j := w.sc.jobs[k]
		if j.sees != "" {
			say("expect", kv("scenario", w.sc.name, "job", k+1, "sees", r.sees, "want", j.sees, "ok", r.sees == j.sees))
		}
		if j.verdict != "" {
			say("expect", kv("scenario", w.sc.name, "job", k+1, "verdict", r.verdict, "want", j.verdict, "ok", strings.Contains(r.verdict, j.verdict)))
		}
	}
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

	// The reference for Runner start time, alone on the host.
	t.Run("nocache", func(t *testing.T) {
		play(t, scenario{name: "nocache", slots: 1, sizes: big, limit: 5 * time.Minute,
			jobs: []job{{args: do("noop"), gh: push()}, {args: do("noop"), gh: push()}}})
	})

	// Questions 1 to 4, 7 (real Gradle daemon) and 8, with production's default
	// least growth. One Slot and nothing in parallel: these are the measurements.
	t.Run("tools", func(t *testing.T) {
		play(t, scenario{name: "tools", slots: 1, sizes: big, limit: 22 * time.Minute,
			cache: &pool.CacheConfig{Dir: dir(t, "tools"), MinGrowth: 100 << 20},
			jobs: []job{
				{args: do("tools 1 600"), gh: push(), verdict: "saved v"},
				{args: do("tools 2 360"), gh: push()},
				{args: do("gradle-daemon"), gh: push()},
			}})
	})

	// Question 5, 7 (a root process that outlives the job), then 6 on the cache
	// that is left: a new Pool on the same directory.
	t.Run("rules-and-slots", func(t *testing.T) {
		cache := &pool.CacheConfig{Dir: dir(t, "rules"), MinGrowth: 20 << 20}
		t.Run("rules", func(t *testing.T) {
			pr, bad := push(), push()
			pr.Event, pr.Branch, pr.OnDefaultBranch = "pull_request", "feature", false
			bad.Conclusion = "failure"
			const base = "base=base,root-only-readable=true,"
			play(t, scenario{name: "rules", slots: 1, sizes: small, cache: cache, limit: 6 * time.Minute, jobs: []job{
				{args: do("rules base base"), gh: push(), sees: "nothing", verdict: "saved v"},
				{args: do("rules pull_request pr"), gh: pr, sees: base, verdict: "not saved: the event is not"},
				{args: do("rules failed_job failed"), gh: bad, sees: base, verdict: "not saved: the job did not succeed"},
				{args: do("rules survivor -"), gh: push(), sees: base, verdict: "not saved: disk was not unmounted cleanly"},
				{args: do("rules last -"), gh: push(), sees: base, verdict: "not saved: grew less"},
			}})
		})
		t.Run("slots", func(t *testing.T) {
			// Round 1: both jobs end at the same second. Round 2: the second job
			// still runs when the first one's copy is saved.
			same := sync.OnceValue(func() int64 { return time.Now().Add(20 * time.Second).Unix() })
			until := func(name string, end func() int64) func() string {
				return func() string { return fmt.Sprintf("rules %s %s %d", name, name, end()) }
			}
			in := func(d time.Duration) func() int64 { return func() int64 { return time.Now().Add(d).Unix() } }
			rs := play(t, scenario{name: "slots", slots: 2, sizes: small, cache: cache, limit: 6 * time.Minute, jobs: []job{
				{args: until("slot-a", same), gh: push()},
				{args: until("slot-b", same), gh: push()},
				{args: until("slot-c", in(3*time.Second)), gh: push()},
				{args: until("slot-d", in(35*time.Second)), gh: push()},
			}})
			for round := range 2 {
				saved, changed, other := 0, 0, 0
				for _, r := range rs[2*round : 2*round+2] {
					switch {
					case r != nil && strings.HasPrefix(r.verdict, "saved v"):
						saved++
					case r != nil && strings.Contains(r.verdict, "changed since this Runner started"):
						changed++
					default:
						other++
					}
				}
				say("expect", kv("scenario", "slots", "round", round+1, "saved", saved, "changed_since_start", changed, "other", other,
					"ok", saved == 1 && changed == 1))
			}
		})
	})
}

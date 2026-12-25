//go:build snapshotprobe

// PROBE for #62, throwaway, never merge.
//
// Measures whether msb disk snapshots can warm-start Runners. It needs Linux,
// KVM and the base Runner image; .github/workflows/snapshot-probe.yml runs it:
//
//	PROBE_IMAGE_TAR=/tmp/base.tar go test -tags snapshotprobe -timeout 48m -v ./internal/snapshotprobe/
//
// Results are lines "PROBE <question> <key>=<value> ...". An answer the probe
// could not get is "failed=<cause>", so a limit of msb is not confused with a
// broken probe:
//
//	msb-error     the SDK returned an error: the text says what msb refused
//	guest-exit    msb ran the command, the command failed
//	timeout       no result in time: msb, the network or the probe's own limit
//	probe-broken  anything else: the probe itself is wrong
//
// failed= lines also turn the test red. A bad but valid answer (such as
// enforced=false) is an observation and does not.
package snapshotprobe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

const (
	// A localhost/ tag keeps msb from ever looking up registry credentials.
	image = "localhost/gh-runners-msb-probe:ci"
	// opLimit bounds one msb operation (create, save, restore, compact, ...).
	opLimit = 8 * time.Minute
	// lowDiskMiB stops the growth loop before the host's disk fills up.
	lowDiskMiB = 4096

	growthCycles = 12
	dockerImage  = "node:22-alpine"
	repoURL      = "https://github.com/arteven/gh-runners-msb"
)

var (
	home    string // MSB_HOME
	local   *microsandbox.LocalContext
	prelude string // internal/guest/prelude.sh, production's Docker start-up
	summary *os.File
	// ephemeral is how source Runners are made. It is true, as in production,
	// unless capture finds that msb refuses to snapshot an ephemeral sandbox:
	// then the other questions are still answered with non-ephemeral sources.
	ephemeral = true
	names     int
)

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
			fmt.Fprint(f, "## Snapshot probe\n\n| Question | Result |\n|---|---|\n")
		}
	}
	if err := setup(tar); err != nil {
		probe("setup", "failed", cause(err), "error", err)
		return 1
	}
	return m.Run()
}

func setup(tar string) error {
	if f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0); err != nil {
		return fmt.Errorf("KVM is not usable: %w", err)
	} else {
		f.Close()
	}
	b, err := os.ReadFile("../guest/prelude.sh")
	if err != nil {
		return err
	}
	prelude = string(b)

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
	if home = os.Getenv("MSB_HOME"); home == "" {
		u, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(u, ".microsandbox")
	}

	_, took, err := wait(opLimit, func() (microsandbox.ResolvedRuntime, error) {
		return microsandbox.EnsureRuntime(context.Background(), microsandbox.RuntimeConfig{}, microsandbox.InstallOptions{})
	}, nil)
	if err != nil {
		return fmt.Errorf("EnsureRuntime: %w", err)
	}
	_, load, err := wait(opLimit, func() (struct{}, error) {
		_, err := microsandbox.Image.Load(context.Background(), tar, image)
		return struct{}{}, err
	}, nil)
	if err != nil {
		return fmt.Errorf("Image.Load: %w", err)
	}
	if local, err = microsandbox.NewLocalContext(microsandbox.LocalOptions{}); err != nil {
		return fmt.Errorf("NewLocalContext: %w", &msbError{err})
	}
	version, _ := microsandbox.RuntimeVersion()
	probe("setup", "msb", version, "install_s", took, "image_load_s", load, "msb_home", home,
		"home_mib", diskMiB(home), "free_mib", freeMiB())
	return nil
}

func TestSnapshotProbe(t *testing.T) {
	df()
	var base *microsandbox.Checkpoint
	t.Run("capture", func(st *testing.T) { base = capture(st, t) })
	if base == nil {
		probe("capture", "warning", "no usable base snapshot: policy, resources and timing from a snapshot are skipped; the subtests below make their own")
	} else {
		t.Run("policy", func(t *testing.T) { policy(t, base) })
		t.Run("resources", func(t *testing.T) { resources(t, base) })
		t.Run("maxduration", func(t *testing.T) { maxDuration(t, base) })
	}
	t.Run("timing", func(t *testing.T) { timing(t, base) })
	t.Run("job-dockerd-stopped", func(t *testing.T) { job(t, "stopped") })
	t.Run("job-dockerd-running", func(t *testing.T) { job(t, "running") })
	df()
	t.Run("growth", growth)
	df()
}

// ---- 1. can a running ephemeral Runner be saved? ---------------------------

// capture also makes the small snapshot most other questions start from; owner
// is the test that outlives them.
func capture(t, owner *testing.T) *microsandbox.Checkpoint {
	const read = `cat probe-marker; sudo cat /var/lib/docker/probe-marker`
	for _, eph := range []bool{true, false} {
		ephemeral = eph
		b, err := create(t, "probe-base")
		if err != nil {
			failed(t, "capture", "create", err)
			return nil
		}
		// No sync on purpose: msb says it flushes the guest itself.
		if _, err := b.sh(time.Minute, `echo before > probe-marker; echo before | sudo tee /var/lib/docker/probe-marker`); err != nil {
			failed(t, "capture", "write marker", err)
			return nil
		}
		cp, took, err := save(owner, b)
		if err != nil {
			failed(t, "capture", fmt.Sprintf("save running sandbox, ephemeral=%v", eph), err)
			b.destroy()
			continue
		}
		after, err := b.sh(time.Minute, `echo after > probe-marker; `+read)
		if err != nil {
			failed(t, "capture", "source still works after the save", err)
		}
		probe("capture", "ephemeral", eph, "running", true, "saved", true, "save_s", took, "source_after_save", after)
		if p, err := cp.Path(); err == nil {
			listTree(p)
		}
		if _, err := b.destroy(); err != nil {
			failed(t, "capture", "destroy source", err)
		}
		_, gerr := get(local, b.name)
		probe("capture", "source_gone", microsandbox.IsKind(gerr, microsandbox.ErrSandboxNotFound))

		// Look the snapshot up again the way a new Pool process would.
		again, err := reopen(cp)
		if err != nil {
			failed(t, "capture", "find the snapshot from a fresh context", err)
			again = cp
		}
		r, err := restore(t, again, production("probe-base"))
		if err != nil {
			failed(t, "capture", "restore with production settings", err)
			// Tells a refused setting from a snapshot that cannot be restored.
			if r, err = restore(t, again, microsandbox.RestoreConfig{}); err != nil {
				failed(t, "capture", "restore with no settings", err)
				return cp
			}
		}
		got, err := r.sh(time.Minute, read)
		if err != nil {
			failed(t, "capture", "read marker after restore", err)
			return cp
		}
		probe("capture", "restored_after_source_destroyed", true, "restore_s", r.ready,
			"markers", got, "point_in_time", got == "before\nbefore")
		return cp
	}
	return nil
}

func reopen(cp *microsandbox.Checkpoint) (*microsandbox.Checkpoint, error) {
	if cp.Group() == nil {
		return nil, errors.New("checkpoint has no group name")
	}
	again, _, err := wait(time.Minute, func() (*microsandbox.Checkpoint, error) {
		fresh, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
		if err != nil {
			return nil, err
		}
		g, err := fresh.Snapshots().Get(context.Background(), *cp.Group())
		if err != nil {
			return nil, err
		}
		return g.Head(context.Background())
	}, nil)
	if err == nil && again == nil {
		err = errors.New("snapshot group has no head")
	}
	return again, err
}

// ---- 3. network policy -----------------------------------------------------

func policy(t *testing.T, cp *microsandbox.Checkpoint) {
	// A listener on the host's own LAN address is a second forbidden target,
	// known to be alive even where the metadata address does not answer.
	lan := "http://127.0.0.1:9/"
	if c, err := net.Dial("udp", "1.1.1.1:53"); err != nil { // sends nothing
		failed(t, "policy", "find the host's address", err)
	} else {
		ip := c.LocalAddr().(*net.UDPAddr).IP
		c.Close()
		l, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
		if err != nil {
			failed(t, "policy", "listen on the host's address", err)
		} else {
			defer l.Close()
			go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "probe") }))
			lan = "http://" + l.Addr().String() + "/"
		}
	}
	targets := []string{"github=https://api.github.com/", "metadata=http://169.254.169.254/", "hostlan=" + lan}

	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}} // no proxy
	kv := []any{"from", "host"}
	var silent []string
	for _, target := range targets {
		name, url, _ := strings.Cut(target, "=")
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Metadata", "true")
		res, err := client.Do(req)
		if err != nil {
			kv = append(kv, name, "unreachable: "+err.Error())
			silent = append(silent, name)
			continue
		}
		res.Body.Close() // the metadata body names the subscription; never print it
		kv = append(kv, name, res.StatusCode)
	}
	probe("policy", kv...)
	for _, name := range silent {
		probe("policy", "warning", name+" does not answer on the host, so the guest results for it prove nothing")
	}

	check := func(from string, b *box, err error) {
		if err != nil {
			failed(t, "policy", from, err)
			return
		}
		// <http status>/<curl exit code>; exit 0 means something answered.
		out, err := b.sh(2*time.Minute, `for t in "$@"; do rc=0
			code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 -H 'Metadata: true' "${t#*=}" 2>/dev/null) || rc=$?
			echo "${t%%=*} $code/$rc"
		done`, targets...)
		if err != nil {
			failed(t, "policy", from, err)
			return
		}
		got := map[string]bool{}
		kv := []any{"from", from}
		for line := range strings.Lines(out) {
			name, v, _ := strings.Cut(strings.TrimSpace(line), " ")
			got[name] = strings.HasSuffix(v, "/0")
			kv = append(kv, name, v)
		}
		probe("policy", append(kv, "enforced", got["github"] && !got["metadata"] && !got["hostlan"])...)
	}
	b, err := create(t, "probe-policy")
	check("created-from-image", b, err)
	b, err = restore(t, cp, production("probe-policy"))
	check("restored-with-policy", b, err)
	b, err = restore(t, cp, microsandbox.RestoreConfig{})
	check("restored-without-policy", b, err)
}

// ---- 4. size, label, lookup, destroy, max duration --------------------------

func resources(t *testing.T, cp *microsandbox.Checkpoint) {
	const label = "probe-restored"
	describe := func(from string, b *box) {
		out, err := b.sh(time.Minute, `echo "$(nproc) $(( $(sed -n 's/^MemTotal: *\([0-9]*\) kB$/\1/p' /proc/meminfo) / 1024 ))"`)
		if err != nil {
			failed(t, "resources", from+": nproc and MemTotal", err)
		}
		cpus, mem, _ := strings.Cut(out, " ")
		kv := []any{"from", from, "nproc", cpus, "memtotal_mib", mem}
		cfg, err := b.Config(context.Background())
		if err != nil {
			failed(t, "resources", from+": Config", &msbError{err})
		} else {
			lifecycle, _ := json.Marshal(cfg.Spec.Lifecycle)
			labels, _ := json.Marshal(cfg.Spec.Labels)
			kv = append(kv, "config_memory_mib", cfg.Spec.Resources.MemoryMiB, "labels", string(labels), "lifecycle", string(lifecycle))
			if c := cfg.Spec.Resources.CPUs; c != nil {
				kv = append(kv, "config_cpus", *c)
			}
		}
		owns, _ := b.OwnsLifecycle()
		probe("resources", append(kv, "attached", owns)...)
	}
	if b, err := create(t, "probe-image"); err != nil {
		failed(t, "resources", "create from image", err)
	} else {
		describe("created-from-image", b)
		b.destroy()
	}
	if b, err := restore(t, cp, microsandbox.RestoreConfig{}); err != nil {
		failed(t, "resources", "restore with no settings", err)
	} else {
		describe("restored-without-settings", b)
		b.destroy()
	}

	before := diskMiB(home)
	b, err := restore(t, cp, production(label))
	if err != nil {
		failed(t, "resources", "restore with production settings", err)
		return
	}
	describe("restored-with-settings", b)

	fresh, err := microsandbox.NewLocalContext(microsandbox.LocalOptions{})
	if err != nil {
		failed(t, "resources", "fresh context", &msbError{err})
		return
	}
	for _, c := range []struct {
		name string
		ctx  *microsandbox.LocalContext
	}{{"same", local}, {"fresh", fresh}} {
		page, _, err := wait(time.Minute, func() (*microsandbox.SandboxPage, error) {
			return c.ctx.Sandboxes().List(context.Background(), microsandbox.WithListLabels(map[string]string{identity.LabelKey: label}))
		}, nil)
		if err != nil {
			failed(t, "resources", "list by label, "+c.name+" context", err)
			continue
		}
		found := false
		for _, s := range page.Sandboxes {
			found = found || s.Name() == b.name
		}
		probe("resources", "context", c.name, "listed_by_label", found, "listed", len(page.Sandboxes))
	}
	again, err := get(fresh, b.name)
	if err != nil {
		failed(t, "resources", "Get from a fresh context", err)
		return
	}
	defer again.Close()
	viaFresh := &box{Sandbox: again, name: b.name}
	out, err := viaFresh.sh(time.Minute, "id -un")
	if err != nil {
		failed(t, "resources", "exec through a fresh context", err)
	}
	took, err := viaFresh.destroy()
	if err != nil {
		failed(t, "resources", "destroy from a fresh context", err)
		return
	}
	_, gerr := get(local, b.name)
	_, serr := os.Stat(filepath.Join(home, "sandboxes", b.name))
	probe("resources", "fresh_get", true, "fresh_exec_user", out, "destroy_s", took,
		"record_gone", microsandbox.IsKind(gerr, microsandbox.ErrSandboxNotFound),
		"directory_gone", errors.Is(serr, fs.ErrNotExist), "processes_left", processes(b.name),
		"home_mib_before", before, "home_mib_after", diskMiB(home))
}

func maxDuration(t *testing.T, cp *microsandbox.Checkpoint) {
	const limit = 20 * time.Second
	cfg := production("probe-maxduration")
	cfg.MaxDuration = new(limit)
	b, err := restore(t, cp, cfg)
	if err != nil {
		failed(t, "maxduration", "restore", err)
		return
	}
	start := time.Now()
	for time.Since(start) < 2*time.Minute {
		s, err := get(local, b.name)
		if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
			probe("maxduration", "limit_s", limit, "ended_after_s", time.Since(start), "left_behind", false)
			return
		}
		if err != nil {
			failed(t, "maxduration", "Get", err)
			return
		}
		status, err := s.Status(context.Background())
		s.Close()
		if err != nil {
			failed(t, "maxduration", "Status", &msbError{err})
			return
		}
		if status != microsandbox.SandboxStatusRunning && status != microsandbox.SandboxStatusDraining {
			_, derr := b.destroy()
			probe("maxduration", "limit_s", limit, "ended_after_s", time.Since(start), "left_behind", true, "status", status, "destroy_ok", derr == nil)
			return
		}
		time.Sleep(time.Second)
	}
	probe("maxduration", "limit_s", limit, "ended", false, "waited_s", time.Since(start))
}

// ---- 5. times ----------------------------------------------------------------

// timing repeats the cold and the warm start. The save time and the start of a
// Runner with real content are in the job lines.
func timing(t *testing.T, cp *microsandbox.Checkpoint) {
	run := func(from string, i int, b *box, err error) {
		if err != nil {
			failed(t, "timing", from, err)
			return
		}
		docker, err := b.startDocker()
		if err != nil {
			failed(t, "timing", from+": docker", err)
		}
		destroy, _ := b.destroy()
		probe("timing", "from", from, "run", i, "start_s", b.ready, "first_exec_done_s", b.firstExec,
			"docker_start_s", docker, "total_s", b.firstExec+docker, "destroy_s", destroy)
	}
	for i := 1; i <= 3; i++ {
		b, err := create(t, "probe-timing")
		run("image", i, b, err)
		if cp != nil {
			b, err = restore(t, cp, production("probe-timing"))
			run("snapshot", i, b, err)
		}
	}
}

// ---- 2 and 7. what survives, and what a second job downloads -----------------

const jobEnv = `export PATH=/home/runner/_work/_tool/node/bin:$PATH CI=true
app=/home/runner/_work/app/app full=/home/runner/_work/full npmsrc=/home/runner/_work/_probe
`

// phases are one job. Each is measured by itself, and one failing does not stop
// the next. The git ones do what actions/checkout does on a new and on a used
// workspace, so the second run deletes node_modules just as it would for real.
var phases = []struct {
	name, script string
	setup        bool // first run only, and not part of the totals
}{
	// Kept where actions/setup-node keeps it; a second job finds it there.
	{name: "node", script: `dir=/home/runner/_work/_tool/node; [ ! -x $dir/bin/node ] || exit 0
mkdir -p $dir; cd /tmp; url=https://nodejs.org/dist/latest-v22.x
curl -fsSL $url/SHASUMS256.txt -o node.sums
f=$(grep -o 'node-v[0-9.]*-linux-x64\.tar\.gz' node.sums)
curl -fsSL "$url/$f" -o "$f"
grep " $f\$" node.sums | sha256sum -c -
tar -xzf "$f" -C $dir --strip-components=1; rm "$f"`},
	// Its own cache, so that it does not fill the one npm ci is measured with.
	{name: "npm-lock", setup: true, script: `mkdir -p $npmsrc; cd $npmsrc
echo '{"name":"probe","version":"1.0.0","private":true,"dependencies":{"typescript":"^5","eslint":"^9","express":"^4","lodash":"^4"}}' > package.json
npm install --package-lock-only --ignore-scripts --no-audit --no-fund --cache /tmp/npm-lock-cache
rm -rf /tmp/npm-lock-cache`},
	{name: "git-depth1", script: `if [ -d $app/.git ]; then cd $app; ls -d npm-probe/node_modules || true; git clean -ffdx; git reset --hard HEAD
else git init $app; cd $app; git remote add origin ` + repoURL + `; fi
git -c protocol.version=2 fetch --no-tags --prune --no-recurse-submodules --depth=1 origin +refs/heads/master:refs/remotes/origin/master
git checkout --force -B master refs/remotes/origin/master`},
	{name: "git-full", script: `if [ -d $full/.git ]; then cd $full; git clean -ffdx; git reset --hard HEAD; git fetch --prune origin
git checkout --force -B master refs/remotes/origin/master
else git clone ` + repoURL + ` $full; fi`},
	{name: "npm-ci", script: `mkdir -p $app/npm-probe; cd $app/npm-probe; cp $npmsrc/package.json $npmsrc/package-lock.json .
npm ci`},
	{name: "docker-pull", script: `docker pull ` + dockerImage},
}

func runJob(t *testing.T, variant string, b *box, run int) {
	var rx, ms int64
	ok := true
	for _, p := range phases {
		if p.setup && run > 1 {
			continue
		}
		bytes, millis, err := b.phase(p.script)
		if err != nil {
			failed(t, "net", fmt.Sprintf("dockerd-%s run %d %s", variant, run, p.name), err)
			ok = false
			continue
		}
		if !p.setup {
			rx, ms = rx+bytes, ms+millis
		}
		probe("net", "dockerd", variant, "run", run, "phase", p.name, "rx_bytes", bytes, "rx_mib", mib(bytes), "s", time.Duration(millis)*time.Millisecond)
	}
	probe("net", "dockerd", variant, "run", run, "phase", "total", "rx_bytes", rx, "rx_mib", mib(rx), "s", time.Duration(ms)*time.Millisecond, "complete", ok)
}

const (
	images = `docker images --no-trunc --format '{{.Repository}}:{{.Tag}} {{.ID}}' | sort`
	// The totals of everything a job left in the cache and the workspace.
	manifestSum = `echo "$(find .npm _work | wc -l) entries $(sha256sum < probe.manifest)"`
)

func job(t *testing.T, variant string) {
	b, err := create(t, "probe-job")
	if err != nil {
		failed(t, "job", "create source", err)
		return
	}
	docker, err := b.startDocker()
	if err != nil {
		failed(t, "docker", "start in the source", err)
	}
	probe("job", "dockerd", variant, "start", "image", "start_s", b.ready, "first_exec_done_s", b.firstExec, "docker_start_s", docker)
	runJob(t, variant, b, 1)

	imagesBefore, err := b.sh(time.Minute, images)
	if err != nil {
		failed(t, "docker", "list images before the save", err)
	}
	sumBefore, err := b.sh(5*time.Minute, `mkdir -p .npm _work
		find .npm _work -type f -print0 | sort -z | xargs -0 sha256sum > probe.manifest; `+manifestSum)
	if err != nil {
		failed(t, "files", "checksum before the save", err)
	}
	if variant == "stopped" {
		if err := b.stopDocker(); err != nil {
			failed(t, "docker", "stop before the save", err)
		}
	}
	cp, saved, err := save(t, b)
	if err != nil {
		failed(t, "job", "save", err)
		return
	}
	snapMiB := int64(-1)
	if p, err := cp.Path(); err == nil {
		snapMiB = diskMiB(p)
	}
	if _, err := b.destroy(); err != nil {
		failed(t, "job", "destroy source", err)
	}

	r, err := restore(t, cp, production("probe-job"))
	if err != nil {
		failed(t, "job", "restore", err)
		return
	}
	// Files first: dockerd and job 2 change the disk.
	if sumAfter, err := r.sh(5*time.Minute, manifestSum); err != nil {
		failed(t, "files", "after restore", err)
	} else {
		bad, err := r.sh(5*time.Minute, `sha256sum -c --quiet probe.manifest 2>&1 | tail -n 20`)
		probe("files", "dockerd", variant, "before", sumBefore, "after", sumAfter, "intact", err == nil && sumBefore == sumAfter, "mismatches", bad)
	}
	if out, err := r.sh(2*time.Minute, `git -C _work/app/app fsck; git -C _work/app/app status --porcelain -uno; ls _work/app/app/npm-probe/node_modules | wc -l`); err != nil {
		failed(t, "files", "git checkout after restore", err)
	} else {
		probe("files", "dockerd", variant, "git_fsck", "ok", "node_modules_and_git_status", out)
	}

	stale, _ := r.sh(time.Minute, `sudo find /var/run/ -name '*.pid' -o -name 'docker*.sock' | sort | xargs`)
	docker, err = r.startDocker()
	if err != nil {
		failed(t, "docker", "start after restore, dockerd "+variant+" at the save", err)
		// Leftovers of the old daemon are the likely cause; does removing them help?
		r.stopDocker()
		r.sh(time.Minute, `sudo rm -rf /var/run/docker.pid /var/run/docker.sock /var/run/docker`)
		if docker, err = r.startDocker(); err != nil {
			failed(t, "docker", "start after restore and removal of stale /var/run files", err)
		} else {
			probe("docker", "dockerd", variant, "started_after_removing_stale_files", true)
		}
	}
	probe("job", "dockerd", variant, "start", "snapshot", "save_s", saved, "snapshot_mib", snapMiB,
		"start_s", r.ready, "first_exec_done_s", r.firstExec, "docker_start_s", docker, "stale_run_files", stale)
	if err == nil {
		imagesAfter, ierr := r.sh(time.Minute, images)
		if ierr != nil {
			failed(t, "docker", "list images after restore", ierr)
		}
		out, rerr := r.sh(2*time.Minute, `docker run --rm --pull=never `+dockerImage+` node -v`)
		if rerr != nil {
			failed(t, "docker", "run an image without pulling", rerr)
		}
		problems, _ := r.sh(time.Minute, `grep -ciE 'level=error|corrupt' /tmp/dockerd.log || true`)
		probe("docker", "dockerd", variant, "started", true, "images", imagesAfter, "images_kept", imagesAfter == imagesBefore && imagesAfter != "",
			"ran_without_pull", rerr == nil, "container_output", out, "error_lines_in_log", problems)
		if problems != "0" {
			fmt.Println(r.dockerLog())
		}
	}
	runJob(t, variant, r, 2)
}

// ---- 6. growth ---------------------------------------------------------------

func growth(t *testing.T) {
	for i, compact := range []bool{false, true} {
		// The first mode may use half of what is left, so both get their turn.
		until := testDeadline(t).Add(-4 * time.Minute)
		if i == 0 {
			until = time.Now().Add(time.Until(until) / 2)
		}
		name := map[bool]string{false: "plain", true: "compact"}[compact]
		pruneBroke := false
		t.Run(name, func(t *testing.T) { pruneBroke = !chain(t, name, compact, true, until) })
		if pruneBroke {
			name += "-keep-parents"
			t.Run(name, func(t *testing.T) { chain(t, name, compact, false, until) })
		}
	}
}

// rootMiB is how much of the 100 MiB written in a cycle goes to the root disk;
// the rest goes to /var/lib/docker.
var rootMiB = []int{50, 80, 20, 100, 0, 60, 40, 90, 10, 50, 30, 70, 50}

const (
	// $1 is the cycle, $2 and $3 the MiB for each disk. What was written three
	// cycles ago is deleted, so about 300 MiB stay in use and the rest of the
	// growth is space the format did not reuse.
	chainWrite = `mkdir -p /home/runner/chain /var/lib/docker/probe
head -c "$2M" /dev/urandom > "/home/runner/chain/$1"
head -c "$3M" /dev/urandom > "/var/lib/docker/probe/$1"
rm -f "/home/runner/chain/$(($1-3))" "/var/lib/docker/probe/$(($1-3))"
sha256sum /home/runner/chain/* /var/lib/docker/probe/* > /home/runner/chain.sums
sha256sum < /home/runner/chain.sums`
	chainVerify = `sha256sum -c --quiet /home/runner/chain.sums >&2; sha256sum < /home/runner/chain.sums`
	chainUsed   = `df -m --output=used / /var/lib/docker | tail -n 2 | xargs`
)

// chain saves and restores in a row. It returns false when a restore failed
// after its parent snapshot was removed, that is when removal may be the cause.
func chain(t *testing.T, mode string, compact, prune bool, until time.Time) bool {
	base := diskMiB(home)
	probe("growth", "mode", mode, "start_home_mib", base, "free_mib", freeMiB(), "budget_s", time.Until(until))
	var (
		cp   *microsandbox.Checkpoint
		sum  string
		done int
	)
	next := func(cycle int) (*box, bool) {
		if cp == nil {
			b, err := create(t, "probe-growth")
			if err != nil {
				failed(t, "growth", mode+": create", err)
			}
			return b, err == nil
		}
		b, err := restore(t, cp, production("probe-growth"))
		if err != nil {
			failed(t, "growth", fmt.Sprintf("%s: restore in cycle %d", mode, cycle), err)
			return nil, false
		}
		got, err := b.root(5*time.Minute, chainVerify)
		if err != nil || got != sum {
			failed(t, "growth", fmt.Sprintf("%s: checksums in cycle %d (got %q, want %q)", mode, cycle, got, sum), err)
			b.destroy()
			return nil, false
		}
		return b, true
	}
	for cycle := 0; cycle <= growthCycles; cycle++ {
		if free := freeMiB(); free < lowDiskMiB {
			probe("growth", "mode", mode, "stopped_at_cycle", cycle, "reason", "low-disk", "free_mib", free)
			break
		}
		if time.Now().After(until) {
			probe("growth", "mode", mode, "stopped_at_cycle", cycle, "reason", "time-budget")
			break
		}
		b, ok := next(cycle)
		if !ok {
			return cycle < 2 || !prune
		}
		root := rootMiB[cycle]
		var err error
		if sum, err = b.root(5*time.Minute, chainWrite, strconv.Itoa(cycle), strconv.Itoa(root), strconv.Itoa(100-root)); err != nil {
			failed(t, "growth", fmt.Sprintf("%s: write in cycle %d", mode, cycle), err)
			return true
		}
		used, _ := b.root(time.Minute, chainUsed)
		kv := []any{"mode", mode, "cycle", cycle, "start_s", b.ready, "first_exec_done_s", b.firstExec, "wrote_root_mib", root, "wrote_docker_mib", 100 - root, "guest_used_root_docker_mib", used}

		// The dry run is the way to count layers; it changes nothing.
		if plan, _, err := b.compact(true); err != nil {
			failed(t, "growth", fmt.Sprintf("%s: count layers in cycle %d", mode, cycle), err)
		} else {
			kv = append(kv, "layers", layers(plan, false))
		}
		if compact {
			if res, took, err := b.compact(false); err != nil {
				failed(t, "growth", fmt.Sprintf("%s: compact in cycle %d", mode, cycle), err)
			} else {
				kv = append(kv, "compact_s", took, "compact_pause_s", time.Duration(res.PauseUs)*time.Microsecond,
					"compacted_layers", layers(res, true), "compact_wrote_mib", mib(int64(res.MaterializedBytes)))
			}
		}
		parent := cp
		saved, took, err := save(t, b)
		if err != nil {
			failed(t, "growth", fmt.Sprintf("%s: save in cycle %d", mode, cycle), err)
			return true
		}
		cp, done = saved, cycle
		kv = append(kv, "save_s", took)
		if _, err := b.destroy(); err != nil {
			failed(t, "growth", fmt.Sprintf("%s: destroy in cycle %d", mode, cycle), err)
		}
		if p, err := cp.Path(); err == nil {
			kv = append(kv, "snapshot_mib", diskMiB(p))
		}
		kv = append(kv, "home_mib", diskMiB(home))
		if prune && parent != nil {
			how := removeParent(t, mode, cycle, parent)
			kv = append(kv, "parent_removed", how, "home_mib_after_removal", diskMiB(home))
		}
		probe("growth", append(kv, "free_mib", freeMiB())...)
	}
	if cp == nil {
		return true
	}
	if b, ok := next(done + 1); !ok {
		return done < 1 || !prune
	} else {
		b.destroy()
	}
	probe("growth", "mode", mode, "newest_restores_with_intact_checksums", true, "after_cycles", done, "parents_removed", prune)
	if p, err := cp.Path(); err == nil {
		listTree(p)
	}
	return true
}

// removeParent tries without and then with force, and says which one worked.
func removeParent(t *testing.T, mode string, cycle int, cp *microsandbox.Checkpoint) string {
	remove := func(force bool) error {
		_, _, err := wait(opLimit, func() (*microsandbox.CheckpointRemoveResult, error) {
			return cp.Remove(context.Background(), microsandbox.CheckpointRemoveOptions{Force: force})
		}, nil)
		return err
	}
	err := remove(false)
	if err == nil {
		return "plain"
	}
	if cycle == 1 { // it is the same refusal every time
		probe("growth", "mode", mode, "plain_removal_refused", err)
	}
	if err := remove(true); err != nil {
		failed(t, "growth", fmt.Sprintf("%s: forced removal of the parent in cycle %d", mode, cycle), err)
		return "no"
	}
	return "forced"
}

func (b *box) compact(dryRun bool) (*microsandbox.DiskCompactionResult, time.Duration, error) {
	return wait(opLimit, func() (*microsandbox.DiskCompactionResult, error) {
		return b.Compact(context.Background(), microsandbox.DiskCompactionOptions{DryRun: dryRun})
	}, nil)
}

func layers(r *microsandbox.DiskCompactionResult, output bool) string {
	var s []string
	for _, d := range r.Disks {
		n := fmt.Sprintf("%s:%d", d.GuestPath, d.InputLayers)
		if output {
			n += fmt.Sprintf(">%d", d.OutputLayers)
		}
		s = append(s, n)
	}
	return strings.Join(s, ",")
}

// ---- sandboxes and snapshots --------------------------------------------------

// box is a running sandbox. ready is how long the create or restore call took,
// firstExec how long until the first command had also succeeded.
type box struct {
	*microsandbox.Sandbox
	name             string
	ready, firstExec time.Duration
}

func newName(kind string) string {
	names++
	return fmt.Sprintf("probe-%d-%s-%d", os.Getpid(), kind, names)
}

// create makes a source Runner exactly as the Pool does.
func create(t *testing.T, label string) (*box, error) {
	s := spec.Local(spec.Defaults, image, label)
	s.Ephemeral = ephemeral
	return start(t, "source", func(name string) (*microsandbox.Sandbox, error) {
		// Never cancel a create: superradcompany/microsandbox#1687.
		return local.Sandboxes().Create(context.Background(), name, s.Options()...)
	})
}

func restore(t *testing.T, cp *microsandbox.Checkpoint, cfg microsandbox.RestoreConfig) (*box, error) {
	return start(t, "restored", func(name string) (*microsandbox.Sandbox, error) {
		// Not cancelled either: a restore is a create.
		return cp.SpawnSandbox(context.Background(), name, microsandbox.WithRestoreConfig(cfg))
	})
}

func start(t *testing.T, kind string, f func(name string) (*microsandbox.Sandbox, error)) (*box, error) {
	name := newName(kind)
	t.Cleanup(func() { cleanupSandbox(name) })
	begin := time.Now()
	sb, took, err := wait(opLimit, func() (*microsandbox.Sandbox, error) { return f(name) },
		func(late *microsandbox.Sandbox) { late.Destroy(context.Background(), microsandbox.WithDestroyForce()) })
	if err != nil {
		return nil, err
	}
	b := &box{Sandbox: sb, name: name, ready: took}
	if _, err := b.sh(2*time.Minute, "true"); err != nil {
		b.destroy()
		return nil, fmt.Errorf("first exec: %w", err)
	}
	b.firstExec = time.Since(begin)
	return b, nil
}

// production is what a restore needs to match a Runner made by the Pool.
func production(label string) microsandbox.RestoreConfig {
	var c microsandbox.SandboxConfig
	for _, o := range spec.Local(spec.Defaults, image, label).Options() {
		o(&c)
	}
	return microsandbox.RestoreConfig{
		PullPolicy: c.PullPolicy, CPUs: &c.CPUs, MemoryMiB: &c.MemoryMiB,
		Labels: c.Labels, MaxDuration: &c.MaxDuration, NetworkPolicy: c.Network,
	}
}

func get(c *microsandbox.LocalContext, name string) (*microsandbox.Sandbox, error) {
	sb, _, err := wait(time.Minute, func() (*microsandbox.Sandbox, error) {
		return c.Sandboxes().Get(context.Background(), name)
	}, func(late *microsandbox.Sandbox) { late.Close() })
	return sb, err
}

func (b *box) destroy() (time.Duration, error) {
	_, took, err := wait(2*time.Minute, func() (struct{}, error) { return struct{}{}, b.Destroy(context.Background()) }, nil)
	return took, err
}

func cleanupSandbox(name string) {
	sb, err := get(local, name)
	if microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		return
	}
	if err == nil {
		defer sb.Close()
		_, _, err = wait(2*time.Minute, func() (struct{}, error) {
			return struct{}{}, sb.Destroy(context.Background(), microsandbox.WithDestroyForce())
		}, nil)
	}
	if err != nil && !microsandbox.IsKind(err, microsandbox.ErrSandboxNotFound) {
		probe("cleanup", "sandbox", name, "error", err)
	}
}

// save makes a new group for every snapshot, as a chain of restores has to.
func save(t *testing.T, b *box) (*microsandbox.Checkpoint, time.Duration, error) {
	group := newName("snap")
	t.Cleanup(func() { cleanupGroup(group) })
	r, took, err := wait(opLimit, func() (*microsandbox.SnapshotCreateResult, error) {
		return b.Snapshot(context.Background(), group, microsandbox.WithSnapshotCaptureConfig(microsandbox.SnapshotCaptureConfig{Name: "warm"}))
	}, nil)
	if err != nil {
		return nil, took, err
	}
	return r.Checkpoint, took, nil
}

func cleanupGroup(group string) {
	_, _, err := wait(2*time.Minute, func() (struct{}, error) {
		ctx := context.Background()
		g, err := local.Snapshots().Get(ctx, group)
		if err != nil {
			return struct{}{}, err
		}
		members, err := g.Checkpoints(ctx)
		if err != nil {
			return struct{}{}, err
		}
		for _, cp := range members {
			if _, err := cp.Remove(ctx, microsandbox.CheckpointRemoveOptions{Force: true}); err != nil {
				return struct{}{}, err
			}
		}
		_, err = g.Remove(ctx)
		return struct{}{}, err
	}, nil)
	if err != nil && !microsandbox.IsKind(err, microsandbox.ErrSnapshotNotFound) {
		probe("cleanup", "group", group, "error", err)
	}
}

// ---- commands in the guest ------------------------------------------------------

func (b *box) exec(user string, limit time.Duration, script string, args []string) (string, error) {
	o, _, err := wait(limit+time.Minute, func() (*microsandbox.ExecOutput, error) {
		ctx, cancel := context.WithTimeout(context.Background(), limit+30*time.Second)
		defer cancel()
		return b.Exec(ctx, "bash", append([]string{"-euo", "pipefail", "-c", script, "probe"}, args...),
			microsandbox.WithExecUser(user), microsandbox.WithExecCwd("/home/runner"),
			microsandbox.WithExecTimeout(limit),
			microsandbox.WithExecEnv(map[string]string{"DOCKER_HOST": "unix:///var/run/docker.sock", "HOME": "/home/runner"}))
	}, nil)
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(o.Stdout())
	if !o.Success() {
		return out, &guestError{o.ExitCode(), strings.TrimSpace(out + "\n" + o.Stderr())}
	}
	return out, nil
}

func (b *box) sh(limit time.Duration, script string, args ...string) (string, error) {
	return b.exec("runner", limit, script, args)
}

func (b *box) root(limit time.Duration, script string, args ...string) (string, error) {
	return b.exec("root", limit, script, args)
}

// phase runs a part of a job and returns the bytes the VM received meanwhile
// and the milliseconds it took. Docker's own interfaces are left out: they
// would count a container's traffic twice.
func (b *box) phase(script string) (rx, ms int64, err error) {
	out, err := b.sh(6*time.Minute, `rx() { local n=0 d; for d in /sys/class/net/*; do
	case ${d##*/} in lo|docker*|br-*|veth*) ;; *) n=$((n + $(cat "$d/statistics/rx_bytes"))) ;; esac; done; echo "$n"; }
before=$(rx) start=$(date +%s%N) rc=0
bash -euo pipefail -c "$1" >/tmp/probe-phase.log 2>&1 || rc=$?
echo "$(($(rx) - before)) $((($(date +%s%N) - start) / 1000000))"
[ "$rc" = 0 ] || { tail -n 40 /tmp/probe-phase.log >&2; exit "$rc"; }`, jobEnv+script)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscan(out, &rx, &ms); err != nil {
		return 0, 0, fmt.Errorf("parse %q: %w", out, err)
	}
	return rx, ms, nil
}

// startDocker starts dockerd with production's prelude, in an exec that stays
// open as the Runner's does, and returns the time until docker info works. It
// polls faster than docker_ready, which would round to whole seconds.
func (b *box) startDocker() (time.Duration, error) {
	begin := time.Now()
	h, _, err := wait(time.Minute, func() (*microsandbox.ExecHandle, error) {
		return b.ExecStream(context.Background(), "bash", []string{"-c", prelude + `
until docker info >/dev/null 2>&1; do
  if [ -z "$(jobs -r)" ]; then echo PROBE_DOCKERD_DIED; exit 1; fi
  sleep 0.1
done
echo PROBE_DOCKERD_READY
wait "$daemon_pid"
`, "probe", "0"}, microsandbox.WithExecUser("runner"), microsandbox.WithExecCwd("/home/runner"))
	}, func(late *microsandbox.ExecHandle) { late.Close() })
	if err != nil {
		return 0, fmt.Errorf("start dockerd: %w", err)
	}
	result := make(chan error, 2) // ready, then ended; only the first is read
	go func() {
		defer h.Close()
		var out strings.Builder
		ready := false
		for {
			ev, err := h.Recv(context.Background())
			switch {
			case err != nil:
				result <- &msbError{err}
				return
			case ev.Kind == microsandbox.ExecEventDone || ev.Kind == microsandbox.ExecEventFailed:
				result <- &guestError{1, "dockerd ended before it was ready: " + out.String()}
				return
			case ready || (ev.Kind != microsandbox.ExecEventStdout && ev.Kind != microsandbox.ExecEventStderr):
				continue
			}
			out.Write(ev.Data)
			if strings.Contains(out.String(), "PROBE_DOCKERD_READY") {
				ready = true
				result <- nil
			}
		}
	}()
	select {
	case err = <-result:
	case <-time.After(90 * time.Second): // the wait of production's docker_ready
		err = fmt.Errorf("docker not ready: %w", errTimeout)
	}
	took := time.Since(begin)
	if err != nil {
		return took, fmt.Errorf("%w\n%s", err, b.dockerLog())
	}
	return took, nil
}

func (b *box) dockerLog() string {
	out, err := b.sh(time.Minute, `tail -n 40 /tmp/dockerd.log`)
	if err != nil {
		return "no dockerd log: " + err.Error()
	}
	return "dockerd log tail:\n" + out
}

// stopDocker ends dockerd like the prelude's cleanup (SIGTERM), waits, and syncs.
func (b *box) stopDocker() error {
	_, err := b.sh(time.Minute, `pid=$(sudo cat /var/run/docker.pid)
sudo kill -TERM "$pid"
for ((i=0; i<300; i++)); do [ -d "/proc/$pid" ] || break; sleep 0.1; done
[ ! -d "/proc/$pid" ] || { echo 'dockerd still runs after 30 s' >&2; exit 1; }
sync`)
	return err
}

// ---- results ---------------------------------------------------------------------

var errTimeout = errors.New("the probe stopped waiting")

type msbError struct{ err error }

func (e *msbError) Error() string { return e.err.Error() }
func (e *msbError) Unwrap() error { return e.err }

type guestError struct {
	code   int
	output string
}

func (e *guestError) Error() string { return fmt.Sprintf("exit status %d: %s", e.code, e.output) }

// wait runs f, an msb call, for at most limit. The call is never cancelled: when
// the wait ends first it goes on, and late gets rid of what it still returns.
func wait[T any](limit time.Duration, f func() (T, error), late func(T)) (T, time.Duration, error) {
	type result struct {
		v   T
		err error
	}
	res := make(chan result, 1)
	begin := time.Now()
	go func() {
		v, err := f()
		res <- result{v, err}
	}()
	select {
	case r := <-res:
		if r.err != nil {
			r.err = &msbError{r.err}
		}
		return r.v, time.Since(begin), r.err
	case <-time.After(limit):
		go func() {
			if r := <-res; r.err == nil && late != nil {
				late(r.v)
			}
		}()
		var zero T
		return zero, limit, fmt.Errorf("%w after %s", errTimeout, limit)
	}
}

func cause(err error) string {
	var guest *guestError
	var msb *msbError
	switch {
	case errors.Is(err, errTimeout), errors.Is(err, context.DeadlineExceeded), microsandbox.IsKind(err, microsandbox.ErrExecTimeout):
		return "timeout"
	case errors.As(err, &guest):
		return "guest-exit"
	case errors.As(err, &msb):
		return "msb-error"
	}
	return "probe-broken"
}

// failed reports a question that got no answer. The test goes on.
func failed(t *testing.T, question, step string, err error) {
	t.Helper()
	if err == nil { // only the checksum comparison has no error of its own
		err = &guestError{0, "content differs"}
	}
	probe(question, "step", step, "failed", cause(err), "error", err)
	t.Errorf("%s: %s: %v", question, step, err)
}

// probe prints one result line, and adds it to the job summary at once, so that
// a run that is cut short still shows what it found.
func probe(question string, kv ...any) {
	var line strings.Builder
	for i := 0; i+1 < len(kv); i += 2 {
		v := fmt.Sprint(kv[i+1])
		if d, ok := kv[i+1].(time.Duration); ok {
			v = strconv.FormatFloat(d.Seconds(), 'f', 2, 64)
		}
		if v == "" || strings.ContainsAny(v, " \t\r\n\"") {
			v = strconv.Quote(v)
		}
		fmt.Fprintf(&line, " %v=%s", kv[i], v)
	}
	fmt.Printf("PROBE %s%s\n", question, line.String())
	if summary != nil {
		s := strings.NewReplacer("|", `\|`, "<", "&lt;").Replace(strings.TrimSpace(line.String()))
		if len(s) > 1500 {
			s = strings.ToValidUTF8(s[:1500], "") + " ... (see the log)"
		}
		fmt.Fprintf(summary, "| %s | %s |\n", question, s)
	}
}

func mib(bytes int64) string { return strconv.FormatFloat(float64(bytes)/(1<<20), 'f', 2, 64) }

// ---- the host -----------------------------------------------------------------------

func testDeadline(t *testing.T) time.Time {
	if d, ok := t.Deadline(); ok {
		return d
	}
	return time.Now().Add(time.Hour)
}

// diskMiB is the space allocated under dir, with hard links counted once.
func diskMiB(dir string) int64 {
	var blocks int64
	seen := map[[2]uint64]bool{}
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // files come and go while a VM runs
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		st := info.Sys().(*syscall.Stat_t)
		if id := [2]uint64{uint64(st.Dev), st.Ino}; !seen[id] {
			seen[id] = true
			blocks += st.Blocks
		}
		return nil
	})
	return blocks * 512 / (1 << 20)
}

func freeMiB() int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(home, &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize) / (1 << 20)
}

func df() {
	out, err := exec.Command("df", "-hT", "/", home).CombinedOutput()
	fmt.Printf("%s", out)
	probe("disk", "home_mib", diskMiB(home), "free_mib", freeMiB(), "df_ok", err == nil)
}

// listTree logs a snapshot's files, to see how it is stored.
func listTree(dir string) {
	fmt.Printf("files of snapshot %s (allocated KiB, links, size):\n", dir)
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			st := info.Sys().(*syscall.Stat_t)
			rel, _ := filepath.Rel(dir, p)
			fmt.Printf("  %9d %3d %12d %s\n", st.Blocks/2, st.Nlink, info.Size(), rel)
		}
		return nil
	})
}

// processes counts host processes whose command line names the sandbox.
func processes(name string) int {
	n := 0
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), name) {
			n++
		}
	}
	return n
}

package guest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var scripts = map[string]string{"runner": runnerScript, "selftest": selfTestScript}

func TestScriptSyntax(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for name, s := range scripts {
		t.Run(name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), name+".sh")
			if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(bash, "-n", f).CombinedOutput(); err != nil {
				t.Fatalf("bash -n: %v\n%s", err, out)
			}
		})
	}
}

func TestScriptsShareTheDockerStartUp(t *testing.T) {
	for name, s := range scripts {
		if !strings.HasPrefix(s, prelude) || !strings.Contains(s, "docker_ready") {
			t.Errorf("%s script does not use the shared prelude", name)
		}
	}
}

func TestRunnerScriptNeverLogsJITConfig(t *testing.T) {
	script := runnerScript
	if strings.Contains(script, "set -x") || strings.Contains(script, "set -o xtrace") {
		t.Error("script must not enable xtrace")
	}
	if !strings.Contains(script, "read -r config") {
		t.Error("script must read the JIT config from stdin")
	}
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "echo") && strings.Contains(line, "$config") {
			t.Errorf("script echoes the JIT config: %s", line)
		}
	}
	if !strings.Contains(script, "unset config") {
		t.Error("script must unset the JIT config")
	}
}

func TestSelfTestScriptChecks(t *testing.T) {
	for _, want := range []string{
		"https://api.github.com",
		"--max-time 3 http://169.254.169.254/",
		"docker info",
		"self-test: FAIL",
		"self-test: ok",
	} {
		if !strings.Contains(selfTestScript, want) {
			t.Errorf("self-test script lacks %q", want)
		}
	}
	if strings.Contains(selfTestScript, "config") && strings.Contains(selfTestScript, "run.sh") {
		t.Error("self-test must not register or start a runner")
	}
}

// GitHub limits anonymous requests per address, so a shared one often gets a
// 403. That is still an answer: the Runner can reach GitHub. Runs the real
// script with stand-ins for docker, sudo, id and curl.
func TestSelfTestCountsAnyAnswerFromGitHub(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for _, tc := range []struct {
		name, curl string // how curl ends for api.github.com
		want       int
	}{
		{"200", "exit 0", 0},
		// curl fails on an HTTP error only with -f.
		{"403", `[[ " $* " =~ " -"[a-zA-Z]*f ]] && exit 22; exit 0`, 0},
		{"no answer", "exit 6", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"docker": "exit 0",
				"sudo":   `[ "$1" != dockerd ] || exec sleep 60`,
				"id":     "echo runner",
				"curl":   `case "$*" in *api.github.com*) ` + tc.curl + ` ;; *) exit 28 ;; esac`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.ReplaceAll(selfTestScript, "/tmp/dockerd.log", dir+"/dockerd.log")
			cmd := exec.Command(bash, "-c", script, "gh-runners-msb", "0")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
			out, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != tc.want {
				t.Errorf("exit status = %d, want %d\n%s", got, tc.want, out)
			}
		})
	}
}

func TestPreludeLoopMountsDockerStorageBeforeDockerd(t *testing.T) {
	mkfs := strings.Index(prelude, "mkfs.ext4")
	mount := strings.Index(prelude, "mount -o loop")
	dockerd := strings.Index(prelude, "sudo dockerd")
	if mkfs < 0 || mount < 0 || dockerd < 0 {
		t.Fatalf("prelude lacks mkfs.ext4 (%d), mount -o loop (%d) or dockerd (%d)", mkfs, mount, dockerd)
	}
	if mkfs > mount || mount > dockerd {
		t.Error("prelude must mkfs, then loop-mount, then start dockerd")
	}
	for _, want := range []string{`"${1:-0}"`, "truncate -s", "mkfs.ext4 -q -F", "/var/lib/docker.ext4", "could not loop-mount"} {
		if !strings.Contains(prelude, want) {
			t.Errorf("prelude lacks %q", want)
		}
	}
}

func TestScriptArgsPassTheLoopSizeAsAPositionalArgument(t *testing.T) {
	got := scriptArgs("body", 2048)
	want := []string{"-c", "body", "gh-runners-msb", "2048"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := scriptArgs("body", 0); got[3] != "0" {
		t.Errorf("local size = %q, want 0", got[3])
	}
}

// guestBash returns a bash that can run the guest scripts, as the Runner image's
// can. The one that comes with macOS cannot.
func guestBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	if exec.Command(bash, "-c", "((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 404))").Run() != nil {
		t.Fatalf("%s is older than 4.4, which the guest scripts need; on macOS: brew install bash", bash)
	}
	return bash
}

// Failing to get the Cache ready must not turn a finished job into a
// failed Runner. Runs the real script with stand-ins for docker, sudo and run.sh.
func TestPreparingTheCacheKeepsTheExitStatus(t *testing.T) {
	bash := guestBash(t)
	for _, tc := range []struct {
		want   int
		docker string // stand-in; the prelude needs a working "docker info"
		clean  bool   // the disk is called ready, so it may be saved
	}{
		{0, "exit 0", true},
		{3, "exit 0", true},
		{0, `[ "$1" = info ]`, false},
		{3, `[ "$1" = info ]`, false},
		// A container that cannot be removed: what it wrote is still there.
		{0, `[ "$1" != ps ] || echo id`, false},
		// A container made after the containers were removed.
		{0, `[ "$1" != network ] || touch made-late`, false},
	} {
		want := tc.want
		dir := t.TempDir()
		for name, body := range map[string]string{
			"docker": tc.docker,
			"sudo": `case "$1" in dockerd) exec sleep 60 ;; kill) shift; kill "$@" ;;
				find) [[ "$2" != */layerdb/mounts ]] || [ ! -e made-late ] || echo id ;;
				mount) echo "$4" >>` + dir + `/mounts ;; umount) echo "$3" >>` + dir + `/umounts ;; esac`,
			"df":     "echo 1 2",
			"run.sh": fmt.Sprintf("exit %d", want),
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// Keep the script inside dir.
		script := strings.NewReplacer("/tmp/dockerd.log", dir+"/dockerd.log", "/home/runner", dir).Replace(runnerScript)
		cmd := exec.Command(bash, "-c", script, "gh-runners-msb", "0", dir+"/cache", "o/r")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader("jit\n")
		out, _ := cmd.CombinedOutput()
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("exit status = %d, want %d\n%s", got, want, out)
		}
		if !strings.Contains(string(out), "\n"+JobOver+"\n") {
			t.Errorf("the host is not told that the job is over:\n%s", out)
		}
		if got := strings.Contains(string(out), "\n"+DiskReady+"\n"); got != tc.clean {
			t.Errorf("docker %q: disk ready = %v, want %v:\n%s", tc.docker, got, tc.clean, out)
		}
		if !tc.clean {
			continue
		}
		// A folder left mounted keeps the disk busy, and it is then never saved.
		lines := func(name string) []string {
			b, _ := os.ReadFile(filepath.Join(dir, name))
			return strings.Fields(string(b))
		}
		mounts := append([]string{dir + "/cache"}, lines("mounts")...)
		umounts := lines("umounts")
		slices.Reverse(umounts)
		if len(mounts) < 10 || !slices.Equal(mounts, umounts) {
			t.Errorf("mounted %q\nunmounted, last first: %q", mounts, umounts)
		}
	}
}

// The kept .git folder must hold the history and nothing else: the job's token
// can be in its config, and every job of the Pool can read the cache.
func TestCacheKeepsOnlyGitHistory(t *testing.T) {
	bash := guestBash(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	const setup = `
set -euo pipefail
sudo() { "$@"; }
chown() { :; }
commit() { git -c user.name=n -c user.email=e commit -q --allow-empty -m "$1"; }
git init -q --bare up && git init -q a && (cd a && echo hi >f && git add f && commit one && git push -q ../up HEAD:refs/heads/main)
ws=$HOME/_work/r/r; mkdir -p "$ws" cache
cd "$ws" && git init -q . && git remote add origin "$url"
git fetch -q --depth=1 "$HOME/up" main:refs/remotes/origin/main && git checkout -q --detach origin/main
git config http.https://github.com/.extraheader 'AUTHORIZATION: basic SECRET'
echo SECRET | tee .git/hooks/post-checkout .git/FETCH_HEAD >/dev/null
mkdir -p .git/modules/m && echo SECRET >.git/modules/m/config
cd "$HOME"; cache_dir=$HOME/cache cache_repo=O/R
`
	functions := func(s, from, to string) string {
		i := strings.Index(s, from)
		j := strings.Index(s, to)
		if i < 0 || j < i {
			t.Fatalf("no %q before %q", from, to)
		}
		return s[i:j]
	}
	run := func(t *testing.T, url, script string) string {
		dir := t.TempDir()
		code := functions(prelude, "cache_git_restore() {", "cache_mount() {") + functions(runnerTail, "cache_git_save() {", "# cache_finish leaves")
		cmd := exec.Command(bash, "-c", strings.ReplaceAll(setup+code, "/home/runner", dir)+script)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir, "url="+url, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return string(out)
	}
	for _, url := range []string{"https://github.com/o/r", "https://github.com/O/r.git", "git@github.com:o/r.git"} {
		t.Run(url, func(t *testing.T) {
			// The next job: a new Runner with an empty workspace, then what
			// actions/checkout does with a repository it finds there.
			out := run(t, url, `
cache_git_save
if grep -rl SECRET cache; then echo leaked; fi
rm -rf _work; cache_git_restore
cd _work/r/r && test ! -e f
git checkout -q --detach && git clean -ffdxq && git reset -q --hard HEAD && cat f
git config --get remote.origin.url
(cd ~/a && commit two && git push -q ../up HEAD:main)
git fetch -q --depth=1 ~/up +main:refs/remotes/origin/main && git checkout -q --force refs/remotes/origin/main && git log -1 --format=%s && git fsck
`)
			if !strings.Contains(out, "hi\n"+url+"\ntwo\n") || strings.Contains(out, "leaked") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
	t.Run("tags stay out", func(t *testing.T) {
		out := run(t, "https://github.com/o/r", `
git -C "$ws" tag loose && git -C "$ws" tag packed && git -C "$ws" pack-refs --all && git -C "$ws" tag again
cache_git_save; rm -rf _work; cache_git_restore; git -C "$ws" for-each-ref --format='%(refname)'
`)
		if out != "refs/remotes/origin/main\n" {
			t.Errorf("refs:\n%s", out)
		}
	})
	t.Run("partial clone", func(t *testing.T) {
		out := run(t, "https://github.com/o/r", `
git -C "$ws" config remote.origin.promisor true && cache_git_save && find cache
git -C "$ws" config --unset remote.origin.promisor && touch "$ws/.git/objects/pack/pack-1.promisor" && cache_git_save && find cache
`)
		if out != "cache\ncache\n" {
			t.Errorf("kept something:\n%s", out)
		}
	})
	for _, url := range []string{"https://github.com/other/r", "https://x:SECRET@github.com/o/r"} {
		t.Run(url, func(t *testing.T) {
			if out := run(t, url, "cache_git_save; find cache"); strings.TrimSpace(out) != "cache" {
				t.Errorf("kept something:\n%s", out)
			}
		})
	}
}

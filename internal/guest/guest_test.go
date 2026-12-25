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

// A failing cleanup of the prototype cache must not turn a finished job into a
// failed Runner. Runs the real script with stand-ins for docker, sudo and run.sh.
func TestCacheCleanupFailureKeepsTheExitStatus(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for _, want := range []int{0, 3} {
		dir := t.TempDir()
		for name, body := range map[string]string{
			"docker": `[ "$1" = info ]`, // everything but `docker info` fails
			"sudo": `case "$1" in dockerd) exec sleep 60 ;; kill) shift; kill "$@" ;;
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
		cmd := exec.Command(bash, "-c", script, "gh-runners-msb", "0", dir+"/cache")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		cmd.Stdin = strings.NewReader("jit\n")
		out, _ := cmd.CombinedOutput()
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("exit status = %d, want %d\n%s", got, want, out)
		}
		if !strings.Contains(string(out), "cache: disk unmounted") {
			t.Errorf("cleanup did not finish:\n%s", out)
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

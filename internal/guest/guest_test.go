package guest

import (
	"os"
	"os/exec"
	"path/filepath"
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

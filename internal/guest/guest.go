// Package guest runs the start-up scripts inside a sandbox: the Runner script
// and the Self-test script, which share one Docker start-up prelude.
package guest

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"strconv"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"
)

//go:embed prelude.sh
var prelude string

//go:embed runner.sh
var runnerTail string

//go:embed selftest.sh
var selfTestTail string

var (
	runnerScript   = prelude + runnerTail
	selfTestScript = prelude + selfTestTail
)

// JobOver is the line the Runner script prints with a cache, once the job is
// over and before it gets the cache disk ready to be saved.
const JobOver = "cache: job over; preparing the disk"

// DiskReady is its last line with a cache, printed only if the disk may be saved.
const DiskReady = "cache: disk ready"

// Run starts dockerd and the JIT runner in sb and blocks until the script
// exits. cacheDir is where the Cache disk (up --cache) is mounted in
// sb, or empty: Docker's data and package managers' downloads then live there,
// with the .git folder of repo (OWNER/REPO), and the disk is unmounted once the
// job is over. dockerLoopMiB > 0 makes the script loop-mount an ext4 file of that
// size at /var/lib/docker first (remote Backend); 0 skips it. The JIT config is delivered through stdin only. Stdout and stderr of
// the script go to out. It returns the script's exit code; err is set when the
// exec itself failed or ctx ended.
func Run(ctx context.Context, sb *microsandbox.Sandbox, jitConfig string, dockerLoopMiB uint32, cacheDir, repo string, out io.Writer) (int, error) {
	args := scriptArgs(runnerScript, dockerLoopMiB)
	if cacheDir != "" {
		args = append(args, cacheDir, repo)
	}
	h, err := sb.ExecStream(ctx, "bash", args,
		microsandbox.WithExecUser("runner"),
		microsandbox.WithExecCwd("/home/runner"),
		microsandbox.WithExecStdinPipe(),
		microsandbox.WithExecEnv(map[string]string{
			"ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT": "1",
			"RUNNER_MANUALLY_TRAP_SIG":           "0",
		}),
	)
	if err != nil {
		return 0, fmt.Errorf("start guest script: %w", err)
	}
	defer h.Close()

	stdin := h.TakeStdin()
	if _, err := io.WriteString(stdin, jitConfig+"\n"); err != nil {
		return 0, fmt.Errorf("send JIT config: %w", err)
	}
	if err := stdin.Close(); err != nil {
		return 0, fmt.Errorf("close stdin: %w", err)
	}
	return drain(ctx, h, out, out)
}

// SelfTest runs the Self-test checks in sb: Docker ready, docker info as
// runner, GitHub reachable, the metadata endpoint unreachable. Each check
// prints a "self-test: ok|FAIL <check>" line to out. It returns the script's
// exit code (0 only if every check passed); err is set when the exec itself
// failed or ctx ended. Unlike Run it takes no stdin and no runner env.
// dockerLoopMiB is as for Run.
func SelfTest(ctx context.Context, sb *microsandbox.Sandbox, dockerLoopMiB uint32, out io.Writer) (int, error) {
	h, err := sb.ExecStream(ctx, "bash", scriptArgs(selfTestScript, dockerLoopMiB),
		microsandbox.WithExecUser("runner"),
		microsandbox.WithExecCwd("/home/runner"),
	)
	if err != nil {
		return 0, fmt.Errorf("start self-test script: %w", err)
	}
	defer h.Close()
	return drain(ctx, h, out, out)
}

// FormatCache puts an empty ext4 filesystem on the image file at path in sb.
// It is for up --cache, and it runs in a sandbox because a macOS host has no
// mkfs.ext4, while the Image contract guarantees it here.
func FormatCache(ctx context.Context, sb *microsandbox.Sandbox, path string, out io.Writer) error {
	h, err := sb.ExecStream(ctx, "sudo", []string{"-n", "mkfs.ext4", "-q", "-F", "-m", "0", path},
		microsandbox.WithExecUser("runner"),
		microsandbox.WithExecCwd("/home/runner"),
	)
	if err != nil {
		return fmt.Errorf("start mkfs.ext4: %w", err)
	}
	defer h.Close()
	code, err := drain(ctx, h, out, out)
	if err == nil && code != 0 {
		err = fmt.Errorf("mkfs.ext4 exited with status %d", code)
	}
	return err
}

// scriptArgs is the bash argv for a script. The loop size is a positional
// argument ($1): env would leak into run.sh and every job, and templating
// would stop the script being a static embed. It is not a secret.
func scriptArgs(script string, dockerLoopMiB uint32) []string {
	return []string{"-c", script, "gh-runners-msb", strconv.FormatUint(uint64(dockerLoopMiB), 10)}
}

// CopyDiagnostics streams dockerd's log and the Runner's _diag directory out of
// sb as a tar archive on archive; tar's own stderr goes to errs. A missing path
// is not a failure (--ignore-failed-read): the fake runner and early failures
// have no _diag. It returns an error when the exec failed or tar exited
// non-zero. The in-VM paths live only here: /tmp/dockerd.log is written by
// prelude.sh, and /home/runner/_diag is the actions-runner's diagnostics dir.
//
// It runs as root through sudo, as the prelude does, because a job may leave
// root-owned files in _diag. The archive is untrusted: a job can replace tar.
func CopyDiagnostics(ctx context.Context, sb *microsandbox.Sandbox, archive, errs io.Writer) error {
	h, err := sb.ExecStream(ctx, "sudo", []string{"-n", "tar", "-cf", "-", "--ignore-failed-read",
		"-C", "/tmp", "dockerd.log", "-C", "/home/runner", "_diag"},
		microsandbox.WithExecUser("runner"),
		microsandbox.WithExecCwd("/home/runner"),
	)
	if err != nil {
		return fmt.Errorf("start diagnostics copy: %w", err)
	}
	defer h.Close()
	code, err := drain(ctx, h, archive, errs)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("tar exited with status %d", code)
	}
	return nil
}

// drain copies the script's stdout to stdout and stderr to stderr until it is
// done.
func drain(ctx context.Context, h *microsandbox.ExecHandle, stdout, stderr io.Writer) (int, error) {
	code := 0
	exited := false
	for {
		ev, err := h.Recv(ctx)
		if err != nil {
			return 0, fmt.Errorf("guest script: %w", err)
		}
		switch ev.Kind {
		case microsandbox.ExecEventStdout:
			stdout.Write(ev.Data)
		case microsandbox.ExecEventStderr:
			stderr.Write(ev.Data)
		case microsandbox.ExecEventExited:
			code, exited = ev.ExitCode, true
		case microsandbox.ExecEventFailed:
			return 0, errors.New("guest script failed to run")
		case microsandbox.ExecEventDone:
			// Done without Exited is how a VM killed under the exec can look.
			if !exited {
				return 0, errors.New("guest script ended without an exit status (sandbox stopped?)")
			}
			return code, nil
		}
	}
}

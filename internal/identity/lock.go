package identity

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// StateDir is where per-Pool lock files live: $XDG_STATE_HOME (when absolute)
// or the platform default, plus gh-runners-msb. It is created if missing.
func StateDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" || !filepath.IsAbs(base) {
		if runtime.GOOS == "darwin" {
			cfg, err := os.UserConfigDir()
			if err != nil {
				return "", err
			}
			base = cfg
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, ".local", "state")
		}
	}
	dir := filepath.Join(base, "gh-runners-msb")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Lock is a held per-Pool lock. The kernel drops it when the process dies.
type Lock struct{ f *os.File }

// LockedError means another process holds the lock. PID is 0 when unknown.
type LockedError struct{ PID int }

func (e *LockedError) Error() string {
	if e.PID == 0 {
		return "lock held (pid unknown)"
	}
	return fmt.Sprintf("lock held by pid %d", e.PID)
}

// AcquireLock takes a non-blocking exclusive flock on <dir>/<poolID>.lock and
// records the PID in it (informational only). The file is never deleted:
// removing it on release would race with a concurrent acquirer.
func AcquireLock(dir, poolID string) (*Lock, error) {
	path := filepath.Join(dir, poolID+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			b, _ := os.ReadFile(path)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			return nil, &LockedError{PID: max(pid, 0)}
		}
		return nil, err
	}
	// Best effort: the PID only feeds an error message.
	if err := f.Truncate(0); err == nil {
		f.WriteString(strconv.Itoa(os.Getpid()))
	}
	return &Lock{f: f}, nil
}

// Release drops the lock. Safe to call more than once.
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

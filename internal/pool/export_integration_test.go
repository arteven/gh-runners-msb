//go:build integration

package pool

import (
	"os"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/runlog"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

// The integration tests live in package pool_test; these reach the unexported
// test hooks without adding a seam around the SDK.

// WithHooks sets the createWait and destroyTimeout test hooks.
func WithHooks(c Config, createWait, destroyTimeout time.Duration) Config {
	c.createWait, c.destroyTimeout = createWait, destroyTimeout
	return c
}

// Settle runs the settle step of an abandoned create for the sandbox name, as if
// its Create had returned createErr (sb may be nil).
func Settle(c Config, name string, sb *microsandbox.Sandbox, createErr error) error {
	if c.destroyTimeout == 0 {
		c.destroyTimeout = defaultDestroyTimeout
	}
	logs, err := runlog.Open(c.LogDir)
	if err != nil {
		return err
	}
	rd, err := logs.Runner(name)
	if err != nil {
		return err
	}
	if c.Sizes == (spec.Sizes{}) {
		c.Sizes = spec.Defaults
	}
	p := &runner{cfg: c, con: &console{out: os.Stdout, err: os.Stderr, now: time.Now}, spec: spec.Local(c.Sizes, c.Image, c.Identity.ID), logs: logs, cancel: func() {}}
	l := &runnerLog{con: p.con, who: "test", host: rd.Host}
	p.settle(l, rd, name, sb, createErr)
	return p.fatalErr()
}

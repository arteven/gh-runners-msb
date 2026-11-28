package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/pool"
)

// newCleanupCmd declares only -R and --label: cobra rejects every other flag
// as unknown, which is how cleanup refuses `up`'s sizing and safety flags.
func newCleanupCmd() *cobra.Command {
	var repoFlag, label string
	cmd := &cobra.Command{
		Use:   "cleanup",
		Short: "Remove leftover runners and sandboxes of a Pool",
		Long: "Remove the sandboxes and runner registrations a crashed Pool left behind.\n" +
			"Acts only on this Pool ID (repository + label) and on the active msb Backend.\n" +
			"Refuses while a Pool with that ID is running.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(label) == "" {
				return errors.New("--label must not be empty")
			}
			return runCleanup(cmd, repoFlag, label)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&repoFlag, "repo", "R", "", "repository as [HOST/]OWNER/REPO (default: current repository)")
	f.StringVar(&label, "label", defaultLabel, "runner label of the Pool to clean up")
	return cmd
}

func runCleanup(cmd *cobra.Command, repoFlag, label string) error {
	t, err := resolveTarget(repoFlag, label)
	if err != nil {
		return err
	}

	ctx, stop := interruptible(cmd.Context())
	defer stop()

	gh := github.New(t.repo)
	// The public-repo check is skipped (cleanup starts no Runner) and there is
	// deliberately no quotas preflight: it belongs to `up` alone.
	if err := checkGitHub(ctx, gh, displayRepo(t.repo), publicSkip); err != nil {
		return err
	}
	stateDir, err := identity.StateDir()
	if err != nil {
		return fmt.Errorf("locating state dir: %w", err)
	}
	err = pool.Cleanup(ctx, pool.Config{
		Label:     label,
		Repo:      displayRepo(t.repo),
		Identity:  t.id,
		GitHub:    gh,
		Backend:   t.backend,
		Sandboxes: t.sandboxes,
		StateDir:  stateDir,
		Out:       cmd.OutOrStdout(),
		Err:       cmd.ErrOrStderr(),
	})
	if err != nil && ctx.Err() != nil {
		return errors.New("cleanup interrupted")
	}
	return err
}

// interruptible cancels the returned context on the first SIGINT/SIGTERM, so
// in-flight destroys finish, and exits at once on the second.
func interruptible(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-done:
			return
		}
		select {
		case <-sigs:
			os.Exit(1)
		case <-done:
		}
	}()
	return ctx, func() {
		signal.Stop(sigs)
		close(done)
		cancel()
	}
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cli/go-gh/v2/pkg/repository"
	"github.com/spf13/cobra"
	microsandbox "github.com/superradcompany/microsandbox/sdk/go"

	"github.com/arteven/gh-runners-msb/internal/github"
	"github.com/arteven/gh-runners-msb/internal/identity"
	"github.com/arteven/gh-runners-msb/internal/msbprofile"
	"github.com/arteven/gh-runners-msb/internal/pool"
	"github.com/arteven/gh-runners-msb/internal/quotas"
	"github.com/arteven/gh-runners-msb/internal/runlog"
	"github.com/arteven/gh-runners-msb/internal/size"
	"github.com/arteven/gh-runners-msb/internal/spec"
)

const defaultLabel = "msb-docker"

func newUpCmd() *cobra.Command {
	var (
		repoFlag string
		slots    int
		label    string
		logs     string
		image    string

		allowPublic bool

		cpus                     int
		memory, disk, dockerDisk string

		cache       bool
		cacheGrowth string
		cacheGap    time.Duration
	)
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Start runners for a repository",
		Long: `Start runners for a repository and keep a fixed number of them ready.

On a remote msb Backend the plan's limits are read first, and settings that can
never fit are refused. On the msb Free plan, use --slots 1 --cpus 1 --memory 1G.

To save flags, use a gh alias; extra arguments are appended:
  gh alias set msb-free 'runners-msb up --slots 1 --cpus 1 --memory 1G'
  gh msb-free -R OWNER/REPO`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Validate before any I/O.
			if slots < 1 {
				return fmt.Errorf("--slots must be at least 1, got %d", slots)
			}
			if strings.TrimSpace(label) == "" {
				return errors.New("--label must not be empty")
			}
			if cache {
				disk, dockerDisk = cacheSizes(disk, dockerDisk, cmd.Flags().Changed("disk"), cmd.Flags().Changed("docker-disk"))
			}
			sizes, err := parseSizes(cpus, memory, disk, dockerDisk)
			if err != nil {
				return err
			}
			for _, name := range []string{"cache-min-growth", "cache-save-gap"} {
				if cmd.Flags().Changed(name) && !cache {
					return fmt.Errorf("--%s needs --cache", name)
				}
			}
			cacheCfg, err := parseCache(cache, cacheGrowth, cacheGap)
			if err != nil {
				return err
			}
			return runUp(cmd, upOptions{repo: repoFlag, slots: slots, label: label, sizes: sizes, allowPublic: allowPublic, logs: logs, image: image, cache: cacheCfg})
		},
	}
	f := cmd.Flags()
	f.StringVarP(&repoFlag, "repo", "R", "", "repository as [HOST/]OWNER/REPO (default: current repository)")
	f.IntVar(&slots, "slots", 5, "number of runners to keep ready")
	f.StringVar(&label, "label", defaultLabel, "runner label that jobs target in runs-on")
	f.StringVar(&logs, "logs", "", "directory for runner logs (default: <user cache dir>/gh-runners-msb/logs)")
	f.StringVar(&image, "image", "", "Runner image, used as given and pulled only if missing (default: "+spec.DefaultImage+", refreshed at every start)")
	f.BoolVar(&allowPublic, "allow-public-repo", false, "allow a public repository (fork PRs could run code on your machine)")
	f.IntVar(&cpus, "cpus", int(spec.Defaults.CPUs), "virtual CPUs per runner")
	f.StringVar(&memory, "memory", "4G", "memory per runner (e.g. 4G, 512MiB)")
	f.StringVar(&disk, "disk", "5G", "writable disk budget per runner, including Docker's share; "+cacheDisk+" with --cache")
	f.StringVar(&dockerDisk, "docker-disk", "2G", "Docker's share of --disk; must be smaller than --disk; "+cacheDockerDisk+" with --cache")
	f.BoolVar(&cache, "cache", false, "EXPERIMENTAL, local Backend only: start runners with the Docker data, packages, toolchains and git history that earlier default-branch jobs downloaded (stored on --docker-disk); refused on public repositories")
	f.StringVar(&cacheGrowth, "cache-min-growth", "10M", "with --cache: save only after a job that added at least this much")
	f.DurationVar(&cacheGap, "cache-save-gap", 30*time.Minute, "with --cache: least time between two saves")
	return cmd
}

// Default --disk and --docker-disk with --cache, and the difference that is kept
// between them when only one is given.
const (
	cacheDisk         = "14G"
	cacheDockerDisk   = "10G"
	cacheWorkspaceMiB = 4 << 10
)

// cacheSizes is --disk and --docker-disk with --cache, which needs more room on
// the docker disk. A given value stays, and the other one follows it.
func cacheSizes(disk, dockerDisk string, diskGiven, dockerGiven bool) (string, string) {
	switch {
	case !diskGiven && !dockerGiven:
		return cacheDisk, cacheDockerDisk
	case !diskGiven:
		if mib, err := size.ParseMiB(dockerDisk); err == nil && mib <= math.MaxUint32-cacheWorkspaceMiB {
			disk = fmt.Sprintf("%dM", mib+cacheWorkspaceMiB)
		}
	case !dockerGiven:
		// Never less than without --cache.
		if mib, err := size.ParseMiB(disk); err == nil && mib > cacheWorkspaceMiB+spec.Defaults.DockerMiB {
			dockerDisk = fmt.Sprintf("%dM", mib-cacheWorkspaceMiB)
		}
	}
	return disk, dockerDisk
}

// parseCache turns the cache flags into a CacheConfig without its
// Dir, which needs the Pool ID. It is nil when the cache is off.
func parseCache(on bool, growth string, gap time.Duration) (*pool.CacheConfig, error) {
	if !on {
		return nil, nil
	}
	mib, err := size.ParseMiB(growth)
	if err != nil {
		return nil, fmt.Errorf("--cache-min-growth: %w", err)
	}
	if gap < 0 {
		return nil, fmt.Errorf("--cache-save-gap must not be negative, got %s", gap)
	}
	return &pool.CacheConfig{MinGrowth: int64(mib) << 20, SaveGap: gap}, nil
}

// placeCache sets where the cache lives, or refuses it on a remote Backend.
func placeCache(c *pool.CacheConfig, b msbprofile.Backend, poolID string) error {
	if c == nil {
		return nil
	}
	if b.Kind == msbprofile.Remote {
		return fmt.Errorf("--cache works on the local Backend only, and the active Backend is %s", b)
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("--cache: locating cache dir: %w", err)
	}
	c.Dir = filepath.Join(base, "gh-runners-msb", "cache", poolID)
	return nil
}

// imageConfig maps the --image flag onto pool.Config's Image and RefreshImage.
// Only the default image is refreshed: a given image is used as given, even if
// it is spelled like the default.
func imageConfig(flag string) (image string, refresh bool) {
	if flag == "" {
		return spec.DefaultImage, true
	}
	return flag, false
}

// parseSizes turns the raw sizing flags into spec.Sizes. It is pure so every
// rule is testable without cobra and runs before any I/O.
func parseSizes(cpus int, memory, disk, dockerDisk string) (spec.Sizes, error) {
	if cpus < 1 {
		return spec.Sizes{}, fmt.Errorf("--cpus must be at least 1, got %d", cpus)
	}
	if cpus > math.MaxUint8 {
		return spec.Sizes{}, fmt.Errorf("--cpus must be at most %d, got %d", math.MaxUint8, cpus)
	}
	mem, err := size.ParseMiB(memory)
	if err != nil {
		return spec.Sizes{}, fmt.Errorf("--memory: %w", err)
	}
	dsk, err := size.ParseMiB(disk)
	if err != nil {
		return spec.Sizes{}, fmt.Errorf("--disk: %w", err)
	}
	dkr, err := size.ParseMiB(dockerDisk)
	if err != nil {
		return spec.Sizes{}, fmt.Errorf("--docker-disk: %w", err)
	}
	// Compared in MiB: 2048M and 2G are equal. spec.Local relies on this.
	if dkr >= dsk {
		return spec.Sizes{}, fmt.Errorf("--docker-disk (%s) must be smaller than --disk (%s)", dockerDisk, disk)
	}
	return spec.Sizes{CPUs: uint8(cpus), MemoryMiB: mem, DiskMiB: dsk, DockerMiB: dkr}, nil
}

// publicRuleFor is what `up` with these options does about a public repository.
// --cache comes first: --allow-public-repo accepts that a fork's code runs, not
// that it can read what earlier jobs left.
func publicRuleFor(o upOptions) publicRule {
	switch {
	case o.cache != nil:
		return publicNoCache
	case o.allowPublic:
		return publicAllow
	}
	return publicRefuse
}

type upOptions struct {
	repo  string
	slots int
	label string
	sizes spec.Sizes
	logs  string // empty: runlog.DefaultDir
	image string // --image; empty: the default image, refreshed
	cache *pool.CacheConfig

	allowPublic bool
}

func runUp(cmd *cobra.Command, o upOptions) error {
	t, lock, err := resolveTarget(o.repo, o.label)
	if err != nil {
		return err
	}
	defer lock.Release()
	if err := placeCache(o.cache, t.backend, t.id.ID); err != nil {
		return err
	}
	logDir, err := resolveLogDir(o.logs)
	if err != nil {
		return err
	}

	// Three stop levels. The first signal drains: ctx ends, which also stops the
	// preflight. The second cancels running jobs (kill). The third exits at once.
	errOut := cmd.ErrOrStderr()
	kill, cancelKill := context.WithCancel(cmd.Context())
	defer cancelKill()
	ctx, drain := context.WithCancel(kill)
	defer drain()
	stop := onSignals(drain,
		func() {
			pool.Warnf(errOut, "cancelling running jobs; Ctrl-C again to exit now")
			cancelKill()
		},
		func() {
			pool.Warnf(errOut, "exiting now; leftovers are removed at the next start")
			os.Exit(1)
		})
	defer stop()

	// Remote only: refuse settings the plan can never run, before anything else
	// is asked of GitHub or msb. Warnings print now so a later refusal cannot
	// hide them.
	plan, err := quotas.Preflight(ctx, t.backend, o.slots, o.sizes)
	if err != nil {
		if ctx.Err() != nil {
			return nil // a signal during preflight is a clean stop
		}
		return err
	}
	for _, w := range plan.Warnings {
		pool.Warnf(cmd.ErrOrStderr(), "%s", w)
	}

	gh := github.New(t.repo)
	if err := checkGitHub(ctx, gh, displayRepo(t.repo), publicRuleFor(o)); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}

	image, refresh := imageConfig(o.image)
	return poolStopped(pool.Run(kill, pool.Config{
		Slots:        o.slots,
		Image:        image,
		RefreshImage: refresh,
		Label:        o.label,
		Sizes:        o.sizes,
		Repo:         displayRepo(t.repo),
		Identity:     t.id,
		GitHub:       gh,
		Backend:      t.backend,
		Plan:         plan.Plan,
		Sandboxes:    t.sandboxes,
		LogDir:       logDir,
		StateDir:     t.stateDir,
		Lock:         lock,
		Out:          cmd.OutOrStdout(),
		Err:          errOut,
		Drain:        ctx.Done(),
		Cache:        o.cache,
	}))
}

// poolStopped marks an error from pool.Run as the reason the Pool stopped. A
// clean stop (nil) stays nil. Flag and preflight errors are not Pool stops and
// are never wrapped.
func poolStopped(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("Pool stopped: %w", err)
}

// target is what `up` and `cleanup` both resolve before touching GitHub or
// msb, so the two verbs always agree on the Pool ID.
type target struct {
	repo      repository.Repository
	id        identity.Pool
	backend   msbprofile.Backend
	sandboxes *microsandbox.Sandboxes
	stateDir  string
}

// resolveTarget resolves the repository, checks the host, derives the Pool ID
// and takes the Pool lock, then pins the active Backend. The lock comes first
// (Parent start order: validate flags, lock, resolve the Backend), so a second
// `up` or `cleanup` for the same Pool ID is refused before it asks msb or
// GitHub anything. The caller releases the lock.
func resolveTarget(repoFlag, label string) (target, *identity.Lock, error) {
	repo, err := resolveRepo(repoFlag)
	if err != nil {
		return target{}, nil, err
	}
	if err := checkHost(repo); err != nil {
		return target{}, nil, err
	}
	dir, err := identity.DefaultDir()
	if err != nil {
		return target{}, nil, fmt.Errorf("locating config dir: %w", err)
	}
	installID, err := identity.LoadOrCreateInstallID(dir)
	if err != nil {
		return target{}, nil, fmt.Errorf("reading install ID: %w", err)
	}
	id := identity.NewPool(installID, repo.Host+"/"+repo.Owner+"/"+repo.Name, label)
	stateDir, err := identity.StateDir()
	if err != nil {
		return target{}, nil, fmt.Errorf("locating state dir: %w", err)
	}
	lock, err := pool.AcquireLock(pool.Config{
		StateDir: stateDir, Identity: id, Repo: displayRepo(repo), Label: label,
	})
	if err != nil {
		return target{}, nil, err
	}
	t, err := pinTarget(repo, id, stateDir)
	if err != nil {
		lock.Release()
		return target{}, nil, err
	}
	return t, lock, nil
}

func pinTarget(repo repository.Repository, id identity.Pool, stateDir string) (target, error) {
	backend, err := resolveBackend()
	if err != nil {
		return target{}, err
	}
	sandboxes, err := pinBackend(backend)
	if err != nil {
		return target{}, err
	}
	return target{repo: repo, id: id, backend: backend, sandboxes: sandboxes, stateDir: stateDir}, nil
}

// resolveRepo uses -R when given; otherwise go-gh's Current, which already
// honours GH_REPO and `gh repo set-default`.
func resolveRepo(flag string) (repository.Repository, error) {
	if flag != "" {
		r, err := repository.Parse(flag)
		if err != nil {
			return repository.Repository{}, fmt.Errorf("invalid --repo %q: %w", flag, err)
		}
		return r, nil
	}
	r, err := repository.Current()
	if err != nil {
		return repository.Repository{}, fmt.Errorf("could not determine the repository (use -R OWNER/REPO): %w", err)
	}
	return r, nil
}

// displayRepo is OWNER/REPO; checkHost has already limited repo to github.com.
func displayRepo(r repository.Repository) string {
	return r.Owner + "/" + r.Name
}

// resolveLogDir is --logs when given, else the default under the user cache
// dir, made absolute so the paths in messages are usable from anywhere. The
// directory itself is created by pool.Run.
func resolveLogDir(flag string) (string, error) {
	dir := flag
	if dir == "" {
		var err error
		if dir, err = runlog.DefaultDir(); err != nil {
			return "", fmt.Errorf("locating log dir (use --logs): %w", err)
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("--logs: %w", err)
	}
	return abs, nil
}

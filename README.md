# gh runners-msb

A `gh` extension that keeps a foreground **Pool** of ephemeral GitHub Actions self-hosted **Runners** alive for one repository. Each Runner is a [microsandbox](https://github.com/superradcompany/microsandbox) (msb) microVM that takes exactly one job and is then destroyed. Runners are created on the local or the remote **Backend**.

Terms such as Pool, Slot, Runner and Backend are defined in [GLOSSARY.md](GLOSSARY.md).

- [Install](#install)
- [Requirements](#requirements)
- [Quick start](#quick-start)
- [`up` flags](#up-flags)
- [Cache (experimental)](#cache-experimental)
- [Free plan](#free-plan)
- [Runner images](#runner-images)
- [Verifying images and binaries](#verifying-images-and-binaries)
- [Security](#security)
- [Troubleshooting](#troubleshooting)

## Install

```
gh extension install arteven/gh-runners-msb
gh extension upgrade runners-msb
```

Prebuilt binaries exist for linux-amd64, linux-arm64 and darwin-arm64.

| Platform | Floor |
|---|---|
| Linux | glibc ≥ 2.34 (Ubuntu 22.04+, Debian 12+, RHEL 9+); check with `ldd --version` |
| macOS | 14 or newer, Apple silicon |

On any other platform (Intel Mac, Windows, musl Linux) `gh` itself refuses with `… unsupported for <os>-<arch>` and offers a command to open an issue. On a Linux with an older glibc the binary fails at load time with ``GLIBC_2.34' not found``.

`gh runners-msb --version` prints three lines:

```
gh runners-msb vX.Y.Z
msb SDK 0.8.2 (FFI …)
Image contract 1
```

The SDK version is also the **minimum msb version** for the local Backend.

## Requirements

### Local Backend

An existing msb install, at least the SDK version shown by `--version`. The extension never installs or upgrades msb. Without it the Pool stops with:

```
msb is not installed; install it with: curl -fsSL https://install.microsandbox.dev | sh
```

### Remote Backend

No local runtime is needed. Use either an msb remote profile, or the environment:

```
export MSB_BACKEND=remote
export MSB_API_KEY=…
export MSB_API_URL=…   # optional, default https://api.microsandbox.dev
```

Only `env:` and `inline:` API key references work; `keyring:` does not.

### Which Backend is used

The Backend is resolved once, when the Pool starts, with msb's own precedence (managed file > `MSB_BACKEND` > `MSB_PROFILE` > saved active profile > local) and then pinned. A later `msb context use` does not affect a running Pool. See [ADR-0004](docs/adr/0004-resolve-msb-profile-and-pin-context.md).

### Shared `~/.microsandbox`

The extension uses the same msb home as the msb CLI (`~/.microsandbox`, or `MSB_HOME`). `msb ls` therefore shows the Pool's Runners, and the image cache is shared.

The embedded FFI library is unpacked to `~/.microsandbox/lib/v<SDK version>/`. There is one directory per SDK version, and they are **never pruned**. Delete old ones by hand once no installed extension uses that version.

## Quick start

In a checkout of the repository (you must be an admin of it, and logged in with `gh auth login`):

```
gh runners-msb up
```

Then target the Pool from a workflow:

```yaml
jobs:
  build:
    runs-on: [self-hosted, msb-docker]
```

The repository comes from `-R [HOST/]OWNER/REPO`, else `GH_REPO`, else the current checkout (`gh repo set-default` applies). Only github.com is supported. Public repositories are refused unless you pass `--allow-public-repo`; read [Security](#security) first.

### `up` flags

| Flag | Default | Meaning |
|---|---|---|
| `-R`, `--repo` | current repository | repository as `[HOST/]OWNER/REPO` |
| `--slots` | `5` | number of Runners to keep ready |
| `--cpus` | `2` | virtual CPUs per Runner (1–255) |
| `--memory` | `4G` | memory per Runner |
| `--disk` | `5G`, `14G` with `--cache` | Writable budget per Runner, including Docker's share |
| `--docker-disk` | `2G`, `10G` with `--cache` | Docker's share of `--disk`; must be smaller than `--disk` |
| `--label` | `msb-docker` | Runner label that jobs target in `runs-on` |
| `--logs` | `<user cache dir>/gh-runners-msb/logs` | directory for Runner logs |
| `--image` | `ghcr.io/arteven/gh-runners-msb:1` | Runner image; the default is refreshed at every start, see [Runner images](#runner-images) |
| `--allow-public-repo` | off | allow a public repository |
| `--cache` | off | experimental, local Backend and private repositories only; see [Cache](#cache-experimental) |
| `--cache-min-growth` | `10M` | with `--cache`: save only after a job that added at least this much |
| `--cache-save-gap` | `30m` | with `--cache`: least time between two saves |

Sizes are an integer plus `M`, `G` or `T`, with an optional `B` or `iB`, case-insensitive and always binary: `4G` = `4GiB` = `4gb`.

### Stopping

The first Ctrl-C (or SIGTERM) starts a **Drain**: no Slot is refilled, idle Runners are removed, and busy Runners finish their jobs first (`draining: N jobs running; Ctrl-C again to cancel them`). The second cancels the running jobs. The third exits at once. A clean stop exits 0; an error prints `Pool stopped: <err>` and exits 1.

### `cleanup`

```
gh runners-msb cleanup [-R OWNER/REPO] [--label msb-docker]
```

If a Pool was killed or crashed, **Cleanup** removes the sandboxes and runner registrations it left behind. It takes only `-R` and `--label`, refuses while a Pool with that Pool ID is running, and acts only on the active Backend and on your own Pool ID. It never needs `--allow-public-repo`.

### Logs

One directory per Runner holds `host.log`, `dockerd.log` and `_diag/`. Directories are created 0700 and files 0600, and are pruned after 7 days. The default location is `~/.cache/gh-runners-msb/logs` on Linux and `~/Library/Caches/gh-runners-msb/logs` on macOS.

Runners are named `msb-gh-<pool>-<slot>-<8 hex>`.

## Cache (experimental)

`up --cache` is experimental, for the local Backend only. It may change or go away.

```
gh runners-msb up --cache
```

The Pool keeps one saved disk with what earlier jobs downloaded. Every Runner starts with its own private copy, so any number of Slots can use it. The disk is `--docker-disk` big, and everything on it counts towards that, so `--cache` raises the defaults to `--docker-disk 10G` and `--disk 14G`. If you set only one of the two, the other follows it with 4G between them. It holds:

| | Folders |
|---|---|
| Docker | images and build cache |
| Repository | the history in this repository's checkout, so that `actions/checkout` fetches only what is new; not its config, hooks and tags |
| npm, Yarn, pnpm, Corepack | `~/.npm`, `~/.cache/yarn`, `~/.yarn/berry/cache`, `~/.local/share/pnpm/store`, `~/.cache/node/corepack` |
| Bun, Deno | `~/.bun/install/cache`, `~/.bun/bin`, `~/.cache/deno` |
| NuGet | `~/.nuget/packages` |
| Go | `~/go/pkg/mod`, `~/.cache/go-build` |
| Python | `~/.cache/pip`, `~/.cache/pypoetry`, `~/.cache/pre-commit`, `~/.cache/uv`, `~/.local/share/uv/python` |
| Rust | `~/.rustup`, `~/.cargo/bin` (only rustup), `~/.cargo/registry`, `~/.cargo/git` |
| Maven, Gradle | `~/.m2/repository`, `~/.m2/wrapper`, `~/.gradle/caches`, `~/.gradle/wrapper` |
| Composer | `~/.cache/composer` |
| Test browsers | `~/.cache/ms-playwright`, `~/.cache/puppeteer`, `~/.cache/Cypress`, `~/.cache/electron` |
| apt | package lists and downloaded packages |
| Toolchains | the runner's tool folder, where `actions/setup-node`, `actions/setup-go` and similar keep theirs, and `actions/setup-dotnet` through `DOTNET_INSTALL_DIR` |

Anything else is downloaded again by every job. `node_modules` is not cached, and neither are submodules, other repositories and partial clones. The runner also downloads the code of the actions a job uses every time, about 0.5 to 2.4 MiB for each. A folder that already has files in the Runner image is used as it is and not cached. Docker's images are not cached if your image's own `daemon.json` chooses another storage driver than `overlay2`.

With `--cache`, Docker uses its classic image store, which cannot hold images for several platforms at once. `~/.cargo/bin` is on every job's `PATH`, and a job starts with a `.git` folder in its otherwise empty workspace. The cached folders are mount points: a job can empty them but not delete them, so `go clean -modcache` and `rm -rf ~/.npm` fail with "resource busy".

This was tested on Linux microVMs with the real `actions/checkout` and `setup-*` actions, but not yet with a runner registered with GitHub, and not on macOS.

`--cache` is refused on public repositories, even with `--allow-public-repo`.

A Runner's copy becomes the saved disk only when all of this holds:

- GitHub reports that its job succeeded, on the default branch of this repository, for a `push`, `schedule` or `workflow_dispatch` event.
- The job added at least `--cache-min-growth`.
- The saved disk has not changed since that Runner started, so no job erases what another one added. The cache therefore fills up over a few runs.
- The last save was at least `--cache-save-gap` ago.

After a save, idle Runners are replaced so that they get the new copy. Containers, volumes and networks are removed before a save, and processes that a job left behind and that still use the cache are stopped. What deleted files contained is erased from the disk; if that fails, nothing is saved. In rare cases traces remain: names of deleted files, and old data in space that a kept file reserved but never wrote. The cache starts over after 7 days, when `--docker-disk` or `--image` changes, or when a save would leave the disk over 80% full. If a Runner's copy cannot be made, it goes without. If a Runner fails with the cache, the next one in that Slot goes without; if that works and the cache fails again, the cache starts over.

What to watch in the output:

| Line | Tells you |
|---|---|
| `cache: v2 (…) for msb-gh-…: sparse copy of 3072 MiB in 4.1s` | how long each Runner's copy takes; `reflink` is a near-instant copy (APFS, Btrfs, XFS with reflinks) |
| `cache: saved v3 in …` | a save, with the job, event and growth behind it |
| `cache: not saved: …` | why not |
| `cache: replacing the idle runner …` | an idle Runner restarted for the new copy |

In workflows: turn off the caching of the `setup-*` actions (drop `cache: npm` from `actions/setup-node`, set `cache: false` on `actions/setup-go`), which would still download a cache from GitHub, and give `docker/setup-buildx-action` `driver: docker`, because its default builder keeps its own data in a volume that is not saved. The package managers' folders do not reach steps of jobs with `container:`.

The files are in `~/.cache/gh-runners-msb/cache/<pool>` on Linux and `~/Library/Caches/gh-runners-msb/cache/<pool>` on macOS. Delete that directory while the Pool is stopped to start over; `cleanup` leaves it alone. Read [Security](#security) before using this.

## Free plan

The msb Free plan allows 1 GiB of RAM, 1 running sandbox and 60 minutes of uptime. Use:

```
gh runners-msb up --slots 1 --cpus 1 --memory 1G
```

To save the flags, use a `gh` alias; extra arguments are appended:

```
gh alias set msb-free 'runners-msb up --slots 1 --cpus 1 --memory 1G'
gh msb-free -R OWNER/REPO
```

A Runner that hits the uptime cap is replaced, and the log says `likely the plan's uptime cap`. On the remote Backend, settings that can never fit the plan are refused at start (for example, lower `--memory`).

## Runner images

The default Runner image is `ghcr.io/arteven/gh-runners-msb:1`, rebuilt from [`image/`](image/Dockerfile) when `image/` changes or a new actions-runner is released (checked daily).

### Image contract `:1`

A Runner image must provide:

- a `runner` user, with actions-runner in `/home/runner` (`run.sh`)
- passwordless `sudo`
- `dockerd` and `docker`, with buildx
- `iptables` (legacy)
- `bash`, `mkfs.ext4` and `curl`

Check an image with:

```
image/check-contract.sh <image> [platform]
```

An image that breaks the contract fails the **Self-test**, and the error names the log directory. The easiest way to customise is to build `FROM ghcr.io/arteven/gh-runners-msb:1`, which already satisfies the contract.

### Default image vs `--image`

The default image is refreshed once per Pool start (the Self-test pulls it with `always`). An image given with `--image` is used as given, pulled only if it is missing, and never refreshed.

### Local iteration loop

Local Backend only, because `msb load` is local-only:

```
docker build -t localhost/my-runner:dev .
docker save -o my-runner.tar localhost/my-runner:dev
msb load --input my-runner.tar --tag localhost/my-runner:dev
gh runners-msb up --image localhost/my-runner:dev
```

After a rebuild, run `msb load` again and restart the Pool to pick it up.

**Why `localhost/`:** a bare `my-runner:dev` means `docker.io/library/my-runner:dev`. msb skips its cache whenever the host holds credentials for the image's registry, so with Docker Hub credentials stored it tries to pull and fails with `Not authorized`. `localhost/` names a registry host that never has stored credentials. See [ADR-0002](docs/adr/0002-publish-runner-image-from-ci.md).

### Custom images on remote

The msb cloud only pulls images, so `msb load` does not help. The image must be in a registry the cloud can reach over HTTPS.

On remote, the root disk is `--disk` plus a fixed 2G allowance for the unpacked image ([ADR-0003](docs/adr/0003-docker-data-on-a-loop-file-on-remote.md)). An image bigger than that allowance eats into the `--disk` budget, so raise `--disk`, within your plan's disk limit. On local, the image never counts against the Writable budget.

## Verifying images and binaries

The image:

```
gh attestation verify oci://ghcr.io/arteven/gh-runners-msb:1 -R arteven/gh-runners-msb
```

The binaries of a release:

```
gh release download vX.Y.Z -R arteven/gh-runners-msb
sha256sum -c SHA256SUMS            # macOS: shasum -a 256 -c SHA256SUMS
gh attestation verify gh-runners-msb-linux-amd64 -R arteven/gh-runners-msb
gh release verify vX.Y.Z -R arteven/gh-runners-msb
```

Maintainers: see [docs/releasing.md](docs/releasing.md).

## Security

**What the microVM protects.** Each job runs in its own microVM, which takes one job and is then destroyed (24 hours at most). No job sees another job's state, unless you turn on `--cache` (below). Your `gh` token never enters a microVM. The single-use JIT config enters only through stdin, and the Pool injects no secrets. The environment variables it sets for jobs are `DOCKER_HOST` and, with `--cache`, `DOTNET_INSTALL_DIR` and a longer `PATH`.

**What the network policy protects.** A Runner can reach the public internet only. Loopback, private ranges (including other Runners and your LAN), link-local addresses, the cloud metadata endpoint, the host and multicast are blocked on both Backends. DNS goes only to the gateway resolver. The Self-test proves this by failing to reach `169.254.169.254`. **Not protected:** public egress is open, so a job can send out whatever it can read.

**Jobs run as root inside their microVM.** The `runner` user has passwordless sudo and `dockerd` runs as root. Anything a job is given (workflow secrets, `GITHUB_TOKEN`) is readable by every step, as on any self-hosted runner. The microVM is the boundary, not the user.

**`--cache` passes data from default-branch jobs to every later job.** Successful `push`, `schedule` and `workflow_dispatch` jobs on the default branch can change what later jobs start with: Docker images, build cache, packages, toolchains and git objects. Every later job, pull request jobs included, can read all of it, so a private image or package from the default branch, or a secret baked into an image layer or passed as a build argument, is readable by pull request jobs. Run release and deploy jobs on a separate Pool, with its own `--label` and without `--cache`. Other jobs only change their own copy, which is thrown away. Whether a job may save is decided on the host from GitHub's API, not from what the microVM says. It cannot see what code a job ran, so do not check out and run a pull request's code in a `workflow_dispatch`, `push` or `schedule` job on the default branch. Do not combine `--cache` with fork pull requests you do not trust if the cache may hold anything private.

**On the remote Backend, your code, workflow secrets and job logs pass through and run on the msb cloud.** Trust it as you would a hosted CI provider.

**Public repositories need an opt-in.** On a public repository, a pull request from a fork could run code on your machine or account. GitHub recommends against self-hosted runners on public repositories, so `up` refuses without `--allow-public-repo`. If you opt in, require approval for fork pull request workflows in the repository settings; the tool does not check that policy. The Pool ID in Runner names is an opaque hash, so job logs do not reveal your machine or username.

**Logs are private** to your user (0700/0600), even under a looser `--logs` directory.

## Troubleshooting

| Message | Cause and fix |
|---|---|
| `This MSB_HOME has a newer or unrecognized database schema` | A newer msb migrated `~/.microsandbox` past what the extension's embedded SDK knows. Run `gh extension upgrade runners-msb`. The release notes state each release's SDK version and schema change. |
| ``GLIBC_2.34' not found`` | glibc is older than 2.34; see [Install](#install). |
| `msb is not installed` | Install msb for the local Backend; see [Requirements](#requirements). |
| `… is a public repository …` | Read [Security](#security), then pass `--allow-public-repo` if you accept the risk. |
| `you must be an admin of …` | Registering a Runner needs admin rights on the repository. |
| `another Pool for … is already running (pid N)` | Only one Pool per repository and label can run. Stop it, or use a different `--label`. |
| `self-test failed … (logs: DIR)` | The Runner image cannot start a Runner. Look in `DIR/host.log`, and check the image against the [Image contract](#image-contract-1). |
| `Not authorized` with a custom local image | Tag it under `localhost/`; see [Local iteration loop](#local-iteration-loop). |
| Quota refusal on remote | Lower `--memory`, `--cpus` or `--slots`; see [Free plan](#free-plan). |

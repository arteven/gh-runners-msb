# gh runners-msb

A `gh` extension that keeps a foreground **Pool** of ephemeral GitHub Actions self-hosted **Runners** alive for one repository. Each Runner is a [microsandbox](https://github.com/superradcompany/microsandbox) (msb) microVM that takes exactly one job and is then destroyed. Runners are created on the local or the remote **Backend**.

Terms such as Pool, Slot, Runner and Backend are defined in [GLOSSARY.md](GLOSSARY.md).

- [Install](#install)
- [Requirements](#requirements)
- [Quick start](#quick-start)
- [`up` flags](#up-flags)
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
| `--disk` | `5G` | Writable budget per Runner, including Docker's share |
| `--docker-disk` | `2G` | Docker's share of `--disk`; must be smaller than `--disk` |
| `--label` | `msb-docker` | Runner label that jobs target in `runs-on` |
| `--logs` | `<user cache dir>/gh-runners-msb/logs` | directory for Runner logs |
| `--image` | `ghcr.io/arteven/gh-runners-msb:1` | Runner image; the default is refreshed at every start, see [Runner images](#runner-images) |
| `--allow-public-repo` | off | allow a public repository |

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

**What the microVM protects.** Each job runs in its own microVM, which takes one job and is then destroyed (24 hours at most). No job sees another job's state. Your `gh` token never enters a microVM. The single-use JIT config enters only through stdin, and the Pool injects no environment variables or secrets.

**What the network policy protects.** A Runner can reach the public internet only. Loopback, private ranges (including other Runners and your LAN), link-local addresses, the cloud metadata endpoint, the host and multicast are blocked on both Backends. DNS goes only to the gateway resolver. The Self-test proves this by failing to reach `169.254.169.254`. **Not protected:** public egress is open, so a job can send out whatever it can read.

**Jobs run as root inside their microVM.** The `runner` user has passwordless sudo and `dockerd` runs as root. Anything a job is given (workflow secrets, `GITHUB_TOKEN`) is readable by every step, as on any self-hosted runner. The microVM is the boundary, not the user.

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

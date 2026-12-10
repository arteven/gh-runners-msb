# Releasing

## How to cut a release

The how-to (annotated tag, the required `Database schema:` line, verify commands) lives in the comment block at the top of [`.github/workflows/release.yml`](../.github/workflows/release.yml). It is the single source of truth; it is not repeated here.

Run the smoke checklist below on a prerelease first. A plain `gh extension install` ignores prereleases, and releases are immutable, so the smoke must happen before the final tag exists:

1. Push an annotated `vX.Y.Z-rc.N` tag (with the schema line).
2. Run the checklist with the rc installed via `--pin`.
3. If it passes, push `vX.Y.Z`. If not, fix forward with `-rc.N+1`.

## Pre-release smoke checklist

Manual, because it is the only coverage of real GitHub and of the remote Backend. Run it on **both the local and the remote Backend**. On remote, use flags that fit the plan; on Free, `--slots 1 --cpus 1 --memory 1G` (the buildx job may be tight in 1 GiB, which is acceptable here).

Use a private test repository you administer, with this workflow committed:

```yaml
on:
  workflow_dispatch:
    inputs: { sleep: { default: "0" } }
jobs:
  smoke:
    runs-on: [self-hosted, msb-docker]
    steps:
      - run: printf 'FROM alpine\nRUN echo ok\n' > Dockerfile && docker buildx build .
      - run: sleep ${{ inputs.sleep }}
```

1. **Install and version.** `gh extension remove runners-msb` if it is already installed (`gh extension upgrade` skips prereleases and pinned extensions), then `gh extension install arteven/gh-runners-msb --pin vX.Y.Z-rc.N`. `gh runners-msb --version` shows the tag, the msb SDK version and `Image contract 1`.
2. **One Slot.** `gh runners-msb up -R OWNER/PRIVATE-REPO --slots 1`.
   - Expect `self-test passed` and the banner (`Maintaining 1 slots for …`, then the Backend line).
   - One idle `msb-gh-…` Runner shows in Settings → Runners.
3. **buildx job.** Dispatch the workflow with `sleep=0`. Expect a green job, then `runner finished; replacing VM` in the Pool output. The Runner's log directory holds `host.log`, `dockerd.log` and `_diag/`.
4. **Drain waits.** Dispatch with `sleep=180`. While the job runs, press Ctrl-C **once**.
   - Expect `draining: 1 jobs running; Ctrl-C again to cancel them`.
   - The job finishes **green, not cancelled**. The Pool then exits 0 (`echo $?`), and both Settings → Runners and `msb ls` are empty.
   - **The first run of this step answers the open risk in #23:** whether deleting a busy JIT runner returns 422. If the job is cancelled or lost, the Drain is broken: open a bug and do not ship. Record the first result on #23.
5. **`cleanup`.** Start the Pool again and wait for the idle Runner. Run `pkill -9 -x gh-runners-msb` to leave leftovers (kill the extension process itself, not the `gh` wrapper: the child would survive and keep holding the Pool lock, and `cleanup` would refuse) (deterministic, unlike racing a third Ctrl-C). Then:
   ```
   gh runners-msb cleanup -R OWNER/PRIVATE-REPO
   ```
   Expect `cleaned Pool <id> (… / label msb-docker) on <backend>: 1 sandboxes destroyed, 1 registrations deleted`. A second run prints `nothing to clean`.
6. **Remote pulls `always` (remote Backend only).** The Self-test asks for pull policy `always` on the default image; the client sends it, but nothing so far shows the msb cloud server acts on it. This step answers the open assumption in #23 and #34.
   - Note the digest behind `:1`: `docker buildx imagetools inspect ghcr.io/arteven/gh-runners-msb:1`.
   - Republish `:1` with a new digest (run the `image` workflow with *Run workflow* on `master` after a change under `image/`), then start a Pool again: `gh runners-msb up -R OWNER/PRIVATE-REPO --slots 1`.
   - In the Self-test's `host.log`, expect `self-test: starting (image …, pull policy always)`. Then check which digest msb reports for the Self-test sandbox (its dashboard or `msb` output). It must be the new one. A server that kept the cached older digest does not honour `always`.
   - **Record the result as a comment on #34.** If remote does not honour `always`, do not ship v1.0.0 as is: resolve `:1` to a digest at Pool start and create the Runners from that digest.

## Maintainer notes

- GitHub disables scheduled workflows after 60 days without repository activity. That would silently stop the daily Runner image rebuild. Re-enable the workflow in the Actions tab.
- The Image contract and the extension release are coupled ([ADR-0002](adr/0002-publish-runner-image-from-ci.md)): a new contract major needs a major extension release (a minor one before 1.0).

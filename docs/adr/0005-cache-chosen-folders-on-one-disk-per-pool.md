# The Cache is chosen folders on one disk per Pool, copied for every Runner

Every Runner starts from the plain Runner image, so each job downloads its Docker images, packages, toolchains and repository again. With `up --cache` (experimental, local Backend only) a Pool keeps one saved ext4 disk on the host. Each Runner gets a private copy of it, and the guest script mounts it over a fixed list of download folders; the repository's `.git` is copied from it and back. After a Trusted job that added enough, the Runner's copy replaces the saved disk. Workflows need no change.

On real microVMs the second run of a large test job downloaded 0.22 MiB instead of 1,635 MiB (issue #62).

## Considered Options

- **Snapshot the whole Runner and boot the next ones from it.** It needs no list of folders, and msb can do it. Rejected: everything a job leaves behind would reach later jobs, including files with credentials; a snapshot must be compacted or each save makes the next start slower; and the Runner image could not be updated without throwing it away.
- **A shared volume mounted in all Runners.** Rejected: one Runner at a time could use it safely, and a pull request job could change what others start from.
- **An option in the workflow, like the vendors' sticky disks.** Rejected: every workflow would have to change, and a second Pool with its own label already separates jobs that must not share.

## Consequences

- A folder that is not on the list is downloaded every time. The list in `internal/guest/prelude.sh` holds only download folders, never one that also keeps settings or credentials, because every job of the Pool can read the Cache.
- That is also why `--cache` is refused on public repositories, with or without `--allow-public-repo`, and why release and deploy jobs belong in a Pool without it.
- Of a checkout only this repository's objects and refs are kept. Its config, hooks and submodules can hold the job's token.
- The host asks GitHub whether a job was a Trusted job; nothing the guest says counts.
- When several Runners finish, the first save wins and the others are dropped. The Cache fills up over a few runs instead of merging disks.
- It starts over after 7 days, or when over 80% full, so old packages do not pile up for ever.
- A copy costs the time to copy the used part of the disk, unless the host's file system has copy-on-write copies.
- That `actions/checkout` keeps an existing `.git` is how its current version behaves, not something it promises. If that changes, jobs fetch the repository again.

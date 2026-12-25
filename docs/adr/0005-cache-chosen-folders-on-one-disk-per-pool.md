# The Cache is chosen folders on one disk per Pool, copied for every Runner

Every Runner starts from the plain Runner image, so each job downloads its Docker images, packages, toolchains and repository again. With `up --cache` (experimental, local Backend only) a Pool keeps one saved ext4 disk on the host. Each Runner gets a private copy of it, and the guest script mounts it over a fixed list of download folders; the repository's `.git` is copied from it and back. After a Trusted job that added enough, the Runner's copy replaces the saved disk. Workflows opt into nothing, though those that already use another cache should turn it off (see the README).

This changes ADR-0003 for the local Backend when `--cache` is on: `/var/lib/docker` is then a folder on the copy instead of an owned disk, and `--docker-disk` is the size of that copy, with packages and history on it too. Without `--cache`, and on the remote Backend, ADR-0003 stands.

On real microVMs the second run of a large test job downloaded 0.22 MiB instead of 1,635 MiB (issue #62), not counting the code of the actions, which the runner downloads for every job.

## Considered Options

- **Snapshot the whole Runner and boot the next ones from it.** It needs no list of folders, and msb can do it. Rejected: everything a job leaves behind would reach later jobs, including files with credentials; a snapshot must be compacted or each save makes the next start slower; and the Runner image could not be updated without throwing it away.
- **A shared volume mounted in all Runners.** Rejected: one Runner at a time could use it safely, and a pull request job could change what others start from.
- **An option in the workflow, like the vendors' sticky disks.** Rejected: every workflow would have to change, and a second Pool with its own label already separates jobs that must not share.

## Consequences

- A folder that is not on the list is downloaded every time. The list in `internal/guest/prelude.sh` holds folders for downloads, toolchains and build caches, never one that also keeps credentials, because every job of the Pool can read the Cache. Settings and installed environments inside them are removed before a save.
- That is also why `--cache` is refused on public repositories, with or without `--allow-public-repo`, and why release and deploy jobs belong in a Pool without it.
- Of a checkout only this repository's objects and the branches of `origin` are kept. Its config, hooks and submodules can hold the job's token, and leftover tags would be in the way of a job that makes them.
- Jobs are root and can read the raw disk, so deleting a file does not hide it. Of Docker's data only images, layers and build cache are kept; everything else is deleted. The host then punches holes for all free blocks of the image, because msb's disks do not support `fstrim` in the microVM. If either fails, the disk is not saved. Two things can remain: names of deleted files in the filesystem's own records, and old data in blocks that a kept file reserved but never wrote.
- A clean unmount does not show that this cleanup worked: a microVM that shuts down unmounts its disks by itself. The Runner's script therefore says when the disk is ready, and without that nothing is saved.
- Docker runs with its classic image store when `--cache` is on. The newer containerd store keeps images in the same database as the environment of every container that ran, and removing a container does not erase it there.
- A Cache belongs to one `--image` value, because user IDs and toolchains may not fit another image. A new build under the same tag keeps the Cache: builds come out often, and the Image contract they share fixes the user.
- The host asks GitHub whether a job was a Trusted job; nothing the guest says counts.
- When several Runners finish, the first save wins and the others are dropped. The Cache fills up over a few runs instead of merging disks.
- It starts over after 7 days, or when over 80% full, so old packages do not pile up for ever.
- A copy costs the time to copy the used part of the disk, unless the host's file system has copy-on-write copies.
- We assume that `actions/checkout` keeps an existing `.git`. v7 does so in the tests on microVMs, but it is not promised, and it was not tried with a runner registered with GitHub. If it stops, jobs fetch the repository again.

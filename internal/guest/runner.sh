# cache_stop_users stops the processes a job left behind that still use the cache
# disk, such as a Gradle daemon: they would keep it from being unmounted.
cache_stop_users() {
  local m p any=(-false)
  for m in "$cache_dir" "${cache_mounts[@]}"; do any+=(-o -lname "$m" -o -lname "$m/*"); done
  for p in $(sudo find /proc/[0-9]*/{cwd,root,exe,fd,map_files} -maxdepth 1 -type l \( "${any[@]}" \) 2>/dev/null | cut -d/ -f3 | sort -u); do
    [ "$p" = 1 ] || [ "$p" = $$ ] || ! sudo kill -9 "$p" 2>/dev/null || echo "cache: stopped process $p, which the job left behind"
  done
}
# cache_git_save keeps the history of this repository's checkout for
# cache_git_restore: objects, the branches of origin and the current commit. Its
# config, hooks and logs can hold the job's token, and so can those of
# submodules; tags a job made would be in the way of making them again; other
# repositories may not be readable to every job of this Pool. All that is left out.
cache_git_save() {
  local src name url head new="$cache_dir/git.new" to
  command -v git >/dev/null || return 0
  for src in /home/runner/_work/*/*/.git; do
    name=$(basename "$(dirname "$src")")
    [ -d "$src/objects" ] && [ "$src" = "/home/runner/_work/$name/$name/.git" ] || continue
    url=$(git config --file "$src/config" --get remote.origin.url) || continue
    case "${url,,}" in
      "https://github.com/${cache_repo,,}" | "https://github.com/${cache_repo,,}.git" | "git@github.com:${cache_repo,,}.git") ;;
      *) continue ;;
    esac
    # Not complete by itself (a partial clone, or one that borrows objects), or
    # in a format that the config below does not name.
    ! git config --file "$src/config" --get-regexp '^(extensions\.(partialclone|objectformat|refstorage)|remote\..*\.promisor)$' >/dev/null || continue
    ! compgen -G "$src/objects/pack/*.promisor" >/dev/null && [ ! -e "$src/objects/info/alternates" ] || continue
    to="$new/$name"
    sudo rm -rf "$new" && sudo mkdir -p "$to" && sudo chown -R runner: "$new" "$src" || return
    head=$(git --git-dir="$src" rev-parse --verify --quiet 'HEAD^{commit}') || continue
    if mkdir "$to/refs" && cp -a "$src/objects" "$to/objects" && echo "$head" >"$to/HEAD" &&
      { echo '# pack-refs with: sorted'
        git --git-dir="$src" for-each-ref --format='%(if)%(symref)%(then)%(else)%(objectname) %(refname)%(end)' refs/remotes/origin | sed '/^$/d'; } >"$to/packed-refs" &&
      { [ ! -e "$src/shallow" ] || cp "$src/shallow" "$to/shallow"; } &&
      { [ ! -e "$src/lfs/objects" ] || { mkdir "$to/lfs" && cp -a "$src/lfs/objects" "$to/lfs/objects"; }; } &&
      git config --file "$to/config" core.repositoryformatversion 0 &&
      git config --file "$to/config" core.bare false &&
      git config --file "$to/config" remote.origin.url "$url" &&
      git config --file "$to/config" remote.origin.fetch '+refs/heads/*:refs/remotes/origin/*'; then
      sudo rm -rf "$cache_dir/git" && sudo mv "$new" "$cache_dir/git"
    else
      echo 'cache: could not keep .git'; sudo rm -rf "$new"
    fi
    return
  done
}
# cache_finish leaves the cache disk consistent and free of service data once
# the job is over. The host saves a disk only after the last line here, so a
# failure only costs the save. Whatever could leave a secret in a file on the disk
# must return before that; the host erases what deleted files left behind.
cache_finish() {
  local i ids m n driver docker_dir="$cache_dir/docker" keep=() rustup=/home/runner/.cargo/bin/rustup
  echo 'cache: job over; preparing the disk' # guest.JobOver
  ids=$(docker ps -aq) && [ -z "$ids" ] || docker rm -f -v $ids >/dev/null
  # What a container wrote is on the disk until the container is gone.
  if ! ids=$(docker ps -aq) || [ -n "$ids" ]; then echo 'cache: could not remove the containers'; return; fi
  docker volume prune -af >/dev/null
  docker network prune -f >/dev/null
  driver=$(docker info -f '{{.Driver}}')
  sudo kill "$daemon_pid"
  for ((i=0; i<60; i++)); do [ -d "/proc/$daemon_pid" ] || break; sleep 1; done
  if [ -d "/proc/$daemon_pid" ]; then echo 'cache: dockerd did not stop'; return; fi
  daemon_pid=''
  # Of Docker's data keep the images and the build cache (which needs engine-id),
  # and nothing about containers, volumes, networks or whatever else there is.
  # With another storage driver, which only an image's own daemon.json sets, those
  # folders are incomplete without the rest, so nothing is kept.
  if [ "$driver" = overlay2 ]; then keep=(! -name image ! -name overlay2 ! -name buildkit ! -name engine-id); fi
  if ! sudo find "$docker_dir" -mindepth 1 -maxdepth 1 "${keep[@]}" -exec rm -rf --one-file-system {} +; then
    echo 'cache: could not remove what containers left'; return
  fi
  # A process the job left behind can have made a container since the check above.
  if [ -n "$(sudo find "$docker_dir/image/overlay2/layerdb/mounts" -mindepth 1 2>/dev/null)" ]; then
    echo 'cache: a container was made during the cleanup'; return
  fi
  cache_stop_users
  cache_git_save
  # Tools a job installed itself would be in the way of installing them again:
  # keep only rustup with its links to itself, and Bun.
  if [ -e "$rustup" ]; then sudo find -L /home/runner/.cargo/bin -mindepth 1 -maxdepth 1 ! -samefile "$rustup" -exec rm -rf {} +
  else sudo find /home/runner/.cargo/bin -mindepth 1 -delete; fi
  sudo find /home/runner/.bun/bin -mindepth 1 ! -name bun ! -name bunx -delete
  # Not downloads: the default toolchain a job chose, and installed environments.
  # npm's logs can hold what a job typed.
  if ! sudo rm -rf /home/runner/.rustup/settings.toml /home/runner/.cache/pypoetry/virtualenvs /home/runner/.npm/_logs; then
    echo 'cache: could not remove settings and logs'; return
  fi
  # What a job downloaded with sudo would be unusable to runner in later jobs.
  sudo find "$cache_dir/home" ! -user runner -exec chown -h runner: {} +
  echo "cache: at end: $(df -h --output=used,size "$cache_dir" | tail -n 1 | xargs) (used, size)"
  sync
  cache_mounts=("$cache_dir" "${cache_mounts[@]}")
  for ((n=${#cache_mounts[@]}-1; n>=0; n--)); do
    m=${cache_mounts[n]}
    for ((i=0; i<10; i++)); do sudo umount -R "$m" 2>/dev/null && break; cache_stop_users; sleep 1; done
    if ((i == 10)); then echo "cache: could not unmount $m"; sudo umount -R "$m"; return; fi
  done
  echo 'cache: disk ready' # guest.DiskReady
}
# The JIT config arrives on stdin only. It is never echoed, never in argv of
# the host->VM exec, and unset as soon as run.sh has it.
IFS= read -r config
if ! docker_ready; then cat /tmp/dockerd.log; exit 1; fi
echo 'Docker ready; starting GitHub listener'
./run.sh --jitconfig "$config" &
runner_pid=$!
unset config
# Whichever exits first ends this VM's lifecycle; the host replaces the VM.
set +e
wait -n "$daemon_pid" "$runner_pid"
status=$?
set -e
if kill -0 "$runner_pid" 2>/dev/null; then
  echo 'Docker daemon stopped while runner was active'
  cat /tmp/dockerd.log
  exit 1
fi
# `|| true` also turns `set -e` off inside, so a failing cleanup command neither
# stops the rest nor changes the Runner's exit status.
[ -z "$cache_dir" ] || cache_finish || true
exit "$status"

# cache_stop_users stops the processes a job left behind that still use the cache
# disk, such as a Gradle daemon: they would keep it from being unmounted.
cache_stop_users() {
  local m p any=(-false)
  for m in "$cache_dir" "${cache_mounts[@]}"; do any+=(-o -lname "$m" -o -lname "$m/*"); done
  for p in $(sudo find /proc/[0-9]*/{cwd,root,exe,fd,map_files} -maxdepth 1 -type l \( "${any[@]}" \) 2>/dev/null | cut -d/ -f3 | sort -u); do
    [ "$p" = 1 ] || [ "$p" = $$ ] || ! sudo kill -9 "$p" 2>/dev/null || echo "cache: stopped process $p, which the job left behind"
  done
}
# cache_git_save keeps the .git folder of this repository's checkout for
# cache_git_restore: objects and refs only. Its config, hooks and logs can hold
# the job's token, and so can those of submodules; other repositories may not be
# readable to every job of this Pool. So all of that is left out.
cache_git_save() {
  local src name url f new="$cache_dir/git.new"
  command -v git >/dev/null || return 0
  for src in /home/runner/_work/*/*/.git; do
    name=$(basename "$(dirname "$src")")
    [ -d "$src/objects" ] && [ "$src" = "/home/runner/_work/$name/$name/.git" ] || continue
    url=$(git config --file "$src/config" --get remote.origin.url) || continue
    case "${url,,}" in
      "https://github.com/${cache_repo,,}" | "https://github.com/${cache_repo,,}.git" | "git@github.com:${cache_repo,,}.git") ;;
      *) continue ;;
    esac
    # Not complete by itself: a partial clone, or one that borrows objects.
    ! git config --file "$src/config" --get-regexp '^extensions\.(partialclone|objectformat)$' >/dev/null || continue
    [ ! -e "$src/objects/info/alternates" ] || continue
    sudo rm -rf "$new" && sudo mkdir -p "$new/$name" && sudo chown -R runner: "$new" "$src" || return
    for f in HEAD packed-refs shallow objects refs lfs/objects; do
      [ ! -e "$src/$f" ] || { mkdir -p "$(dirname "$new/$name/$f")" && cp -a "$src/$f" "$new/$name/$f"; } ||
        { echo 'cache: could not keep .git'; sudo rm -rf "$new"; return; }
    done
    f="$new/$name/config"
    git config --file "$f" core.repositoryformatversion 0 && git config --file "$f" core.bare false &&
      git config --file "$f" remote.origin.url "$url" &&
      git config --file "$f" remote.origin.fetch '+refs/heads/*:refs/remotes/origin/*' &&
      sudo rm -rf "$cache_dir/git" && sudo mv "$new" "$cache_dir/git"
    return
  done
}
# cache_finish leaves the cache disk consistent and free of service data once
# the job is over. Best effort: the host checks that the disk was unmounted
# cleanly before it saves it, so a failure here only costs the save.
cache_finish() {
  local i ids m n rustup=/home/runner/.cargo/bin/rustup
  echo 'cache: job over; cleaning up' # guest.JobOver
  ids=$(docker ps -aq) && [ -z "$ids" ] || docker rm -f -v $ids >/dev/null
  docker volume prune -af >/dev/null
  docker network prune -f >/dev/null
  sudo kill "$daemon_pid"
  for ((i=0; i<60; i++)); do [ -d "/proc/$daemon_pid" ] || break; sleep 1; done
  if [ -d "/proc/$daemon_pid" ]; then echo 'cache: dockerd did not stop'; return; fi
  daemon_pid=''
  cache_stop_users
  cache_git_save
  rm -rf /home/runner/.npm/_logs
  # Tools a job installed itself would be in the way of installing them again:
  # keep only rustup with its links to itself, and Bun.
  if [ -e "$rustup" ]; then sudo find -L /home/runner/.cargo/bin -mindepth 1 -maxdepth 1 ! -samefile "$rustup" -exec rm -rf {} +
  else sudo find /home/runner/.cargo/bin -mindepth 1 -delete; fi
  sudo find /home/runner/.bun/bin -mindepth 1 ! -name bun ! -name bunx -delete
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
  echo 'cache: disk unmounted'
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

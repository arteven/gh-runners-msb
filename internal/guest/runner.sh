# cache_finish leaves the cache disk consistent and free of service data once
# the job is over. Best effort: the host checks that the disk was unmounted
# cleanly before it saves it, so a failure here only costs the save.
cache_finish() {
  local i ids m n
  ids=$(docker ps -aq) && [ -z "$ids" ] || docker rm -f -v $ids >/dev/null
  docker volume prune -af >/dev/null
  docker network prune -f >/dev/null
  sudo kill "$daemon_pid"
  for ((i=0; i<60; i++)); do [ -d "/proc/$daemon_pid" ] || break; sleep 1; done
  if [ -d "/proc/$daemon_pid" ]; then echo 'cache: dockerd did not stop'; return; fi
  daemon_pid=''
  rm -rf /home/runner/.npm/_logs
  # What a job downloaded with sudo would be unusable to runner in later jobs.
  sudo find "$cache_dir/home" ! -user runner -exec chown -h runner: {} +
  echo "cache: at end: $(df -h --output=used,size "$cache_dir" | tail -n 1 | xargs) (used, size)"
  sync
  cache_mounts=("$cache_dir" "${cache_mounts[@]}")
  for ((n=${#cache_mounts[@]}-1; n>=0; n--)); do
    m=${cache_mounts[n]}
    for ((i=0; i<10; i++)); do sudo umount -R "$m" 2>/dev/null && break; sleep 1; done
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

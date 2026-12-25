set -euo pipefail
# Shared by the Runner and the Self-test, so the Self-test exercises exactly
# the Docker start-up a Runner uses.
# $1 is the size in MiB of a loop-mounted ext4 file for /var/lib/docker, set on
# the remote Backend (ADR-0003); 0 (local) skips it: local mounts an owned disk volume instead.
docker_loop_mib="${1:-0}"
if [ "$docker_loop_mib" -gt 0 ]; then
  if ! { sudo truncate -s "${docker_loop_mib}M" /var/lib/docker.ext4 &&
         sudo mkfs.ext4 -q -F /var/lib/docker.ext4 &&
         sudo mkdir -p /var/lib/docker &&
         sudo mount -o loop /var/lib/docker.ext4 /var/lib/docker; }; then
    echo 'docker storage: could not loop-mount /var/lib/docker'; exit 1
  fi
  echo "docker storage: ${docker_loop_mib} MiB loop-mounted ext4 at /var/lib/docker"
fi
# $2 is where the PROTOTYPE cache disk (up --cache) is mounted; empty or unset
# without it. Docker's data and npm's cache then live on that disk.
cache_dir="${2:-}"
if [ -n "$cache_dir" ]; then
  if ! { sudo mkdir -p "$cache_dir/docker" "$cache_dir/npm" /var/lib/docker /home/runner/.npm &&
         sudo chown runner: "$cache_dir/npm" /home/runner/.npm &&
         sudo mount --bind "$cache_dir/docker" /var/lib/docker &&
         sudo mount --bind "$cache_dir/npm" /home/runner/.npm; }; then
    echo 'cache: could not bind-mount the cache disk'; exit 1
  fi
  echo "cache: at start: $(df -h --output=used,size "$cache_dir" | tail -n 1 | xargs) (used, size)"
fi
export DOCKER_HOST=unix:///var/run/docker.sock
sudo dockerd --host="$DOCKER_HOST" --group=docker >/tmp/dockerd.log 2>&1 &
daemon_pid=$!
runner_pid=''
cleanup() {
  [ -z "$runner_pid" ] || kill "$runner_pid" 2>/dev/null || true
  [ -z "$daemon_pid" ] || sudo kill "$daemon_pid" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# docker_ready waits up to 90 s for the daemon; it fails early if dockerd died.
docker_ready() {
  local i
  for ((i=0; i<90; i++)); do
    if docker info >/dev/null 2>&1; then return 0; fi
    if ! kill -0 "$daemon_pid" 2>/dev/null; then return 1; fi
    sleep 1
  done
  return 1
}

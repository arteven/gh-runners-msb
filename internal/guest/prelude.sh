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
# without it. Docker's data and the folders below then live on that disk.
cache_dir="${2:-}"
# Folders under /home/runner that package managers download into. Only download
# caches: never a folder that also holds settings or credentials (~/.docker,
# ~/.m2, ~/.cargo, ~/.nuget), because every later job can read the cache. What
# is missing here is just downloaded again.
cache_home=(
  .npm
  .cache/yarn .yarn/berry/cache  # Yarn 1; Yarn 2 and later
  .local/share/pnpm/store
  .bun/install/cache
  .nuget/packages
  go/pkg/mod
  .cache/pip .cache/uv
  .cargo/registry .cargo/git
  .m2/repository
  .gradle/caches .gradle/wrapper
  _work/_tool                    # what setup-node, setup-go and so on download
)
cache_mounts=() # what is mounted, in order; cache_finish unmounts it
# cache_bind mounts folder $1 of the cache disk at $2. Both must exist.
cache_bind() { sudo mount --bind "$cache_dir/$1" "$2" && cache_mounts+=("$2"); }
cache_mount() {
  local d
  sudo mkdir -p "$cache_dir/docker" /var/lib/docker && cache_bind docker /var/lib/docker || return 1
  for d in "${cache_home[@]}"; do
    # The mount point is made as runner, so that its parents are not root's.
    mkdir -p "/home/runner/$d" && sudo mkdir -p "$cache_dir/home/$d" &&
      sudo chown runner: "$cache_dir/home/$d" && cache_bind "home/$d" "/home/runner/$d" || return 1
  done
  # An image need not have apt.
  command -v apt-get >/dev/null || return 0
  for d in cache/apt/archives lib/apt/lists; do
    sudo mkdir -p "$cache_dir/$d/partial" "/var/$d" && cache_bind "$d" "/var/$d" || return 1
    # As apt makes it; the image's _apt user may have another ID than last time.
    sudo chown _apt:root "$cache_dir/$d/partial" && sudo chmod 700 "$cache_dir/$d/partial" || return 1
  done
  # Docker's Ubuntu and Debian images tell apt to delete what it downloaded.
  sudo rm -f /etc/apt/apt.conf.d/docker-clean &&
    sudo bash -c 'printf "%s \"true\";\n" APT::Keep-Downloaded-Packages Binary::apt::APT::Keep-Downloaded-Packages >/etc/apt/apt.conf.d/99gh-runners-msb'
}
if [ -n "$cache_dir" ]; then
  if ! cache_mount; then echo 'cache: could not bind-mount the cache disk'; exit 1; fi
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

set -euo pipefail
# Shared by the Runner and the Self-test, so the Self-test exercises exactly
# the Docker start-up a Runner uses (without --cache).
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
# $2 is where the Cache disk (up --cache) is mounted; empty or unset
# without it. Docker's data and the folders below then live on that disk.
cache_dir="${2:-}"
# Folders under /home/runner that package managers download into. Only download
# caches and toolchains: never a folder that also holds settings or credentials
# (~/.docker, ~/.m2, ~/.cargo, ~/.nuget, ~/.dotnet), because every later job can
# read the cache. What is missing here is just downloaded again.
cache_home=(
  .npm
  .cache/yarn .yarn/berry/cache  # Yarn 1; Yarn 2 and later
  .cache/node/corepack
  .local/share/pnpm/store
  .bun/install/cache .bun/bin
  .cache/deno
  .nuget/packages
  go/pkg/mod .cache/go-build
  .cache/pip .cache/pypoetry .cache/pre-commit
  .cache/uv .local/share/uv/python
  .rustup .cargo/bin .cargo/registry .cargo/git
  .m2/repository .m2/wrapper
  .gradle/caches .gradle/wrapper
  .cache/composer
  .cache/ms-playwright .cache/puppeteer .cache/Cypress .cache/electron
  _work/_tool                    # what setup-node, setup-go and so on download
)
docker_args=()
cache_mounts=() # what is mounted, in order; cache_finish unmounts it
# cache_bind mounts folder $1 of the cache disk at $2. Both must exist.
cache_bind() { sudo mount --bind "$cache_dir/$1" "$2" && cache_mounts+=("$2"); }
# $3 is OWNER/REPO, for its .git folder (cache_git_restore).
cache_repo="${3:-}"
# cache_git_restore puts the .git folder that cache_git_save kept where
# actions/checkout looks, so that it fetches only what is new. A copy, not a
# mount: checkout must be able to delete it. Best effort.
cache_git_restore() {
  local d ws
  for d in "$cache_dir"/git/*/; do
    [ -d "$d/objects" ] || continue
    ws=/home/runner/_work/$(basename "$d"); ws=$ws/$(basename "$d")
    mkdir -p "$ws" && cp -a "$d" "$ws/.git" || { echo 'cache: could not restore .git'; rm -rf "$ws/.git"; }
  done
}
cache_mount() {
  local d
  sudo mkdir -p "$cache_dir/docker" /var/lib/docker && cache_bind docker /var/lib/docker || return 1
  # Docker's newer image store keeps images in one database with the environment
  # of every container that ever ran, secrets included. The classic store keeps
  # them apart, so that cache_finish can keep only the images. A daemon.json that
  # sets features itself is left alone: dockerd refuses both.
  if dockerd --help 2>/dev/null | grep -- '--feature ' >/dev/null && ! sudo grep -qs '"features"' /etc/docker/daemon.json; then
    docker_args+=(--feature containerd-snapshotter=false)
  fi
  for d in "${cache_home[@]}"; do
    # The mount point is made as runner, so that its parents are not root's.
    if ! mkdir -p "/home/runner/$d" || [ -n "$(ls -A "/home/runner/$d")" ]; then
      echo "cache: ~/$d is not cached: the Runner image has its own"; continue
    fi
    sudo mkdir -p "$cache_dir/home/$d" && sudo chown runner: "$cache_dir/home/$d" &&
      cache_bind "home/$d" "/home/runner/$d" || return 1
  done
  cache_git_restore
  # Every job sees these two. setup-dotnet installs outside the home folder by
  # default, and the actions that set up Rust skip rustup only if it is on PATH.
  export DOTNET_INSTALL_DIR=/home/runner/_work/_tool/dotnet
  export PATH="$PATH:/home/runner/.cargo/bin"
  # An image need not have apt.
  command -v apt-get >/dev/null || return 0
  for d in cache/apt/archives lib/apt/lists; do
    if [ -n "$(sudo find "/var/$d" -type f ! -name lock -print -quit 2>/dev/null)" ]; then
      echo "cache: /var/$d is not cached: the Runner image has its own"; continue
    fi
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
sudo dockerd --host="$DOCKER_HOST" --group=docker "${docker_args[@]}" >/tmp/dockerd.log 2>&1 &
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

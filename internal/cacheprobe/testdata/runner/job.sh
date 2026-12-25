#!/bin/bash
# PROBE for #62: the "jobs". Prints "@probe <question> <key>=<value> ..." lines,
# which the test on the host forwards. Runs as runner; see run.sh.
#   job.sh tools <n> <seconds>    every package manager, n is 1 or 2
#   job.sh gradle-daemon          leave a real Gradle daemon behind
#   job.sh rules <case> <add> [<until, unix time>]
#   job.sh noop
#   job.sh step <function>        (internal) one step, in its own process
set -euo pipefail
cache=/mnt/gh-runners-msb-cache
tc=$RUNNER_TOOL_CACHE
src=/opt/probe/project
work=/home/runner/_work/probe/probe # as actions/checkout: _work/<repo>/<repo>
logs=/home/runner/_diag             # the Pool copies it out of the VM
cd /home/runner

node_v=22.24.0 go_v=1.27.5 python_v=3.13 uv_v=0.11.32 bun_v=1.5.0 rust_v=1.90.0 maven_v=3.9.11
java_v=21.0.7 java_b=6 dotnet_v=8.0.411 yarn1_v=1.22.22 yarn4_v=4.19.0 pnpm_v=10.28.0
node_d=$tc/node/$node_v/x64 go_d=$tc/go/$go_v/x64 uv_d=$tc/uv/$uv_v/x86_64
java_d=$tc/Java_Temurin-Hotspot_jdk/$java_v-$java_b/x64
maven_d=$HOME/.m2/wrapper/dists/apache-maven-$maven_v/probe # where mvnw puts it
export DOTNET_ROOT=$HOME/.dotnet DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1 JAVA_HOME=$java_d
export COREPACK_ENABLE_DOWNLOAD_PROMPT=0 DEBIAN_FRONTEND=noninteractive
export PATH=$node_d/bin:$go_d/bin:$uv_d:$java_d/bin:$maven_d/bin:$HOME/.bun/bin:$HOME/.cargo/bin:$HOME/.dotnet:$PATH

# ---- helpers ---------------------------------------------------------------

q() { printf '"%s"' "$(tr '\n"' " '" <<<"$*" | cut -c1-300 | sed 's/ *$//')"; }
rx() { # bytes received from outside: not loopback, not docker's own interfaces
  local s=0 f i
  for f in /sys/class/net/*/statistics/rx_bytes; do
    i=${f#/sys/class/net/}; i=${i%%/*}
    case $i in lo | docker* | veth* | br-*) ;; *) s=$((s + $(<"$f"))) ;; esac
  done
  echo "$s"
}
ms() { echo $((${EPOCHREALTIME/./} / 1000)); }
sec() { printf '%d.%01d' $(($1 / 1000)) $(($1 % 1000 / 100)); }
mib() { printf '%d.%02d' $(($1 >> 20)) $((($1 & 1048575) * 100 >> 20)); }
# Bind mounts of the cache disk share its device number.
on_cache() { [ -d "$cache" ] && [ "$(stat -c %d "$1" 2>/dev/null)" = "$(stat -c %d "$cache")" ] && echo true || echo false; }
cached_dirs() { # the folders the prelude mounted, from the kernel, not a copy of its list
  local dev; dev=$(stat -c %d "$cache")
  awk '{print $5}' /proc/self/mountinfo | while read -r m; do
    if [ "$m" != "$cache" ] && [ "$(sudo stat -c %d "$m")" = "$dev" ]; then echo "$m"; fi
  done | sort -u
}
fetch() { # <file> <url>...: the first URL that works
  local out=$1 u; shift
  for u; do curl -fsSL --retry 2 --connect-timeout 15 -o "$out" "$u" && return; echo "could not fetch $u"; done
  return 1
}
fresh() { rm -rf "${work:?}/$1"; mkdir -p "$work/$1"; cd "$work/$1"; } # a clean checkout
need() { local c; for c; do command -v "$c" >/dev/null || { echo "needs $c, which an earlier step should have installed"; return 97; }; done; }

deadline=0
# run <name> <where it lands> <limit in s>: one measured step, function do_<name>.
run() {
  local name=$1 lands=$2 limit=$3 rc=0 b0 t0 cause left=$((deadline - $(date +%s)))
  if ((left < limit)); then limit=$left; fi
  if ((limit < 1)); then echo "@probe tool job=$n name=$name failed=timeout error=\"the job's time budget ran out before this step\""; return; fi
  b0=$(rx) t0=$(ms)
  timeout -k 5 "$limit" "$0" step "$name" >"$logs/$n-$name.log" 2>&1 || rc=$?
  t0=$(($(ms) - t0)) b0=$(($(rx) - b0))
  if [ "$rc" = 0 ]; then
    echo "@probe tool job=$n name=$name mib=$(mib $b0) s=$(sec $t0) lands=${lands/#$HOME/\~} on_cache=$(on_cache "$lands")"
    # A step's own findings.
    sed -n 's/^@/@probe /p' "$logs/$n-$name.log"
    return
  fi
  case $rc in 124 | 137) cause=timeout ;; 97) cause=missing-prerequisite ;; *) cause=guest-exit ;; esac
  echo "@probe tool job=$n name=$name failed=$cause status=$rc mib=$(mib $b0) s=$(sec $t0) error=$(q "$(grep -v '^ *$' "$logs/$n-$name.log" | tail -n 4)")"
  tail -n 15 "$logs/$n-$name.log" | cut -c1-300 | sed "s/^/  $name| /"
}

# ---- toolchains ------------------------------------------------------------
# <dir>.complete is how actions/tool-cache marks a finished install.

unpack_to() { # <archive> <dir> <strip>
  local tmp; tmp=$(mktemp -d -p "$RUNNER_TEMP")
  tar -xf "$1" -C "$tmp" --strip-components="$3"
  rm -rf "$2"; mkdir -p "$2"; cp -R "$tmp/." "$2"; rm -rf "$tmp" "$1"
}
do_setup-node() {
  [ -e "$node_d.complete" ] || { fetch "$RUNNER_TEMP/a" "https://nodejs.org/dist/v$node_v/node-v$node_v-linux-x64.tar.xz"
    unpack_to "$RUNNER_TEMP/a" "$node_d" 1; touch "$node_d.complete"; }
  node --version
}
do_setup-go() {
  [ -e "$go_d.complete" ] || { fetch "$RUNNER_TEMP/a" "https://go.dev/dl/go$go_v.linux-amd64.tar.gz" "https://dl.google.com/go/go$go_v.linux-amd64.tar.gz"
    unpack_to "$RUNNER_TEMP/a" "$go_d" 1; touch "$go_d.complete"; }
  go version
}
do_setup-java() {
  [ -e "$java_d.complete" ] || { fetch "$RUNNER_TEMP/a" \
      "https://api.adoptium.net/v3/binary/version/jdk-$java_v%2B$java_b/linux/x64/jdk/hotspot/normal/eclipse" \
      "https://corretto.aws/downloads/resources/$java_v.$java_b.1/amazon-corretto-$java_v.$java_b.1-linux-x64.tar.gz"
    unpack_to "$RUNNER_TEMP/a" "$java_d" 1; touch "$java_d.complete"; }
  java -version
}
# As setup-python: version and URL from the manifest, then the package's own setup.sh.
do_setup-python() {
  if ! compgen -G "$tc/Python/$python_v.*/x64.complete" >/dev/null; then
    fetch "$RUNNER_TEMP/m.json" https://raw.githubusercontent.com/actions/python-versions/main/versions-manifest.json
    local url; url=$(jq -r --arg v "$python_v." '[.[] | select(.stable and (.version | startswith($v)))][0].files[]
      | select(.arch == "x64" and .platform == "linux" and .platform_version == "24.04") | .download_url' "$RUNNER_TEMP/m.json" | head -n 1)
    echo "python package: $url"
    fetch "$RUNNER_TEMP/a" "$url"
    unpack_to "$RUNNER_TEMP/a" "$RUNNER_TEMP/python" 0
    cd "$RUNNER_TEMP/python" && LD_LIBRARY_PATH=$PWD/lib bash ./setup.sh
  fi
  use_python; "$python" --version
}
use_python() { # sets $python: setup-python's, else the image's
  local d; d=$(compgen -G "$tc/Python/$python_v.*/x64/bin/python" | head -n 1 || true)
  python=/usr/bin/python3
  if [ -n "$d" ]; then python=$d; export LD_LIBRARY_PATH=${d%/bin/python}/lib; fi
}
do_setup-uv() { # the binary comes from its PyPI wheel, not from a GitHub release
  [ -e "$uv_d.complete" ] || {
    fetch "$RUNNER_TEMP/a.zip" "$(curl -fsSL "https://pypi.org/pypi/uv/$uv_v/json" | jq -r '[.urls[] | select(.filename | test("manylinux_2_17_x86_64"))][0].url')"
    mkdir -p "$uv_d"; unzip -q -o -j "$RUNNER_TEMP/a.zip" '*/scripts/uv*' -d "$uv_d"; chmod +x "$uv_d"/uv*; touch "$uv_d.complete"; }
  uv --version
}
do_setup-bun() { # ditto, from npm
  [ -x "$HOME/.bun/bin/bun" ] || { fetch "$RUNNER_TEMP/a" "https://registry.npmjs.org/@oven/bun-linux-x64/-/bun-linux-x64-$bun_v.tgz"
    mkdir -p "$HOME/.bun/bin"; tar -xf "$RUNNER_TEMP/a" -C "$HOME/.bun/bin" --strip-components=2 package/bin/bun; }
  bun --version
}
do_setup-rust() {
  [ -x "$HOME/.cargo/bin/cargo" ] || { fetch "$RUNNER_TEMP/rustup-init" https://static.rust-lang.org/rustup/dist/x86_64-unknown-linux-gnu/rustup-init
    chmod +x "$RUNNER_TEMP/rustup-init"
    "$RUNNER_TEMP/rustup-init" -y --no-modify-path --profile minimal --default-toolchain "$rust_v"; }
  cargo --version
}
do_setup-dotnet() {
  [ -x "$DOTNET_ROOT/dotnet" ] || { fetch "$RUNNER_TEMP/a" "https://builds.dotnet.microsoft.com/dotnet/Sdk/$dotnet_v/dotnet-sdk-$dotnet_v-linux-x64.tar.gz"
    unpack_to "$RUNNER_TEMP/a" "$DOTNET_ROOT" 0; }
  dotnet --version
}
do_corepack() { need corepack; corepack prepare "yarn@$yarn1_v" "yarn@$yarn4_v" "pnpm@$pnpm_v"; }
do_mvnw() {
  [ -x "$maven_d/bin/mvn" ] || { fetch "$RUNNER_TEMP/a" "https://repo1.maven.org/maven2/org/apache/maven/apache-maven/$maven_v/apache-maven-$maven_v-bin.tar.gz"
    unpack_to "$RUNNER_TEMP/a" "$maven_d" 1; }
  need java; mvn --version
}

# ---- package managers ------------------------------------------------------

js() { fresh "js-$1"; cp "$src/js/package.json" .; cp "$src/js/$2" "$3"; }
# A tool that hard-links from its cache cannot do so across mounts.
links() { # <tool> <its cache folder>
  local all linked
  all=$({ find node_modules .venv -type f 2>/dev/null || true; } | wc -l)
  linked=$({ find node_modules .venv -type f -links +1 2>/dev/null || true; } | wc -l)
  echo "@links tool=$1 cache=${2/#$HOME/\~} on_cache=$(on_cache "$2") files=$all hard_linked=$linked cache_mib=$(du -sm "$2" 2>/dev/null | cut -f1)"
}
do_npm() { need npm; js npm package-lock.json package-lock.json; npm ci --no-audit --no-fund; links npm "$(npm config get cache)"; }
do_yarn1() { need corepack; js yarn1 yarn1.lock yarn.lock; corepack "yarn@$yarn1_v" install --frozen-lockfile --non-interactive; links yarn1 "$(corepack "yarn@$yarn1_v" cache dir)"; }
do_yarn4() {
  need corepack; js yarn4 yarn4.lock yarn.lock; cp "$src/js/yarnrc.yml" .yarnrc.yml
  corepack "yarn@$yarn4_v" install --immutable; links yarn4 "$(corepack "yarn@$yarn4_v" config get cacheFolder)"
}
do_pnpm() { need corepack; js pnpm pnpm-lock.yaml pnpm-lock.yaml; corepack "pnpm@$pnpm_v" install --frozen-lockfile; links pnpm "$(corepack "pnpm@$pnpm_v" store path)"; }
do_bun() { need bun; js bun bun.lock bun.lock; bun install --frozen-lockfile; links bun "$(bun pm cache)"; }
do_dotnet() { need dotnet; fresh dotnet; cp "$src"/dotnet/* .; dotnet restore; }
do_go() { need go; fresh go; cp "$src"/go/* .; go mod download; }
do_pip() { use_python; fresh pip; echo "using $python"; "$python" -m venv .venv; .venv/bin/python -m pip install --disable-pip-version-check -r "$src/python/requirements.txt"; }
do_uv() {
  need uv; use_python; fresh uv; uv venv --python "$python" .venv
  uv pip install -r "$src/python/requirements.txt" 2>&1 | tee out; links uv "$(uv cache dir)"
  if grep -qi hardlink out; then echo "@links tool=uv says=$(q "$(grep -i hardlink out)")"; fi
}
do_uv-python() { need uv; uv python install "$python_v"; }
do_cargo() { need cargo; fresh cargo; cp -R "$src"/cargo/. .; cargo fetch --locked; }
do_maven() { need java mvn; fresh maven; cp -R "$src"/maven/. .; mvn -B -ntp package; }
do_gradle() { # the wrapper downloads Gradle too; the daemon stays, as by default
  need java; fresh gradle; cp -R "$src"/gradle/. .
  java -cp gradle/wrapper/gradle-wrapper.jar org.gradle.wrapper.GradleWrapperMain --console=plain assemble
}
do_docker-pull() { docker pull -q node:22-bookworm-slim; docker pull -q postgres:17-alpine; }
do_docker-build() {
  docker build --progress=plain "$src/docker" 2>&1 | tee "$RUNNER_TEMP/build"
  echo "@docker-build steps_cached=$(grep -c ' CACHED' "$RUNNER_TEMP/build" || true)"
}
do_apt() {
  echo "@apt before: debs=$(ls /var/cache/apt/archives/*.deb 2>/dev/null | wc -l) lists=$(sudo find /var/lib/apt/lists -maxdepth 1 -type f ! -name lock | wc -l)"
  { sudo apt-get update; sudo -E apt-get install -y --no-install-recommends graphviz libpq-dev; } 2>&1 | tee "$RUNNER_TEMP/apt"
  echo "@apt after: debs=$(ls /var/cache/apt/archives/*.deb 2>/dev/null | wc -l) warnings=$(grep -c '^[WE]:' "$RUNNER_TEMP/apt" || true) first=$(q "$(grep -m1 '^[WE]:' "$RUNNER_TEMP/apt" || true)") fetched=$(q "$(grep -E '^(Fetched|Need to get)' "$RUNNER_TEMP/apt" || true)")"
}
# sudo resets HOME and PATH; a workflow that wants these tools keeps both.
as_root() { sudo env "PATH=$PATH" "HOME=$HOME" "LD_LIBRARY_PATH=${LD_LIBRARY_PATH:-}" "$@"; }
do_sudo-npm() { need npm; as_root "$(command -v npm)" install -g --no-audit --no-fund cowsay@1.6.0; cowsay ok; }
do_sudo-pip() { use_python; echo "using $python"; if [ "$python" != /usr/bin/python3 ]; then as_root "$python" -m pip install --root-user-action=ignore six==1.17.0; else as_root "$python" -m venv "$tc/probe-venv"; fi; }

# ---- jobs ------------------------------------------------------------------

audit() { # what in the cached folders of the home directory is not runner's, or unreadable to it
  local d other unreadable
  cached_dirs | grep ^/home/ | while read -r d; do
    other=$(sudo find "$d" ! -user runner | wc -l)
    unreadable=$({ find "$d" ! -type l ! -readable -print 2>/dev/null || true; } | tee /tmp/unreadable | wc -l)
    if ((other + unreadable > 0)); then
      echo "@probe owner job=$n when=$1 dir=${d/#$HOME/\~} not_runners=$other unreadable=$unreadable" \
        "example=$(q "$({ sudo find "$d" ! -user runner; cat /tmp/unreadable; } | head -n 1 | sudo xargs -r stat -c '%U %a %n' || true)")"
    fi
  done
  echo "@probe owner job=$n when=$1 checked=$(cached_dirs | grep -c ^/home/) lists_partial=$(q "$(sudo stat -c '%U %a' /var/lib/apt/lists/partial /var/cache/apt/archives/partial)")"
}
snap() { # sizes on the root disk, without the project and temp folders
  { sudo du -xk --max-depth=5 --exclude="$work" --exclude="$RUNNER_TEMP" / 2>/dev/null || true; } | LC_ALL=C sort -t $'\t' -k2,2 >"/tmp/du.$1"
}
growth() { # the folders that grew most on the root disk, which is thrown away
  LC_ALL=C join -t $'\t' -1 2 -2 2 -a 2 -e 0 -o 0,1.1,2.1 /tmp/du.before /tmp/du.after |
    awk -F'\t' '$3 - $2 >= 5120 { n++; p[n] = $1; g[n] = own[n] = $3 - $2 }
      END { # a folder counts only what no listed folder inside it accounts for
        for (i = 1; i <= n; i++) { up = 0
          for (j = 1; j <= n; j++) if (j != i && index(p[i], (p[j] == "/" ? "" : p[j]) "/") == 1 && (!up || length(p[j]) > length(p[up]))) up = j
          if (up) own[up] -= g[i] }
        for (i = 1; i <= n; i++) if (own[i] >= 5120) printf "%d\t@probe missed path=%s grew_mib=%d\n", own[i], p[i], own[i] / 1024 }' |
    sort -rn | cut -f2 | head -n 25 | cat
}
holders() { # processes with a cached folder as cwd or an open file in it
  local d pids
  cached_dirs | grep ^/home/ | while read -r d; do
    pids=$(sudo find /proc/[0-9]*/cwd /proc/[0-9]*/fd /proc/[0-9]*/map_files \( -lname "$d" -o -lname "$d/*" \) 2>/dev/null | cut -d/ -f3 | sort -u | tr '\n' ' ' || true)
    [ -z "$pids" ] || echo "@probe background job=$n when=before-the-job-ends dir=${d/#$HOME/\~} held_by=$(q "$(for p in $pids; do tr '\0' ' ' 2>/dev/null <"/proc/$p/cmdline" | tail -c 70 || true; done)")"
  done
}

job_tools() {
  n=$1 deadline=$(($(date +%s) + $2))
  export n
  local d rest0 t0; rest0=$(rx) t0=$(ms)
  echo "@probe leftovers job=$n containers=$(docker ps -aq | wc -l) volumes=$(docker volume ls -q | wc -l) images=$(docker images -q | wc -l)"
  audit start
  if [ "$n" = 1 ]; then snap before; fi
  run apt /var/cache/apt/archives 150
  run docker-pull /var/lib/docker 150
  run docker-build /var/lib/docker 90
  run setup-node "$node_d" 90
  run setup-go "$go_d" 90
  run setup-python "$tc/Python" 120
  run setup-java "$java_d" 90
  run setup-uv "$uv_d" 60
  run setup-bun "$HOME/.bun/bin" 60
  run setup-rust "$HOME/.rustup" 120
  run setup-dotnet "$HOME/.dotnet" 120
  run corepack "$HOME/.cache/node/corepack" 60
  run mvnw "$maven_d" 60
  run uv-python "$HOME/.local/share/uv/python" 60
  run npm "$HOME/.npm" 120
  run yarn1 "$HOME/.cache/yarn" 120
  run yarn4 "$HOME/.yarn/berry/cache" 120
  run pnpm "$HOME/.local/share/pnpm/store" 120
  run bun "$HOME/.bun/install/cache" 90
  run dotnet "$HOME/.nuget/packages" 120
  run go "$HOME/go/pkg/mod" 90
  run pip "$HOME/.cache/pip" 120
  run uv "$HOME/.cache/uv" 90
  run cargo "$HOME/.cargo/registry" 90
  run maven "$HOME/.m2/repository" 150
  run gradle "$HOME/.gradle/caches" 180
  if [ "$n" = 1 ]; then
    run sudo-npm "$node_d/lib/node_modules" 60
    run sudo-pip "$tc" 60
    # The prelude has to remove these before the save.
    docker run -d --name probe -v probe:/data alpine:3.22 sleep 9999 >"$logs/run.log" 2>&1 || echo "@probe leftovers failed=guest-exit error=$(q "$(cat "$logs/run.log")")"
    snap after
    growth
    echo "@probe missed path=$work note=project-folders total_mib=$(sudo du -sm "$work" | cut -f1)"
  fi
  audit end
  while read -r d; do echo "@probe folder job=$n dir=${d/#$HOME/\~} mib=$(sudo du -sm "$d" | cut -f1)"; done < <(cached_dirs)
  holders
  echo "@probe tool job=$n name=TOTAL mib=$(mib $(($(rx) - rest0))) s=$(sec $(($(ms) - t0)))"
}

job_gradle-daemon() {
  n=daemon deadline=$(($(date +%s) + 120))
  export n
  # Without the ID the real runner leaves the process alone, and so does run.sh.
  unset RUNNER_TRACKING_ID
  run gradle "$HOME/.gradle/caches" 120
  holders
}

job_rules() { # reports which markers this Runner sees, then adds its own
  n=$1
  local add=$2 m d=$HOME/.npm/probe sees=''
  for m in base pr failed slot-a slot-b slot-c slot-d; do [ ! -e "$d/$m" ] || sees+="$m=$(cat "$d/$m/who" 2>&1 | head -c 40),"; done
  [ ! -e "$HOME/_work/_tool/probe-root-only" ] || sees+="root-only-readable=$([ -r "$HOME/_work/_tool/probe-root-only" ] && echo true || echo false),"
  echo "@probe rules case=$n sees=${sees:-nothing} docker_image=$(docker image inspect probe:base >/dev/null 2>&1 && echo true || echo false) at=$(date +%s)"
  if [ "$add" != - ]; then
    mkdir -p "$d/$add"; echo "$n" >"$d/$add/who"
    head -c 60M /dev/urandom >"$d/$add/data"
  fi
  case $n in
    base) # what the later Runners look for
      tar -C "$d/base" -c who | docker import - probe:base >/dev/null
      echo secret | sudo install -m 600 /dev/stdin "$HOME/_work/_tool/probe-root-only" ;;
    pull_request) echo changed-by-pull_request >"$d/base/who" ;;
    survivor) # sudo drops RUNNER_TRACKING_ID and the process is root's: the real runner leaves it
      sudo bash -c "exec >/dev/null 2>&1 <'$d/base/data'; cd '$d'; exec sleep 900" &
      sleep 1 ;;
  esac
  holders
  if [ -n "${3:-}" ]; then while (($(date +%s) < $3)); do sleep 0.2; done; fi
}

case $1 in
  tools) job_tools "$2" "$3" ;;
  gradle-daemon) job_gradle-daemon ;;
  rules) job_rules "$2" "$3" "${4:-}" ;;
  noop) ;;
  step) "do_$2" ;;
  *) echo "unknown job $1" >&2; exit 2 ;;
esac

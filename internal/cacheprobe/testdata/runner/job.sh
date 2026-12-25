#!/bin/bash
# PROBE for #62: the "jobs". Prints "@probe <question> <key>=<value> ..." lines,
# which the test on the host forwards. Runs as runner; see run.sh.
#   job.sh tools <n> <seconds> <sha> <ref>     checkout and every tool, n is 1 or 2
#   job.sh checkout <n> <mark or -> <reused true|false> <sha> <ref> [<input>=<value> ...]
#                                              actions/checkout only
#   job.sh trim <write|check> <id>             is what a job deletes gone from the disk?
#   job.sh own-files <n>                       the image has its own ~/.m2 and package lists
#   job.sh rules <case> <add>                  look for files of earlier jobs, add one
#   job.sh noop
#   job.sh step <function>                     (internal) one step, in its own process
set -euo pipefail
cache=/mnt/gh-runners-msb-cache
tc=$RUNNER_TOOL_CACHE
src=/opt/probe/project
work=/home/runner/_work/probe/probe # the tools' projects, next to the real checkout
logs=/home/runner/_diag             # the Pool copies it out of the VM
repo=$(cat /opt/probe/actions/repository)
cd /home/runner

rust_v=1.90.0 maven_v=3.9.11 yarn1_v=1.22.22 yarn4_v=4.19.0 pnpm_v=10.28.0
maven_d=$HOME/.m2/wrapper/dists/apache-maven-$maven_v/probe # where mvnw puts it
export DOTNET_CLI_TELEMETRY_OPTOUT=1 DOTNET_NOLOGO=1 COREPACK_ENABLE_DOWNLOAD_PROMPT=0 DEBIAN_FRONTEND=noninteractive
# What the runner gives every step, as far as these actions look at it.
export GITHUB_ACTIONS=true GITHUB_WORKSPACE=/home/runner/_work/${repo#*/}/${repo#*/}
export GITHUB_REPOSITORY=$repo GITHUB_REPOSITORY_OWNER=${repo%/*} GITHUB_ACTOR=${repo%/*} GITHUB_SERVER_URL=https://github.com
export GITHUB_API_URL=https://api.github.com GITHUB_GRAPHQL_URL=https://api.github.com/graphql GITHUB_WORKFLOW=probe GITHUB_JOB=probe
export GITHUB_RUN_ID=1 GITHUB_RUN_NUMBER=1 GITHUB_RUN_ATTEMPT=1 GITHUB_ACTION=probe
export RUNNER_OS=Linux RUNNER_ARCH=X64 RUNNER_NAME=probe RUNNER_ENVIRONMENT=self-hosted RUNNER_WORKSPACE=/home/runner/_work/${repo#*/}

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
fetch() { # <file> <url>
  curl -fsSL --retry 2 --connect-timeout 15 -o "$1" "$2" || { echo "could not fetch $2"; return 1; }
}
fresh() { rm -rf "${work:?}/$1"; mkdir -p "$work/$1"; cd "$work/$1"; }
need() { local c; for c; do command -v "$c" >/dev/null || { echo "needs $c, which an earlier step should have installed"; return 97; }; done; }

expect() { # <what> <got> <want>
  echo "@probe expect job=$n what=$1 got=$(q "$2") want=$(q "$3") ok=$([ "$2" = "$3" ] && echo true || echo false)"
}

deadline=0
steps=$HOME/.probe-steps # "<bytes> <step>"
# run <name> <where it lands> <limit in s>: one measured step, function do_<name>.
run() {
  local name=$1 lands=$2 limit=$3 rc=0 b0 t0 cause left=$((deadline - $(date +%s)))
  if ((left < limit)); then limit=$left; fi
  if ((limit < 1)); then echo "@probe tool job=$n name=$name failed=timeout error=\"the job's time budget ran out before this step\""; return; fi
  b0=$(rx) t0=$(ms)
  timeout -k 5 "$limit" "$0" step "$name" >"$logs/$n-$name.log" 2>&1 || rc=$?
  t0=$(($(ms) - t0)) b0=$(($(rx) - b0))
  echo "$b0 $name" >>"$steps"
  if [ "$rc" = 0 ]; then
    echo "@probe tool job=$n name=$name mib=$(mib $b0) bytes=$b0 s=$(sec $t0) lands=${lands/#$HOME/\~} on_cache=$(on_cache "$lands")"
    # A step's own findings.
    sed -n 's/^@/@probe /p' "$logs/$n-$name.log"
    return
  fi
  case $rc in 124 | 137) cause=timeout ;; 97) cause=missing-prerequisite ;; *) cause=guest-exit ;; esac
  echo "@probe tool job=$n name=$name failed=$cause status=$rc mib=$(mib $b0) s=$(sec $t0) error=$(q "$(grep -v '^ *$' "$logs/$n-$name.log" | tail -n 4)")"
  tail -n 15 "$logs/$n-$name.log" | cut -c1-300 | sed "s/^/  $name| /"
}
# total <bytes before the first step>: what the job received, and in which steps.
total() {
  local all b name k=0; all=$(($(rx) - $1))
  echo "@probe tool job=$n name=TOTAL mib=$(mib $all) in_steps_mib=$(mib "$(awk '{s += $1} END {printf "%d", s}' "$steps")") since_boot_mib=$(mib "$(rx)")"
  while read -r b name; do k=$((k + 1)); echo "@probe contributor job=$n rank=$k name=$name mib=$(mib "$b")"; done < <(sort -rn "$steps" | head -n 8)
  if [ "$n" = 2 ]; then echo "@probe expect job=2 total_mib=$(mib $all) want=\"<=10\" ok=$([ $all -le $((10 << 20)) ] && echo true || echo false)"; fi
}

# ---- real actions ----------------------------------------------------------

# action <owner/repo> [<input>=<value> ...]. "from_cache" and "downloads" are
# lines of the action's own log that say so.
action() {
  local log=$RUNNER_TEMP/action.log
  /opt/probe/action.py run "$@" 2>&1 | tee "$log"
  echo "@action name=$1 $(sed -n 's/.*, using \(\S*\), run by .*externals.\([^/]*\).*/using=\1 node=\2/p' "$log" | head -n 1)" \
    "from_cache=$(q "$(grep -iE 'found.*(cache|in )|tool-cache|already installed|using (existing|a cached)|cached version' "$log" | head -n 2)")" \
    "downloads=$(q "$(grep -iE 'download|acquir|was not found|attempting|extract' "$log" | head -n 2)")"
}
do_setup-node() { action actions/setup-node node-version=22 package-manager-cache=false; }
do_setup-go() { action actions/setup-go go-version=1.27.5 cache=false; }
do_setup-python() { action actions/setup-python python-version=3.13; }
do_setup-java() { action actions/setup-java distribution=temurin java-version=21; }
do_setup-dotnet() { action actions/setup-dotnet dotnet-version=8.0.x; }
do_setup-bun() { action oven-sh/setup-bun bun-version=1.5.0 no-cache=true; }
do_setup-uv() { action astral-sh/setup-uv version=0.11.32 enable-cache=false; }
do_post-steps() { /opt/probe/action.py post; }
# dtolnay/rust-toolchain is a composite action: these are its shell steps from
# memory, not its code.
do_rust-toolchain() {
  local log=$RUNNER_TEMP/rust.log had
  had=$(compgen -G "$HOME/.rustup/toolchains/*" | xargs -r basename -a | xargs || true)
  echo "@rust job=$n rustup_on_path=$(command -v rustup >/dev/null && echo true || echo false) settings_toml=$([ -e "$HOME/.rustup/settings.toml" ] && echo true || echo false) toolchains=$(q "$had")"
  if ! command -v rustup >/dev/null; then
    curl --proto '=https' --tlsv1.2 --retry 10 --retry-connrefused --location --silent --show-error --fail https://sh.rustup.rs | sh -s -- --default-toolchain none -y
    export PATH=$PATH:$HOME/.cargo/bin
  fi
  rustup toolchain install "$rust_v" --profile minimal --no-self-update 2>&1 | tee "$log"
  rustup default "$rust_v"
  rustc --version --verbose
  if [ "$n" = 2 ]; then expect rust_components_downloaded "$(grep -ciE 'downloading|installing component' "$log" || true)" 0 | sed 's/^@probe /@/'; fi
}

leak_check() { # <when> <path>...: is the job's token, or a sign of it, in these paths?
  local when=$1 t f forms=$HOME/.probe-forms out=''; shift
  t=$(cat "$HOME/.probe-token")
  [ -n "$t" ] || { echo "@probe leak job=$n failed=probe-broken error=\"no token to look for\""; return; }
  (umask 077; echo "$t" >"$forms.token"; printf 'x-access-token:%s' "$t" | base64 -w0 >"$forms.base64"; echo >>"$forms.base64"; echo extraheader >"$forms.extraheader"; echo includeif >"$forms.includeif")
  for f in token base64 extraheader includeif; do
    out+=" $f=$({ sudo grep -raiFl -f "$forms.$f" "$@" 2>/dev/null || true; } | wc -l)"
  done
  rm -f "$forms".*
  echo "@probe leak job=$n when=$when files_searched=$({ sudo find "$@" -type f 2>/dev/null || true; } | wc -l) files_with:$out"
}
# checkout <reused true|false> <sha> <ref> [<input>=<value> ...]: actions/checkout
# of this repository; reused is whether an earlier job's .git should be there.
checkout() {
  local d=$GITHUB_WORKSPACE/.git want=$1; shift
  if [ "$n" != 1 ]; then leak_check before-checkout "$cache/git" "$d"; fi
  before=$([ -d "$d/objects" ] && echo true || echo false)
  echo "@probe git job=$n when=before-checkout restored=$before mib=$(du -sm "$d" 2>/dev/null | cut -f1) head=$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD 2>/dev/null || echo none) shallow=$([ -e "$d/shallow" ] && echo true || echo false) tags=$(q "$(git --git-dir="$d" tag 2>/dev/null | xargs)")"
  expect git_restored "$before" "$want"
  if [ "$n" != 1 ]; then expect tags_before_checkout "$(git --git-dir="$d" tag 2>/dev/null | xargs)" ''; fi
  export before GITHUB_SHA=$1 GITHUB_REF=$2 GITHUB_EVENT_NAME=push GITHUB_EVENT_PATH=$HOME/.probe-event.json
  export GITHUB_REF_NAME=${2#refs/heads/} GITHUB_REF_TYPE=branch
  case $2 in refs/pull/*) GITHUB_EVENT_NAME=pull_request GITHUB_REF_NAME=${2#refs/pull/} ;; esac
  jq -n --arg r "$repo" --arg s "$1" --arg ref "$2" '{ref: $ref, after: $s, repository: {full_name: $r, private: false, default_branch: "main"}}' >"$GITHUB_EVENT_PATH"
  shift 2
  export checkout_inputs=$*
  mkdir -p "$GITHUB_WORKSPACE"
  run checkout "$d" 90
  # The control: in this job the token must be somewhere for the search to find.
  if [ "$n" = 1 ]; then leak_check control-while-the-job-runs "$GITHUB_WORKSPACE/.git" "$RUNNER_TEMP"; fi
}
do_checkout() {
  local log=$RUNNER_TEMP/action.log head deleted init
  # shellcheck disable=SC2086 # inputs without spaces
  action actions/checkout $checkout_inputs
  cd "$GITHUB_WORKSPACE"; head=$(git rev-parse HEAD)
  deleted=$(grep -c 'Deleting the contents' "$log" || true) init=$(grep -cE 'Initializing the repository|git init' "$log" || true)
  echo "@git job=$n when=after-checkout inputs=$(q "$checkout_inputs") ref=$GITHUB_REF deleted_contents=$deleted init=$init fetches=$(grep -cE '\[command\].*git .*fetch' "$log" || true)" \
    "head=$head dirty_files=$(git status --porcelain | wc -l) files=$(git ls-files | wc -l) files_there=$(find . -path ./.git -prune -o -type f -print | wc -l) commits=$(git rev-list --count HEAD) tags=$(git tag | wc -l)" \
    "partial=$(q "$(git config --get-regexp 'promisor|partialclone' | xargs) $(find .git/objects/pack -name '*.promisor' | wc -l) promisor packs") fsck=$(git fsck --connectivity-only >/dev/null 2>&1 && echo ok || echo bad)"
  {
    expect head "$head" "$GITHUB_SHA"
    if [ "$before" = true ]; then expect git_reused "deleted=$deleted init=$init" 'deleted=0 init=0'; fi
    case $checkout_inputs in *fetch-tags=true*)
      expect tags_as_on_github "$(git for-each-ref --format='%(objectname) %(refname)' refs/tags | md5sum)" \
        "$(git ls-remote --tags --refs origin | tr '\t' ' ' | sort -k2 | md5sum)" ;;
    esac
  } | sed 's/^@probe /@/'
}
# Tags a job makes, one with the name of a tag on GitHub, and packed and loose ones.
do_make-tags() {
  local t; cd "$GITHUB_WORKSPACE"
  t=$(git ls-remote --tags --refs origin | sed -n '1s#.*refs/tags/##p')
  git tag -f "${t:-probe-other}"; git tag probe-packed; git pack-refs --all; git tag probe-loose
  git -c user.name=probe -c user.email=probe@localhost tag -a -m probe probe-annotated
  echo "@git job=$n when=tags-made tags=$(q "$(git tag | xargs)") as_on_github=$(q "$t")"
}

# ---- other downloads -------------------------------------------------------

do_uv-python() { need uv; uv python install 3.13; }
do_corepack() { need corepack; corepack prepare "yarn@$yarn1_v" "yarn@$yarn4_v" "pnpm@$pnpm_v"; }
do_mvnw() {
  need java
  [ -x "$maven_d/bin/mvn" ] || { fetch "$RUNNER_TEMP/a" "https://repo1.maven.org/maven2/org/apache/maven/apache-maven/$maven_v/apache-maven-$maven_v-bin.tar.gz"
    mkdir -p "$maven_d"; tar -xf "$RUNNER_TEMP/a" -C "$maven_d" --strip-components=1; }
  "$maven_d/bin/mvn" --version
}
js() { fresh "js-$1"; cp "$src/js/package.json" .; cp "$src/js/$2" "$3"; }
do_npm() { need npm; js npm package-lock.json package-lock.json; npm ci --no-audit --no-fund; }
do_yarn1() { need corepack; js yarn1 yarn1.lock yarn.lock; corepack "yarn@$yarn1_v" install --frozen-lockfile --non-interactive; }
do_yarn4() { need corepack; js yarn4 yarn4.lock yarn.lock; cp "$src/js/yarnrc.yml" .yarnrc.yml; corepack "yarn@$yarn4_v" install --immutable; }
do_pnpm() { need corepack; js pnpm pnpm-lock.yaml pnpm-lock.yaml; corepack "pnpm@$pnpm_v" install --frozen-lockfile; }
do_bun() { need bun; js bun bun.lock bun.lock; bun install --frozen-lockfile; }
do_dotnet() { need dotnet; fresh dotnet; cp "$src"/dotnet/* .; dotnet restore; }
do_go() { need go; fresh go; cp "$src"/go/* .; go mod download; }
do_pip() { fresh pip; "$(command -v python || command -v python3)" -m venv .venv; .venv/bin/python -m pip install --disable-pip-version-check -r "$src/python/requirements.txt"; }
do_uv() { need uv; fresh uv; uv venv --python "$(command -v python || command -v python3)" .venv; uv pip install -r "$src/python/requirements.txt"; }
do_cargo() { need cargo; fresh cargo; cp -R "$src"/cargo/. .; cargo fetch --locked; }
do_maven() { need java; fresh maven; cp -R "$src"/maven/. .; "$maven_d/bin/mvn" -B -ntp package; }
do_gradle() { # the wrapper downloads Gradle too; the daemon stays, as by default
  need java; fresh gradle; cp -R "$src"/gradle/. .
  java -cp gradle/wrapper/gradle-wrapper.jar org.gradle.wrapper.GradleWrapperMain --console=plain assemble
}
do_docker-pull() { docker pull -q node:22-bookworm-slim; docker pull -q postgres:17-alpine; }
do_docker-build() {
  docker build --progress=plain "$src/docker" 2>&1 | tee "$RUNNER_TEMP/build"
  echo "@docker-build job=$n steps_cached=$(grep -c ' CACHED' "$RUNNER_TEMP/build" || true)"
}
do_apt() {
  { sudo apt-get update; sudo -E apt-get install -y --no-install-recommends graphviz libpq-dev; } 2>&1 | tee "$RUNNER_TEMP/apt"
  echo "@apt job=$n warnings=$(grep -c '^[WE]:' "$RUNNER_TEMP/apt" || true) first=$(q "$(grep -m1 '^[WE]:' "$RUNNER_TEMP/apt" || true)") fetched=$(q "$(grep -E '^(Fetched|Need to get)' "$RUNNER_TEMP/apt" || true)")"
}
# sudo resets HOME and PATH; a workflow that wants these tools keeps both.
as_root() { sudo env "PATH=$PATH" "HOME=$HOME" "LD_LIBRARY_PATH=${LD_LIBRARY_PATH:-}" "$@"; }
do_sudo-npm() { need npm; as_root "$(command -v npm)" install -g --no-audit --no-fund cowsay@1.6.0; cowsay ok; }
do_sudo-pip() { need python; as_root "$(command -v python)" -m pip install --root-user-action=ignore six==1.17.0; }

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
marks=$HOME/.npm/probe # files with a checksum, for later Runners to find
add_mark() { mkdir -p "$marks/$1"; head -c "$2" /dev/urandom >"$marks/$1/data"; (cd "$marks/$1"; sha256sum data >sum); }
see_marks() {
  local m sees=''
  for m in base pull_request survivor stuck drain sparse filter tags full trim; do
    [ ! -d "$marks/$m" ] || sees+="$m=$(cd "$marks/$m" && sha256sum --quiet -c sum >/dev/null 2>&1 && echo intact || echo damaged),"
  done
  [ ! -e "$tc/probe-root-only" ] || sees+="root-only-readable=$([ -r "$tc/probe-root-only" ] && echo true || echo false),"
  echo "@probe rules case=$n sees=${sees:-nothing} docker_image=$(docker image inspect probe:base >/dev/null 2>&1 && echo true || echo false)"
}
begin() { n=$1 deadline=$(($(date +%s) + $2)); export n; : >"$steps"; }

job_tools() {
  begin "$1" "$2"
  local d rest0; rest0=$(rx)
  echo "@probe leftovers job=$n containers=$(docker ps -aq | wc -l) volumes=$(docker volume ls -q | wc -l) images=$(docker images -q | wc -l)"
  audit start
  checkout "$([ "$n" = 1 ] && echo false || echo true)" "$3" "$4" fetch-depth=1
  run apt /var/cache/apt/archives 150
  run docker-pull /var/lib/docker 150
  run docker-build /var/lib/docker 90
  run setup-node "$tc/node" 90
  run setup-go "$tc/go" 90
  run setup-python "$tc/Python" 120
  run setup-java "$tc" 90
  run setup-uv "$tc/uv" 60
  run setup-bun "$HOME/.bun/bin" 60
  run rust-toolchain "$HOME/.rustup" 120
  run setup-dotnet "${DOTNET_INSTALL_DIR:-/usr/share/dotnet}" 120
  run corepack "$HOME/.cache/node/corepack" 60
  run mvnw "$HOME/.m2/wrapper" 60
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
  run sudo-npm "$tc/node" 60
  run sudo-pip "$tc/Python" 60
  run post-steps "$GITHUB_WORKSPACE" 60
  total "$rest0"
  if [ "$n" = 2 ]; then
    # rustup may ask whether the channel has changed; a toolchain is over 100 MiB.
    local b; b=$(awk '$2 == "rust-toolchain" {print $1}' "$steps")
    echo "@probe expect job=2 what=rust_bytes got=$b want=\"<=102400\" ok=$([ "$b" -le 102400 ] && echo true || echo false)"
  fi
}

job_checkout() {
  begin "$1" 150
  local rest0 mark=$2; rest0=$(rx); shift 2
  see_marks
  checkout "$@"
  if [ "$mark" = tags ]; then run make-tags "$GITHUB_WORKSPACE" 30; fi
  if [ "$mark" != - ]; then add_mark "$mark" 2M; fi # so that this job is saved
  run post-steps "$GITHUB_WORKSPACE" 60
  echo "@probe git job=$n when=job-over received_mib=$(mib $(($(rx) - rest0)))"
}

# ---- is a deleted file gone? ------------------------------------------------

trim() { sudo /opt/probe/trim.py "$@"; } # root, for the disk itself
disk() { # a node for the cache disk, whatever /dev has
  local d=/dev/probe-cache-disk mm; mm=$(findmnt -nro MAJ:MIN --mountpoint "$cache" | head -n 1)
  [ -b $d ] || sudo mknod $d b "${mm%:*}" "${mm#*:}"
  echo $d
}
scan_disk() { # <when> <what is expected of the disk itself>
  local out=$RUNNER_TEMP/scan
  trim scan "$trim_id" "$(disk)" "$cache" | tee "$out" | sed "s/^/@trim when=$1 where=/"
  expect "markers_on_the_disk_$1" "$(sed -n 's/^device .*\(deleted=.*\)/\1/p' "$out")" "$2" | sed 's/^@probe /@/'
}
do_trim-write() {
  local c=probe-trim i
  /opt/probe/trim.py write "$trim_id" "$HOME/.npm/probe-trim"
  docker pull -q alpine:3.22
  docker run -d --name $c -e "PROBE_ENV=$(trim text "$trim_id" env)" -v $c:/data alpine:3.22 sh -c 'mkfifo /pipe; cat /pipe; sleep 9999'
  # Through stdin, so that each text is only in its own place.
  trim text "$trim_id" log | docker exec -i $c sh -c 'until [ -p /pipe ]; do sleep 0.1; done; cat >/pipe'
  trim text "$trim_id" volume | docker exec -i $c sh -c 'cat >/data/v'
  trim text "$trim_id" layer | docker exec -i $c sh -c 'cat >/layer'
  for ((i=0; i<20; i++)); do ! docker logs $c 2>&1 | grep -q . || break; sleep 0.5; done
  echo "@trim when=written env=$(docker inspect $c | grep -cF "$(trim text "$trim_id" env)" || true) log=$(docker logs $c 2>&1 | grep -cF "$(trim text "$trim_id" log)" || true)" \
    "volume=$(docker exec $c cat /data/v | wc -l) layer=$(docker exec $c cat /layer | wc -l) driver=$(docker info -f '{{.Driver}}')"
  sync
  # The control: the scan finds what is there.
  scan_disk before-the-delete 'deleted=some kept=some not_found=none'
  /opt/probe/trim.py delete "$HOME/.npm/probe-trim"
}
do_trim-scan() { scan_disk next-runner 'deleted=0 kept=some not_found=env,log,volume,layer,file,small'; }
do_churn() { # adds and deletes 500 MiB, and keeps 5
  head -c 500M /dev/urandom >"$HOME/.npm/probe-churn"; sync
  rm "$HOME/.npm/probe-churn"
  add_mark trim 5M
}
# What jobs do with Docker: build, volumes, healthchecks, compose. Everything is
# left running for the prelude.
do_docker-use() {
  local i c images health='' compose=none
  images=$(docker images -q | wc -l)
  echo "@docker job=$n when=start containers=$(docker ps -aq | wc -l) volumes=$(docker volume ls -q | wc -l) images=$images" \
    "dockerd_errors=$(grep -cE 'level=(error|fatal)' /tmp/dockerd.log || true) first=$(q "$(grep -m1 -E 'level=(error|fatal)' /tmp/dockerd.log || true)")"
  # First, as in most jobs: BuildKit's key for the build depends on it.
  docker image inspect alpine:3.22 >/dev/null 2>&1 || docker pull -q alpine:3.22
  docker build --progress=plain -t probe:built "$src/docker" 2>&1 | tee "$RUNNER_TEMP/build"
  docker run --rm --network none probe:built git --version
  c=$(docker run -d -v probe-data:/data --health-cmd 'test -e /data/ok' --health-interval 1s --health-retries 30 alpine:3.22 sh -c 'sleep 2; touch /data/ok; sleep 9999')
  for ((i=0; i<30; i++)); do health=$(docker inspect -f '{{.State.Health.Status}}' "$c"); [ "$health" != healthy ] || break; sleep 1; done
  if docker compose version >/dev/null 2>&1; then
    mkdir -p "$work/compose"; cd "$work/compose"
    printf '%s\n' 'services:' '  a: {image: "alpine:3.22", command: "sh -c \"touch /d/ok; sleep 9999\"", volumes: ["d:/d"], healthcheck: {test: "test -e /d/ok", interval: 1s, retries: 20}}' \
      '  b: {image: "alpine:3.22", command: "sleep 9999", depends_on: {a: {condition: service_healthy}}}' 'volumes: {d: {}}' >compose.yaml
    docker compose up -d --wait && compose=ok || compose=failed
  fi
  echo "@docker job=$n when=used health=$health volume_from_another_container=$(docker run --rm -v probe-data:/data alpine:3.22 ls /data | xargs) compose=$compose build_steps_cached=$(grep -c ' CACHED' "$RUNNER_TEMP/build" || true) running=$(docker ps -q | wc -l)"
  {
    expect docker_health "$health" healthy
    if [ $compose != none ]; then expect docker_compose $compose ok; fi
    if [ "$n" = check ]; then expect docker_reused "images=$((images > 0)) steps_cached=$(grep -c ' CACHED' "$RUNNER_TEMP/build" || true)" 'images=1 steps_cached=1'; fi
  } | sed 's/^@probe /@/'
}
job_trim() {
  begin "$1" 200
  export trim_id=$2
  see_marks
  case $n in
    write)
      run docker-use /var/lib/docker 120
      run trim-write "$HOME/.npm" 90 ;;
    check) # before anything else writes to the disk
      run trim-scan "$cache" 60
      run docker-use /var/lib/docker 90
      run churn "$HOME/.npm" 60 ;;
  esac
}

job_own-files() {
  begin "$1" 90
  echo "@probe own-files job=$n m2=$(q "$(stat -c '%U %a' "$HOME/.m2")") kept=$(q "$(cat "$HOME/.m2/repository/own/file")") lists=$(find /var/lib/apt/lists -maxdepth 1 -type f ! -name lock | wc -l) lists_on_cache=$(on_cache /var/lib/apt/lists) archives_on_cache=$(on_cache /var/cache/apt/archives)"
  run apt-without-update /var/cache/apt/archives 60
}
do_apt-without-update() { sudo apt-get install -y --no-install-recommends tree; tree --version; }

job_rules() {
  begin "$1" 60
  see_marks
  if [ "$2" != - ]; then add_mark "$2" 60M; fi
  case $n in
    base) # what the later Runners look for
      tar -C "$marks/base" -c sum | docker import - probe:base >/dev/null
      echo secret | sudo install -m 600 /dev/stdin "$tc/probe-root-only" ;;
    pull_request) echo changed >>"$marks/base/data" ;; # still 60 MiB more than before
    survivor) # sudo drops RUNNER_TRACKING_ID and the process is root's: the real runner leaves it
      sudo bash -c "exec >/dev/null 2>&1 <'$marks/$n/data'; cd '$marks'; exec sleep 900" &
      sleep 1 ;;
    stuck) # not even root can delete this, so the cleanup cannot finish
      sudo mkdir /var/lib/docker/probe-stuck; echo x | sudo tee /var/lib/docker/probe-stuck/file >/dev/null
      sudo chattr +i /var/lib/docker/probe-stuck/file || true
      echo "@probe stuck job=$n immutable=$(sudo rm -f /var/lib/docker/probe-stuck/file 2>/dev/null && echo false || echo true)" ;;
  esac
}

if [ "$1" = step ]; then
  # What the actions before this step set through GITHUB_ENV and GITHUB_PATH.
  settings=$(/opt/probe/action.py env); eval "$settings"
fi
case $1 in
  tools) job_tools "$2" "$3" "$4" "$5" ;;
  checkout) shift; job_checkout "$@" ;;
  trim) job_trim "$2" "$3" ;;
  own-files) job_own-files "$2" ;;
  rules) job_rules "$2" "$3" ;;
  noop) ;;
  step) "do_$2" ;;
  *) echo "unknown job $1" >&2; exit 2 ;;
esac
# The logs leave the VM; the token must not be in them.
if [ -s "$HOME/.probe-token" ]; then
  case $1 in tools | checkout) leak_check logs-of-this-probe "$logs" ;; esac
fi

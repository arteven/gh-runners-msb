#!/bin/bash
# PROBE for #62: the "jobs". Prints "@probe <question> <key>=<value> ..." lines,
# which the test on the host forwards. Runs as runner; see run.sh.
#   job.sh tools <n> <seconds> <sha> <ref>     checkout and every tool, n is 1 or 2
#   job.sh checkout <n> <depth> <sha> <ref>    actions/checkout only
#   job.sh gradle-daemon | gradle-after        leave a real Gradle daemon; the Runner after it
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
    echo "@probe tool job=$n name=$name mib=$(mib $b0) s=$(sec $t0) lands=${lands/#$HOME/\~} on_cache=$(on_cache "$lands")"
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
  if ! command -v rustup >/dev/null; then
    curl --proto '=https' --tlsv1.2 --retry 10 --retry-connrefused --location --silent --show-error --fail https://sh.rustup.rs | sh -s -- --default-toolchain none -y
    export PATH=$PATH:$HOME/.cargo/bin
  else echo '@rustup already_on_path=true'; fi
  rustup toolchain install "$rust_v" --profile minimal --no-self-update
  rustup default "$rust_v"
  rustc --version --verbose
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
# checkout <depth> <sha> <ref>: actions/checkout of this repository.
checkout() {
  local d=$GITHUB_WORKSPACE/.git before
  if [ "$n" != 1 ]; then leak_check before-checkout "$cache/git" "$d"; fi
  before=$([ -d "$d/objects" ] && echo true || echo false)
  echo "@probe git job=$n when=before-checkout restored=$before mib=$(du -sm "$d" 2>/dev/null | cut -f1) head=$(git -C "$GITHUB_WORKSPACE" rev-parse HEAD 2>/dev/null || echo none) shallow=$([ -e "$d/shallow" ] && echo true || echo false)"
  export depth=$1 GITHUB_SHA=$2 GITHUB_REF=$3 GITHUB_EVENT_NAME=push GITHUB_EVENT_PATH=$HOME/.probe-event.json
  export GITHUB_REF_NAME=${3#refs/heads/} GITHUB_REF_TYPE=branch
  case $3 in refs/pull/*) GITHUB_EVENT_NAME=pull_request GITHUB_REF_NAME=${3#refs/pull/} ;; esac
  jq -n --arg r "$repo" --arg s "$2" --arg ref "$3" '{ref: $ref, after: $s, repository: {full_name: $r, private: false, default_branch: "main"}}' >"$GITHUB_EVENT_PATH"
  mkdir -p "$GITHUB_WORKSPACE"
  run checkout "$d" 90
  # The control: in this job the token must be somewhere for the search to find.
  if [ "$n" = 1 ]; then leak_check control-while-the-job-runs "$GITHUB_WORKSPACE/.git" "$RUNNER_TEMP"; fi
}
do_checkout() {
  action actions/checkout "fetch-depth=$depth"
  local log=$RUNNER_TEMP/action.log head
  cd "$GITHUB_WORKSPACE"; head=$(git rev-parse HEAD)
  echo "@git job=$n when=after-checkout depth=$depth ref=$GITHUB_REF deleted_contents=$(grep -c 'Deleting the contents' "$log" || true) init=$(grep -cE 'Initializing the repository|git init' "$log" || true) fetches=$(grep -cE '\[command\].*git .*fetch' "$log" || true)" \
    "head_ok=$([ "$head" = "$GITHUB_SHA" ] && echo true || echo false) head=$head dirty_files=$(git status --porcelain | wc -l) files=$(git ls-files | wc -l) commits=$(git rev-list --count HEAD) fsck=$(git fsck --connectivity-only >/dev/null 2>&1 && echo ok || echo bad)"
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
# Sizes on the root disk, without the cached, project and temp folders. Not
# du -x: the root is an overlay, whose files have another device number than its
# folders, and du -x then counts none of them.
snap() {
  local d not=()
  for d in /proc /sys /dev /run "$cache" "$work" "$RUNNER_TEMP" $(cached_dirs); do not+=("--exclude=$d"); done
  { sudo du -k --max-depth=5 "${not[@]}" / 2>/dev/null || true; } | LC_ALL=C sort -t $'\t' -k2,2 >"/tmp/du.$1"
}
growth() { # the folders that grew most on the root disk, which is thrown away
  LC_ALL=C join -t $'\t' -1 2 -2 2 -a 2 -e 0 -o 0,1.1,2.1 /tmp/du.before /tmp/du.after |
    awk -F'\t' '$1 == "/" { all = $3 - $2 }
      $3 - $2 >= 2048 { n++; p[n] = $1; g[n] = own[n] = $3 - $2 }
      END { # a folder counts only what no listed folder inside it accounts for
        for (i = 1; i <= n; i++) { up = 0
          for (j = 1; j <= n; j++) if (j != i && index(p[i], (p[j] == "/" ? "" : p[j]) "/") == 1 && (!up || length(p[j]) > length(p[up]))) up = j
          if (up) own[up] -= g[i] }
        printf "%d\t@probe missed path=TOTAL grew_mib=%d\n", 2 ^ 31 - 1, all / 1024
        for (i = 1; i <= n; i++) if (own[i] >= 2048) printf "%d\t@probe missed path=%s grew_mib=%d\n", own[i], p[i], own[i] / 1024 }' |
    sort -rn | cut -f2 | head -n 25 | cat
}
holders() { # processes with a cached folder as cwd or an open file in it
  local d pids
  cached_dirs | grep ^/home/ | while read -r d; do
    pids=$(sudo find /proc/[0-9]*/cwd /proc/[0-9]*/fd /proc/[0-9]*/map_files \( -lname "$d" -o -lname "$d/*" \) 2>/dev/null | cut -d/ -f3 | sort -u | tr '\n' ' ' || true)
    [ -z "$pids" ] || echo "@probe background job=$n when=before-the-job-ends dir=${d/#$HOME/\~} held_by=$(q "$(for p in $pids; do tr '\0' ' ' 2>/dev/null <"/proc/$p/cmdline" | tail -c 70 || true; done)")"
  done
}
marks=$HOME/.npm/probe # files with a checksum, for later Runners to find
add_mark() { mkdir -p "$marks/$1"; head -c "$2" /dev/urandom >"$marks/$1/data"; (cd "$marks/$1"; sha256sum data >sum); }
see_marks() {
  local m sees=''
  for m in base pull_request survivor gradle-daemon drain; do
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
  if [ "$n" = 1 ]; then snap before; fi
  checkout 1 "$3" "$4"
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
  if [ "$n" = 1 ]; then
    # The prelude has to remove these before the save.
    docker run -d --name probe -v probe:/data alpine:3.22 sleep 9999 >"$logs/run.log" 2>&1 || echo "@probe leftovers failed=guest-exit error=$(q "$(cat "$logs/run.log")")"
    snap after
    growth
  fi
  run post-steps "$GITHUB_WORKSPACE" 60
  audit end
  while read -r d; do echo "@probe folder job=$n dir=${d/#$HOME/\~} mib=$(sudo du -sm "$d" | cut -f1)"; done < <(cached_dirs)
  holders
  total "$rest0"
}

job_checkout() {
  begin "$1" 150
  local rest0; rest0=$(rx)
  checkout "$2" "$3" "$4"
  run post-steps "$GITHUB_WORKSPACE" 60
  echo "@probe git job=$n when=job-over received_mib=$(mib $(($(rx) - rest0)))"
}

job_gradle-daemon() { # and gradle-after, without the leftover
  begin "$1" 150
  see_marks
  # The cached toolchain; the actions did not run in this job.
  local java; java=$(ls -d "$tc"/Java_*/*/x64 | head -n 1); export JAVA_HOME=$java PATH=$java/bin:$PATH
  if [ "$n" = gradle-daemon ]; then
    # Without the ID the real runner leaves the process alone, and so does run.sh.
    unset RUNNER_TRACKING_ID
    add_mark "$n" 120M
  fi
  run gradle "$HOME/.gradle/caches" 120
  holders
}

job_rules() {
  begin "$1" 60
  see_marks
  if [ "$2" != - ]; then add_mark "$2" 60M; fi
  case $n in
    base) # what the later Runners look for
      tar -C "$marks/base" -c sum | docker import - probe:base >/dev/null
      echo secret | sudo install -m 600 /dev/stdin "$tc/probe-root-only" ;;
    pull_request) echo changed >"$marks/base/data" ;;
    survivor) # sudo drops RUNNER_TRACKING_ID and the process is root's: the real runner leaves it
      sudo bash -c "exec >/dev/null 2>&1 <'$marks/$n/data'; cd '$marks'; exec sleep 900" &
      sleep 1 ;;
  esac
  holders
}

if [ "$1" = step ]; then
  # What the actions before this step set through GITHUB_ENV and GITHUB_PATH.
  settings=$(/opt/probe/action.py env); eval "$settings"
fi
case $1 in
  tools) job_tools "$2" "$3" "$4" "$5" ;;
  checkout) job_checkout "$2" "$3" "$4" "$5" ;;
  gradle-daemon | gradle-after) job_gradle-daemon "$1" ;;
  rules) job_rules "$2" "$3" ;;
  noop) ;;
  step) "do_$2" ;;
  *) echo "unknown job $1" >&2; exit 2 ;;
esac
# The logs leave the VM; the token must not be in them.
if [ -s "$HOME/.probe-token" ]; then
  case $1 in tools | checkout) leak_check logs-of-this-probe "$logs" ;; esac
fi

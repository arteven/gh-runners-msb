#!/bin/bash
# PROBE for #62. Stand-in for actions-runner's run.sh: the "JIT config" is the
# job to run, or "idle", after "token=<the job's token> ". Like the real one it runs one job as runner in
# /home/runner, then kills the processes the job left that still carry its
# RUNNER_TRACKING_ID, and exits 0 whatever the job's result.
set -u
if [ "${1:-}" != --jitconfig ] || [ -z "${2:-}" ]; then echo "usage: run.sh --jitconfig <job>" >&2; exit 2; fi
echo "@probe env user=$(id -un) cwd=$PWD home=${HOME:-unset} umask=$(umask)"
export HOME=${HOME:-/home/runner} CI=true
export RUNNER_TOOL_CACHE=/home/runner/_work/_tool RUNNER_TEMP=/home/runner/_work/_temp
mkdir -p _diag "$RUNNER_TEMP" "$RUNNER_TOOL_CACHE"
echo '@event listening'
if [ "$2" = idle ]; then while :; do sleep 1; done; fi
config=$2
case $config in token=*)
  # As secret as in a real job: only for action.py, never printed.
  (umask 077; t=${config%% *}; printf %s "${t#token=}" >"$HOME/.probe-token")
  config=${config#* } ;;
esac
export RUNNER_TRACKING_ID="github_$$_$RANDOM"
read -ra job <<<"$config"
# Its own output file, not our stdout: the real runner gives steps a pipe of its
# own, so a process the job leaves behind cannot hold ours open.
out=_diag/job.out
: >"$out"
tail -n +1 -f "$out" & tail_pid=$!
/opt/probe/job.sh "${job[@]}" </dev/null >>"$out" 2>&1 || echo "@probe ${job[0]} failed=probe-broken error=\"job.sh exited with status $?\"" >>"$out"
killed=0
for e in /proc/[0-9]*/environ; do
  p=${e#/proc/}; p=${p%/environ}
  if [ "$p" != $$ ] && [ "$p" != "$tail_pid" ] && { tr '\0' '\n' <"$e"; } 2>/dev/null | grep -qxF "RUNNER_TRACKING_ID=$RUNNER_TRACKING_ID"; then
    echo "@probe background killed_like_the_runner=\"$(tr '\0' ' ' 2>/dev/null <"/proc/$p/cmdline" | tail -c 70)\"" >>"$out"
    kill -9 "$p" 2>/dev/null && killed=$((killed + 1))
  fi
done
rm -f "$HOME/.probe-token"
sleep 1 # let tail catch up
kill "$tail_pid"
echo '@event done'
exit 0

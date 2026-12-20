#!/bin/sh
# agent.sh [claude args...]: run the eval agent in a container that sees only this arm.
# The prompt comes on stdin; the working directory is the arm's app. Its parent
# (app, tjo-module, gomodcache) is mounted at the same absolute path, so the
# tjo arm's go.mod replace resolves, and tjo-module is read-only. Nothing else
# of the host is visible except a copy of the Claude login, made per run.
#
# The copy and the container are removed when the agent is done, and when
# this script is stopped: runAgentInDir sends SIGTERM at its timeout. docker
# runs in the background so that a signal is handled at once, not after the
# agent is done, and the script waits for it.
set -eu
app=$(pwd)
arm=$(dirname "$app")
name="tjo-eval-$$-$(date +%s)"
auth=$(mktemp -d)
started= pid=
cleanup() {
  if [ -n "$started" ]; then
    docker rm -f "$name" >/dev/null 2>&1 || true
  fi
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
  fi
  rm -rf "$auth"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
cp "$HOME/.claude/.credentials.json" "$auth/.credentials.json"
chmod 600 "$auth/.credentials.json"

set -- --name "$name" --rm -i \
  --user 1000:1000 --memory 6g --cpus 8 --pids-limit 512 \
  --cap-drop=ALL --security-opt=no-new-privileges \
  -v "$arm:$arm" -w "$app" \
  -v "$auth:/home/agent/.claude" \
  -e GOMODCACHE="${GOMODCACHE:-$arm/gomodcache}" \
  -e HOME=/home/agent \
  tjo-evalbox claude -p --dangerously-skip-permissions "$@"
if [ -d "$arm/tjo-module" ]; then
  set -- -v "$arm/tjo-module:$arm/tjo-module:ro" "$@"
fi
flags=${GOFLAGS:-}
case " $flags " in
*" -modcacherw "*) ;;
*) flags="$flags -modcacherw" ;;
esac

# A background job's stdin is /dev/null unless it is given one, and the
# prompt is on this script's.
exec 3<&0
started=1
docker run -e GOFLAGS="$flags" "$@" 0<&3 3<&- &
pid=$!
exec 3<&-
status=0
wait "$pid" || status=$?
exit "$status"

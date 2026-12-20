#!/bin/sh
# agent.sh [claude args...]: run the eval agent in a container that sees only this arm.
# The prompt comes on stdin; the working directory is the arm's app. Its parent
# (app, tjo-module, gomodcache) is mounted at the same absolute path, so the
# tjo arm's go.mod replace resolves. Nothing else of the host is visible except
# a copy of the Claude login, made per run and removed after.
set -eu
app=$(pwd)
arm=$(dirname "$app")
auth=$(mktemp -d)
trap 'rm -rf "$auth"' EXIT
cp "$HOME/.claude/.credentials.json" "$auth/.credentials.json"
exec docker run --rm -i \
  --user 1000:1000 --memory 6g --cpus 8 \
  -v "$arm:$arm" -w "$app" \
  -v "$auth:/home/agent/.claude" \
  -e GOMODCACHE="${GOMODCACHE:-$arm/gomodcache}" -e GOFLAGS="${GOFLAGS:-} -modcacherw" \
  -e HOME=/home/agent \
  tjo-evalbox claude -p --dangerously-skip-permissions "$@"

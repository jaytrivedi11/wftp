#!/bin/sh
# Builds and starts the Linux test host in Docker.
# Usage: deploy/linux-test/run.sh ws://ADDRESS_OF_SIGNALING_SERVER:8070
# The address must work from the container and from your computer, so use your
# computer's network address, not 127.0.0.1.
set -e
[ -n "$1" ] || { echo "usage: $0 ws://ADDRESS:8070" >&2; exit 1; }
here=$(cd "$(dirname "$0")" && pwd)
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT
(cd "$here/../.." && CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" go build -o "$build/wftp" ./cmd/wftp)
cp "$here/Dockerfile" "$here/start.sh" "$build/"
docker build -t wftp-linux-test "$build"
docker rm -f wftp-linux >/dev/null 2>&1 || true
docker run -d --name wftp-linux --hostname linux-test --shm-size=256m -e SIGNAL="$1" wftp-linux-test
echo
echo "Started. In the desktop app: Add host, with signaling server $1"
echo "Then allow that device:  docker exec -it wftp-linux wftp add CODE --ports 5900"
echo "Stop it with:            docker rm -f wftp-linux"

#!/usr/bin/env bash
# Runs the agent's own tests inside a throwaway Ubuntu container with systemd.
# Usage: test/box.sh [test name pattern]. UBUNTU=22.04 picks the older one. BOX_KEEP=1 leaves the container up and
# reuses it, which skips the package installs.
set -euo pipefail
cd "$(dirname "$0")/.."
ubuntu=${UBUNTU:-24.04}
name=iwos-box-$ubuntu
mkdir -p bin
CGO_ENABLED=0 go test -c -tags box -o bin/box.test ./internal/agent
(cd test/helpers && CGO_ENABLED=0 go build -o ../../bin/helpers .)
docker build -q -t iwos-e2e:$ubuntu --build-arg UBUNTU=$ubuntu test/e2e >/dev/null
if ! docker inspect "$name" >/dev/null 2>&1; then
  docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run iwos-e2e:$ubuntu >/dev/null
  sleep 3
  if [ -n "${BOX_CA:-}" ]; then # a proxy's certificates, for networks that need them
    for f in "$BOX_CA"/*.crt; do docker cp -q "$f" "$name:/usr/local/share/ca-certificates/"; done
    docker exec "$name" update-ca-certificates >/dev/null 2>&1
  fi
  docker exec "$name" bash -c 'apt-get update -qq
    systemd-run -q --unit=wp-files python3 -m http.server -b 127.0.0.1 -d /srv/wp 9100'
fi
[ -n "${BOX_KEEP:-}" ] || trap 'docker rm -f "$name" >/dev/null' EXIT
docker cp -q bin/box.test "$name:/root/box.test"
docker cp -q bin/helpers "$name:/root/helpers"
docker cp -q test/existing.sh "$name:/root/"
# MongoDB isn't in Ubuntu; its image is built on the same releases.
mongo=mongo:8.0; [ "$ubuntu" = 22.04 ] && mongo=mongo:7.0
docker run --rm --entrypoint cat "$mongo" /usr/bin/mongod | docker exec -i "$name" sh -c 'cat > /usr/local/bin/mongod; chmod 755 /usr/local/bin/mongod'
bash test/node.sh "$name"
docker exec "$name" bash -c 'systemctl is-active -q s3 || systemd-run -q --unit=s3 -p Restart=always /root/helpers 127.0.0.1:9000'
docker exec -e IWOS_BOX=1 "$name" /root/box.test -test.v -test.run "${1:-.}"

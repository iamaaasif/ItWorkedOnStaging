#!/usr/bin/env bash
# Tests Docker apps with a real Docker inside a throwaway Ubuntu container: a
# stand-in app from a local registry, next to PostgreSQL. UBUNTU=22.04 picks
# the older one. BOX_KEEP=1 leaves the container up and reuses it.
set -euo pipefail
cd "$(dirname "$0")/.."
ubuntu=${UBUNTU:-24.04}
name=iwos-box-docker-$ubuntu
mkdir -p bin
CGO_ENABLED=0 go test -c -tags box -o bin/box.test ./internal/agent
(cd test/helpers && CGO_ENABLED=0 go build -o ../../bin/helpers .)
docker build -q -t iwos-e2e:$ubuntu --build-arg UBUNTU=$ubuntu test/e2e >/dev/null
images=(registry:2 pgvector/pgvector:pg16)
for v in 1.0 1.1 1.2 2.0-broken 3.0-nomigrate; do
  b=0 f=false
  case $v in *broken) b=1 ;; *nomigrate) f=true ;; esac
  docker build -q -t "127.0.0.1:5000/shop/shop-api:$v" --build-arg VERSION=$v --build-arg BROKEN=$b test/docker/app >/dev/null
  docker build -q -t "127.0.0.1:5000/shop/shop-migrate:$v" --build-arg VERSION=$v --build-arg FAILS=$f test/docker/migrate >/dev/null
  images+=("127.0.0.1:5000/shop/shop-api:$v" "127.0.0.1:5000/shop/shop-migrate:$v")
done
for i in mariadb:11 mysql:8.4 postgres:13-alpine postgres:18 mongo:8.0 mongo:4.4 mongo:3.6; do
  docker image inspect $i >/dev/null 2>&1 || docker pull -q $i
  images+=($i)
done
if ! docker inspect "$name" >/dev/null 2>&1; then
  docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw -v /var/lib/docker -v /var/lib/containerd --tmpfs /run iwos-e2e:$ubuntu >/dev/null
  sleep 3
  if [ -n "${BOX_CA:-}" ]; then
    for f in "$BOX_CA"/*.crt; do docker cp -q "$f" "$name:/usr/local/share/ca-certificates/"; done
    docker exec "$name" update-ca-certificates >/dev/null 2>&1
  fi
  docker exec "$name" apt-get update -qq
fi
[ -n "${BOX_KEEP:-}" ] || trap 'docker rm -fv "$name" >/dev/null' EXIT
for f in bin/box.test bin/helpers test/docker; do docker cp -q "$f" "$name:/root/"; done
docker save "${images[@]}" | docker exec -i "$name" sh -c 'cat > /root/images.tar'
docker exec "$name" bash -c 'systemctl is-active -q s3 || systemd-run -q --unit=s3 -p Restart=always /root/helpers 127.0.0.1:9000'
docker exec -e IWOS_BOX=1 -e IWOS_DOCKER=1 "$name" /root/box.test -test.v -test.failfast -test.run "${1:-TestDocker}"
# The same through the dashboard.
if [ "$ubuntu" = 24.04 ] && [ -z "${1:-}" ]; then
  make -s panel agent
  go test -tags e2e -count=1 -timeout 10m -v -run 'TestDocker$' ./test/e2e
fi

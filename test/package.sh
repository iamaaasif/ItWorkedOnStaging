#!/usr/bin/env bash
# Installs the package on clean Ubuntu servers and goes through its whole life:
# setup with a real certificate exchange (Pebble stands in for Let's Encrypt),
# update from a stand-in for GitHub, backup, removal and a move to a new server.
# Also updates through apt. Needs Docker, root and a built UI.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
export IWOS_RELEASE_KEY_FILE=$work/release.key
names=()
trap 'rm -rf "$work"; for n in "${names[@]}"; do docker rm -f "$n" >/dev/null || true; done' EXIT
export IWOS_APT_URL=https://localhost:9900/releases/latest/download/
for v in 0.0.1 0.0.2 0.0.3; do bash build-deb.sh $v >/dev/null; mkdir "$work/$v"; mv dist/* "$work/$v/"; done
IWOS_RELEASE_KEY_FILE=$work/other.key bash build-deb.sh 0.0.3 >/dev/null 2>&1; mkdir "$work/forged"; mv dist/* "$work/forged/"
GOBIN=$work CGO_ENABLED=0 go install github.com/letsencrypt/pebble/v2/cmd/pebble@v2.10.3
for release in ${1:-22.04 24.04}; do
  image=iwos-clean:$release
  docker build -q -t "$image" - >/dev/null <<D
FROM ubuntu:$release
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends systemd systemd-sysv dbus curl ca-certificates sudo ufw openssl python3-minimal >/dev/null \
 && systemctl mask getty.target console-getty.service systemd-logind.service systemd-resolved.service && rm -f /usr/sbin/policy-rc.d
STOPSIGNAL SIGRTMIN+3
CMD ["/bin/sh", "-c", "mount --make-rshared / && exec /sbin/init"]
D
  for role in one two; do
    n=iwos-package-$role; names+=("$n")
    docker rm -f "$n" >/dev/null 2>&1 || true
    docker run -d --name "$n" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run "$image" >/dev/null
  done
  sleep 3
  docker cp -q "$work/." iwos-package-one:/root/w
  docker cp -q "$work/0.0.2" iwos-package-two:/root/w
  docker cp -q test/package-in.sh iwos-package-one:/root/
  docker cp -q test/package-in.sh iwos-package-two:/root/
  echo "== Ubuntu $release"
  docker exec iwos-package-one bash /root/package-in.sh one
  docker cp -q iwos-package-one:/root/moved.tar.gz "$work/moved.tar.gz"
  docker cp -q "$work/moved.tar.gz" iwos-package-two:/root/
  docker exec iwos-package-two bash /root/package-in.sh two
done
echo "All good."

#!/usr/bin/env bash
# Runs the agent's own tests inside a throwaway Ubuntu container with systemd.
# Usage: test/box.sh [test name pattern]. BOX_KEEP=1 leaves the container up and
# reuses it, which skips the package installs.
set -euo pipefail
cd "$(dirname "$0")/.."
name=iwos-box
mkdir -p bin
CGO_ENABLED=0 go test -c -tags box -o bin/box.test ./internal/agent
(cd test/helpers && CGO_ENABLED=0 go build -o ../../bin/helpers .)
docker build -q -t iwos-e2e test/e2e >/dev/null
if ! docker inspect "$name" >/dev/null 2>&1; then
  docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run iwos-e2e >/dev/null
  sleep 3
  if [ -n "${BOX_CA:-}" ]; then # a proxy's certificates, for networks that need them
    for f in "$BOX_CA"/*.crt; do docker cp -q "$f" "$name:/usr/local/share/ca-certificates/"; done
    docker exec "$name" update-ca-certificates >/dev/null 2>&1
  fi
  # WordPress itself comes from Ubuntu's own package, served the way
  # wordpress.org serves it.
  docker exec "$name" bash -c 'set -e; apt-get update -qq; cd /tmp; apt-get download -qq wordpress wordpress-theme-twentytwentyfour >/dev/null; mkdir -p x /srv/wp
    for d in wordpress*.deb; do dpkg-deb -x "$d" x; done
    # the theme is kept elsewhere and linked, so give it its usual place
    cp -rL x/usr/share/wordpress x/copy 2>/dev/null || true; rm -f x/copy/wp-config.php; mkdir -p x/copy/wp-content/themes; t="$(find x -type d -name twentytwentyfour | grep -v copy | head -1)"; [ -d x/copy/wp-content/themes/twentytwentyfour ] || cp -rL "$t" x/copy/wp-content/themes/; mv x/copy x/wordpress
    tar -czf /srv/wp/latest.tar.gz -C x wordpress; sha1sum /srv/wp/latest.tar.gz | cut -d" " -f1 | tr -d "\n" > /srv/wp/latest.tar.gz.sha1
    apt-get install -y -qq --no-install-recommends python3 >/dev/null
    systemd-run -q --unit=wp-files python3 -m http.server -b 127.0.0.1 -d /srv/wp 9100'
fi
[ -n "${BOX_KEEP:-}" ] || trap 'docker rm -f "$name" >/dev/null' EXIT
docker cp -q bin/box.test "$name:/root/box.test"
docker cp -q bin/helpers "$name:/root/helpers"
docker exec "$name" bash -c 'systemctl is-active -q s3 || systemd-run -q --unit=s3 -p Restart=always /root/helpers 127.0.0.1:9000'
docker exec -e IWOS_BOX=1 "$name" /root/box.test -test.v -test.run "${1:-.}"

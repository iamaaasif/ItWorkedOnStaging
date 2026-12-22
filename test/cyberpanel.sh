#!/usr/bin/env bash
# Runs the agent against CyberPanel's own code in a throwaway container: its
# Django app, database and command line tools, from a fixed commit. OpenLiteSpeed
# and the certificate authority are stubs, because neither can be used here.
# Usage: test/cyberpanel.sh. CP_COMMIT=v2.4.4 tests an older version. CP_KEEP=1 leaves the container up and reuses it.
set -euo pipefail
cd "$(dirname "$0")/.."
name=iwos-cyberpanel commit=${CP_COMMIT:-7ea4850}
mkdir -p bin
CGO_ENABLED=0 go test -c -tags box -o bin/box.test ./internal/agent
docker build -q -t iwos-e2e test/e2e >/dev/null
[ -n "${CP_KEEP:-}" ] || trap 'docker rm -f "$name" >/dev/null' EXIT
if ! docker inspect "$name" >/dev/null 2>&1; then
  src=${CP_SRC:-} # a clone that is there already
  if [ -z "$src" ]; then
    src=$(mktemp -d)
    git clone -q https://github.com/usmannasir/cyberpanel "$src"
    git -C "$src" checkout -q "$commit"
  fi
  docker run -d --name "$name" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run iwos-e2e >/dev/null
  sleep 3
  if [ -n "${BOX_CA:-}" ]; then
    for f in "$BOX_CA"/*.crt; do docker cp -q "$f" "$name:/usr/local/share/ca-certificates/"; done
    docker exec "$name" update-ca-certificates >/dev/null 2>&1
  fi
  docker cp -q "$src" "$name:/usr/local/CyberCP"
  docker exec -i -e PIP_CERT=/etc/ssl/certs/ca-certificates.crt "$name" bash -s <<'IN'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq mariadb-server python3-venv python3-dev default-libmysqlclient-dev build-essential pkg-config libssl-dev libffi-dev >/dev/null 2>&1
cd /usr/local/CyberCP
python3 -m venv --system-site-packages .
bin/pip install -q -r requirments.txt 2>&1 | tail -3
systemctl start mariadb
pw=SLTUIUxqhulwsh # the placeholder in its settings.py
mariadb -e "CREATE DATABASE cyberpanel; CREATE USER cyberpanel@localhost IDENTIFIED BY '$pw'; GRANT ALL ON *.* TO cyberpanel@localhost; ALTER USER root@localhost IDENTIFIED BY '$pw'"
ols=/usr/local/lsws
mkdir -p /etc/cyberpanel /home/cyberpanel /usr/local/lscp/conf $ols/conf/vhosts $ols/bin $ols/lsphp83/bin /root/.acme.sh
echo $pw > /etc/cyberpanel/mysqlPassword; echo 127.0.0.1 > /etc/cyberpanel/machineIP; echo '*:8090' > /usr/local/lscp/conf/bind.conf
touch $ols/conf/httpd_config.conf
printf '#!/bin/sh\nexit 0\n' | tee $ols/bin/lswsctrl > $ols/lsphp83/bin/lsphp
openssl req -x509 -nodes -days 820 -newkey rsa:2048 -subj /CN=cp.example -keyout /usr/local/lscp/conf/key.pem -out /usr/local/lscp/conf/cert.pem 2>/dev/null
openssl req -x509 -nodes -days 30 -newkey rsa:2048 -subj /CN=Test-CA -keyout /root/ca.key -out /root/ca.pem 2>/dev/null
# The real acme.sh makes the folder even when it fails. This one only hands out
# a certificate while /root/dns-ok exists.
cat > /root/.acme.sh/acme.sh <<'X'
#!/bin/bash
while [ $# -gt 0 ]; do case "$1" in -d) d=${d:-$2};; --key-file) key=$2;; --fullchain-file) full=$2;; esac; shift; done
[ -n "${d:-}" ] || exit 0
mkdir -p "/etc/letsencrypt/live/$d"
[ -e /root/dns-ok ] || exit 1
key=${key:-/etc/letsencrypt/live/$d/privkey.pem} full=${full:-/etc/letsencrypt/live/$d/fullchain.pem}
openssl req -new -nodes -newkey rsa:2048 -subj "/CN=$d" -keyout "$key" -out /tmp/csr 2>/dev/null
openssl x509 -req -in /tmp/csr -CA /root/ca.pem -CAkey /root/ca.key -CAcreateserial -days 89 -out /tmp/crt 2>/dev/null
cat /tmp/crt /root/ca.pem > "$full"
X
chmod +x $ols/bin/lswsctrl $ols/lsphp83/bin/lsphp /root/.acme.sh/acme.sh
apps=$(for d in */migrations; do dirname "$d"; done | grep -v 'WebTerminal\|examplePlugin')
bin/python manage.py makemigrations $apps >/dev/null 2>&1
bin/python manage.py migrate >/dev/null 2>&1
# Its installer makes these tables by hand.
bin/python -I -c "import re; print(';'.join(re.findall(r'CREATE TABLE IF NOT EXISTS .e_(?:catchall|server_settings|plus_override|pattern_forwarding).*?utf8mb4', open('plogical/upgrade.py').read(), re.S)))" | mariadb -p$pw cyberpanel
bin/python plogical/adminPass.py --password 'Hunter2-long' >/dev/null
bin/python plogical/apiAccess.py | sed -n 's/^API Token: //p' > /root/token
cat > /root/serve.py <<'X'
import os, ssl, sys
sys.path.insert(0, '/usr/local/CyberCP'); os.chdir('/usr/local/CyberCP')
from socketserver import ThreadingMixIn
from wsgiref.simple_server import WSGIServer, make_server
from CyberCP.wsgi import application
class Server(ThreadingMixIn, WSGIServer): daemon_threads = True
s = make_server('0.0.0.0', 8090, application, server_class=Server)
c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain('/usr/local/lscp/conf/cert.pem', '/usr/local/lscp/conf/key.pem')
s.socket = c.wrap_socket(s.socket, server_side=True); s.serve_forever()
X
systemd-run -q --unit=lscpd --setenv=HOME=/root --setenv=USER=root bin/python /root/serve.py
for i in $(seq 30); do curl -sk https://127.0.0.1:8090/ >/dev/null && break; sleep 1; done
IN
fi
docker cp -q bin/box.test "$name:/root/box.test"
docker exec -e IWOS_BOX=1 -e IWOS_CYBERPANEL=1 "$name" /root/box.test -test.v -test.run TestCyberPanel
# The same through the dashboard.
go test -tags e2e -count=1 -run TestCyberPanel ./test/e2e

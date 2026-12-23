#!/usr/bin/env bash
# The part of package.sh that runs on the server.
set -euo pipefail
trap 'echo "FAILED at line $LINENO"; journalctl -u iwos-panel -n 15 --no-pager -o cat || true' ERR
ok() { echo "ok  $*"; }
want() { grep -qF -- "$1" <<<"$2" || { echo "wanted '$1' in: $2"; false; }; }
refused() { local w=$1 o; shift; if o=$("$@" 2>&1); then echo "should have been refused: $*: $o"; false; fi; want "$w" "$o"; }
fails() { if "$@" >/dev/null 2>&1; then echo "should have failed: $*"; false; fi; }
arch=$(dpkg --print-architecture) host=panel.example.test
api() { curl -sS -o /tmp/out -w '%{http_code}' "$@"; }

if [ "$1" = two ]; then # a new server, with nothing but the backup
  apt-get install -y -qq "/root/w/iwos-panel_0.0.2_$arch.deb" >/dev/null 2>&1
  refused "can't be read" iwos-panel restore /etc/os-release
  o=$(iwos-panel restore /root/moved.tar.gz); want "the panel is up" "$o"
  [ "$(cat /var/lib/iwos-panel/marker)" = kept ]
  [ "$(curl -sS -o /dev/null -w '%{http_code}' http://127.0.0.1:8080/api/state)" = 200 ]
  refused "nothing was changed" bash -c 'echo no | iwos-panel restore /root/moved.tar.gz'
  ok "moved to a new server with a backup"
  exit
fi

ip=$(hostname -I | cut -d' ' -f1)
echo "$ip $host" >> /etc/hosts

# --- install
o=$(apt-get install -y -q "/root/w/0.0.1/iwos-panel_0.0.1_$arch.deb" 2>&1); want "sudo iwos-panel setup" "$o"
fails systemctl is-active -q iwos-panel
refused "isn't set up yet" iwos-panel status
refused "with sudo" sudo -u nobody iwos-panel setup
ok "installs, and waits for setup"

# --- setup, answering its questions
printf '2\n%s\n' "$ip" | iwos-panel setup > /tmp/o; want "ssh -L 8080" "$(cat /tmp/o)"
code=$(sed -n 's/.*Setup code: *//p' /tmp/o); [ ${#code} = 24 ]
[ "$(api http://127.0.0.1:8080/api/state)" = 200 ]
fails curl -sS -m 3 "http://$ip:8080/"
[ "$(api -H 'Content-Type: application/json' -d "{\"token\":\"$code\",\"email\":\"o@example.test\"}" http://127.0.0.1:8080/api/setup/begin)" = 200 ] || { cat /tmp/out; false; }
[ "$(stat -c %a /etc/default/iwos-panel)" = 600 ]
ok "SSH only: answers here, not from outside, and the setup code works"

# --- a web address, with the certificate exchange
cd /root/w; openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=localhost -addext subjectAltName=DNS:localhost -keyout acme.key -out /usr/local/share/ca-certificates/acme.crt 2>/dev/null
cat > pebble.json <<J
{"pebble":{"listenAddress":"127.0.0.1:14000","managementListenAddress":"127.0.0.1:15000","certificate":"/usr/local/share/ca-certificates/acme.crt","privateKey":"acme.key","httpPort":80,"tlsPort":443,"ocspResponderURL":"","profiles":{"default":{"description":"d","validityPeriod":7776000}}}}
J
update-ca-certificates >/dev/null 2>&1
systemd-run -q --unit=pebble -p WorkingDirectory=/root/w /root/w/pebble -config pebble.json
for _ in $(seq 20); do curl -sS https://localhost:15000/roots/0 -o /usr/local/share/ca-certificates/issued.crt 2>/dev/null && break; sleep 1; done
update-ca-certificates >/dev/null 2>&1
echo 'IWOS_ACME_DIR=https://localhost:14000/dir' >> /etc/default/iwos-panel
refused "needs a name" iwos-panel setup --yes --mode https --host 203.0.113.9
refused "isn't an address" iwos-panel setup --yes --mode https --host $host --allow lots
systemd-run -q --unit=busy python3 -m http.server 443; sleep 1
refused "port 443" iwos-panel setup --yes --mode https --host $host --allow 127.0.0.1
systemctl stop busy
ufw --force enable >/dev/null
o=$(iwos-panel setup --yes --mode https --host $host --allow 127.0.0.1); want "https://$host" "$o"
want 443/tcp "$(ufw status)"; want 8443/tcp "$(ufw status)"
[ "$(api --resolve $host:443:127.0.0.1 https://$host/api/state)" = 200 ]
[ "$(api https://$host/api/state)" = 403 ]
want "Not allowed" "$(cat /tmp/out)"
want IWOS_ACME_DIR "$(cat /etc/default/iwos-panel)"
want "Running and answering" "$(iwos-panel status)"
ok "web address: gets a certificate, and refuses an address that isn't listed"
if [ "$(ps -o user= -p "$(systemctl show -p MainPID --value iwos-panel)")" = root ]; then echo "it runs as root"; false; fi

# --- update
data=/var/lib/iwos-panel; echo kept > $data/marker
echo expired | iwos-panel token >/dev/null; [ "$(stat -c %a /etc/iwos-panel/github-token)" = 600 ]
cat > github.py <<'P'
import http.server, json, os, sys
kind = sys.argv[1]
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        if self.path.startswith('/files/'): # another host: the token mustn't come along
            body = b'' if self.headers.get('Authorization') else open(kind + self.path[6:], 'rb').read()
        elif self.headers.get('Authorization') not in (None, 'Bearer good-token'):
            self.send_error(401); return
        elif kind == 'private' and not self.headers.get('Authorization'):
            self.send_error(404); return
        elif self.path.endswith('/releases/latest'):
            v = '0.0.3' if kind == 'forged' else '0.0.2'
            body = json.dumps({'tag_name': 'v' + v, 'assets': [{'name': n, 'url': 'http://127.0.0.1:9800/asset/' + n} for n in os.listdir(kind)]}).encode()
        else:
            self.send_response(302); self.send_header('Location', 'http://localhost:9800/files/' + self.path.split('/')[-1]); self.end_headers(); return
        self.send_response(200); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
http.server.HTTPServer(('127.0.0.1', 9800), H).serve_forever()
P
export IWOS_GITHUB_API=http://127.0.0.1:9800
systemd-run -q --unit=hub-private -p WorkingDirectory=/root/w python3 github.py private; sleep 1
refused "iwos-panel token" iwos-panel update; systemctl stop hub-private
echo good-token | iwos-panel token >/dev/null
systemd-run -q --unit=hub-bad -p WorkingDirectory=/root/w python3 github.py forged; sleep 1
refused "isn't signed" iwos-panel update; [ "$(iwos-panel version)" = 0.0.1 ]
systemctl stop hub-bad; systemd-run -q --unit=hub -p WorkingDirectory=/root/w python3 github.py 0.0.2; sleep 1
want "0.0.2 is out" "$(iwos-panel update --check)"; [ "$(iwos-panel version)" = 0.0.1 ]
echo expired | iwos-panel token >/dev/null; want "0.0.2 is out" "$(iwos-panel update --check)"
rm /etc/iwos-panel/github-token # a public repository needs none
o=$(iwos-panel update 2>&1); want "Updated to 0.0.2" "$o"
[ "$(iwos-panel version)" = 0.0.2 ] && [ "$(cat $data/marker)" = kept ] && [ "$(ls /var/backups/iwos-panel | wc -l)" = 1 ]
want "Up to date" "$(iwos-panel update)"
refused "isn't newer" iwos-panel update --file "/root/w/0.0.1/iwos-panel_0.0.1_$arch.deb"
ok "updates, with a token or from a public repository, only to a signed and newer release, after a backup"

# --- backup, removal and coming back
iwos-panel setup --yes --mode tunnel --host $host >/dev/null
iwos-panel backup /root/moved.tar.gz >/dev/null; [ "$(stat -c %a /root/moved.tar.gz)" = 600 ]
want "Running and answering" "$(iwos-panel status)"
want "stays in /var/lib" "$(apt-get remove -y -q iwos-panel 2>&1)"
fails curl -sS -m 3 http://127.0.0.1:8080/
[ "$(cat $data/marker)" = kept ]
apt-get install -y -qq "/root/w/0.0.2/iwos-panel_0.0.2_$arch.deb" >/dev/null 2>&1
for _ in $(seq 20); do curl -fsS http://127.0.0.1:8080/healthz 2>/dev/null && break; sleep 1; done
want "Running and answering" "$(iwos-panel status)"
want "Kept: /var/lib/iwos-panel" "$(apt-get purge -y -q iwos-panel 2>&1)"
[ "$(cat $data/marker)" = kept ] && [ ! -e /etc/iwos-panel ]
ok "removal keeps the data, and installing again brings the panel back"

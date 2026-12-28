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
refused "with sudo" sudo -u nobody iwos-panel reset-login
refused "no owner yet" iwos-panel reset-login
totp() { python3 -c 'import base64,hashlib,hmac,struct,sys,time
h=hmac.new(base64.b32decode(sys.argv[1]),struct.pack(">Q",int(time.time())//30),hashlib.sha1).digest();o=h[19]&15
print("%06d"%((struct.unpack(">I",h[o:o+4])[0]&0x7fffffff)%10**6))' "$1"; }
post() { api --resolve $host:443:127.0.0.1 -H 'Content-Type: application/json' -d "$2" "https://$host/api/$1"; }
secret() { sed 's/.*"secret":"\([^"]*\)".*/\1/' /tmp/out; }
code=$(iwos-panel status | sed -n 's/.*Setup code: *//p')
[ "$(post setup/begin "{\"token\":\"$code\",\"email\":\"o@example.test\"}")" = 200 ]; old=$(secret)
[ "$(post setup "{\"token\":\"$code\",\"email\":\"o@example.test\",\"name\":\"O\",\"password\":\"the first password\",\"code\":\"$(totp $old)\"}")" = 200 ] || { cat /tmp/out; false; }
o=$(iwos-panel reset-login); want "https://$host/reset#" "$o"; tok=$(sed -n 's/.*reset#//p' <<<"$o")
[ "$(post reset/begin "{\"token\":\"$tok\"}")" = 200 ] || { cat /tmp/out; false; }; new=$(secret); [ "$new" != "$old" ]
[ "$(post reset "{\"token\":\"$tok\",\"password\":\"the second password\",\"code\":\"$(totp $new)\"}")" = 200 ] || { cat /tmp/out; false; }
[ "$(post reset/begin "{\"token\":\"$tok\"}")" = 403 ]
[ "$(post login "{\"email\":\"o@example.test\",\"password\":\"the first password\",\"code\":\"$(totp $old)\"}")" = 403 ]
[ -z "$(find /var/lib/iwos-panel/ -name '*login-reset*')" ]
ok "a forgotten login: a link from the server sets a new password and 2FA, once"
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

# --- the same through apt, from a stand-in for the release downloads
cat > releases.py <<'P'
import http.server, os, ssl, sys
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1' # or curl on 22.04 calls the end of an answer broken
    def log_message(self, *a): pass
    def do_GET(self):
        start, name = '/releases/latest/download/', self.path.split('/')[-1]
        file = os.path.join(sys.argv[1], name)
        if self.path == start + name: # as strict about the path as GitHub
            self.send_response(302); self.send_header('Location', 'https://localhost:9900/files/' + name); self.send_header('Content-Length', '0'); self.end_headers(); return
        if self.path != '/files/' + name or not os.path.isfile(file):
            self.send_error(404); return
        body = open(file, 'rb').read()
        self.send_response(200); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
s = http.server.ThreadingHTTPServer(('127.0.0.1', 9900), H)
c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain('/usr/local/share/ca-certificates/acme.crt', 'acme.key')
s.socket = c.wrap_socket(s.socket, server_side=True); s.serve_forever()
P
serve() { systemctl stop releases 2>/dev/null || true; systemd-run -q --unit=releases -p WorkingDirectory=/root/w python3 releases.py "$1"; sleep 1; }
refresh() { apt-get update -q -o APT::Update::Error-Mode=any -o Dir::Etc::sourcelist=/dev/null -o Dir::Etc::sourceparts=/root/w/parts -o APT::Get::List-Cleanup=0 2>&1; }
source=/etc/apt/sources.list.d/iwos-panel.sources; mkdir parts; ln -s $source parts/
backups=/var/backups/iwos-panel
serve forged; refused "InRelease" refresh
cp -r 0.0.3 tampered; sed -i 's/^Size: ./Size: 9/' tampered/Packages
serve tampered; refused "Packages" refresh
cp -r 0.0.3 swapped; cp "forged/iwos-panel_0.0.3_$arch.deb" swapped/
serve swapped; refresh >/dev/null; fails apt-get upgrade -y -q; [ "$(iwos-panel version)" = 0.0.2 ]
serve 0.0.3; refresh >/dev/null
want 0.0.3 "$(apt-cache policy iwos-panel)"
mv $backups $backups.off; touch $backups
refused "isn't updated" apt-get upgrade -y -q; [ "$(iwos-panel version)" = 0.0.2 ]
want "Running and answering" "$(iwos-panel status)"
rm $backups; mv $backups.off $backups
for i in 1 2 3 4 5 6; do touch "$backups/before-update-2020010$i-000000.tar.gz"; done
o=$(apt-get upgrade -y -q 2>&1); want "Backing up the panel first" "$o"
[ "$(iwos-panel version)" = 0.0.3 ] && [ "$(cat $data/marker)" = kept ]
[ "$(ls $backups/before-update-* | wc -l)" = 5 ] && [ "$(ls $backups/panel-* | wc -l)" = 1 ]
tar -tzf "$(ls $backups/before-update-* | tail -n 1)" | grep -x data/panel.db >/dev/null
for _ in $(seq 20); do iwos-panel status >/dev/null 2>&1 && break; sleep 1; done
want "Running and answering" "$(iwos-panel status)"
ok "apt upgrade: only what the release key signed, and never without a backup"

# --- backup, removal and coming back
iwos-panel setup --yes --mode tunnel --host $host >/dev/null
iwos-panel backup /root/moved.tar.gz >/dev/null; [ "$(stat -c %a /root/moved.tar.gz)" = 600 ]
want "Running and answering" "$(iwos-panel status)"
want "stays in /var/lib" "$(apt-get remove -y -q iwos-panel 2>&1)"
fails curl -sS -m 3 http://127.0.0.1:8080/
[ "$(cat $data/marker)" = kept ]
apt-get install -y -qq iwos-panel >/dev/null 2>&1
for _ in $(seq 20); do curl -fsS http://127.0.0.1:8080/healthz 2>/dev/null && break; sleep 1; done
want "Running and answering" "$(iwos-panel status)"
want "Kept: /var/lib/iwos-panel" "$(apt-get purge -y -q iwos-panel 2>&1)"
[ "$(cat $data/marker)" = kept ] && [ ! -e /etc/iwos-panel ] && [ ! -e $source ]
ok "removal keeps the data, and installing again brings the panel back"

# --- a server that has only the source, as in the README
curl -fsSLo $source https://localhost:9900/releases/latest/download/iwos-panel.sources
refresh >/dev/null
want "sudo iwos-panel setup" "$(apt-get install -y -q iwos-panel </dev/null 2>&1)"
apt-get install -y -qq --allow-downgrades "/root/w/0.0.2/iwos-panel_0.0.2_$arch.deb" >/dev/null 2>&1
o=$(apt-get upgrade -y -q 2>&1); [ "$(iwos-panel version)" = 0.0.3 ]
if grep -q "Backing up" <<<"$o"; then echo "a backup without a panel"; false; fi
ok "installs with apt alone, and updates a panel that was never set up"

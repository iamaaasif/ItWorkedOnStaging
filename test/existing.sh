#!/usr/bin/env bash
# A server as somebody left it: a cluster and a single app under one person's
# PM2, and a service. Runs in a test container with Node.js in /opt/node.
set -e
systemctl stop oldsite 2>/dev/null || true
id ann >/dev/null 2>&1 || useradd -m ann
pkill -9 -u ann || true
rm -rf /home/ann/shop /home/ann/shop.git /home/ann/.pm2 /srv/oldsite /var/log/oldsite.log
runuser -u ann -- bash -e <<'E'
export HOME=/home/ann PATH=/opt/node/bin:$PATH GIT_AUTHOR_NAME=a GIT_AUTHOR_EMAIL=a@b GIT_COMMITTER_NAME=a GIT_COMMITTER_EMAIL=a@b
cd /home/ann
mkdir shop && cd shop && git init -q -b main
cat > app.js <<'J'
const v = require('fs').readFileSync(__dirname + '/built', 'utf8').trim()
if (v === 'crash') { console.error('no such setting'); process.exit(1) }
console.log('up ' + v)
require('http').createServer((q, s) => { console.log('asked'); s.statusCode = v === 'sick' ? 500 : 200; s.end(v) }).listen(+process.env.PORT)
J
echo '{"name":"shop","scripts":{"build":"cp version built && echo built with $SHOP_KEY"}}' > package.json
echo '{"name":"shop","lockfileVersion":3,"packages":{}}' > package-lock.json
printf 'built\n' > .gitignore
echo one > version; echo one > built
git add -A; git commit -qm one; cd ..; git clone -q --bare shop shop.git; git -C shop remote add origin /home/ann/shop.git; git -C shop push -q -u origin main
SHOP_KEY=k1 PORT=3401 node /opt/pm2/node_modules/pm2/bin/pm2 start shop/app.js --name shop -i 2 >/dev/null
cd shop; PORT=3402 node /opt/pm2/node_modules/pm2/bin/pm2 start app.js --name single >/dev/null
E
mkdir -p /srv/oldsite
cat > /srv/oldsite/server.js <<'J'
console.log('site up'); require('http').createServer((q, s) => s.end('site')).listen(3403)
J
printf '[Service]\nWorkingDirectory=/srv/oldsite\nExecStart=/opt/node/bin/node server.js\nUser=ann\nRestart=always\n' > /etc/systemd/system/oldsite.service
systemctl daemon-reload; systemctl restart oldsite; sleep 2

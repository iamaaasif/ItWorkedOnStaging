#!/usr/bin/env bash
# Puts Node.js and PM2 into a test container, for the apps that ran before the
# panel: test/node.sh <container>
set -euo pipefail
cd "$(dirname "$0")/.."
[ -d bin/pm2/node_modules/pm2 ] || npm install --silent --no-audit --no-fund --prefix bin/pm2 pm2@6 >/dev/null
docker exec "$1" test -d /opt/pm2 || docker cp -q bin/pm2 "$1:/opt/pm2"
docker exec "$1" test -d /opt/node || docker run --rm --entrypoint tar node:22-slim -C /usr/local -c bin lib | docker exec -i "$1" sh -c 'mkdir -p /opt/node && tar -C /opt/node -x'

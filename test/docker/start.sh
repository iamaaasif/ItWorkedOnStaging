#!/bin/bash
# Starts the stand-in app by hand, the way a server had it before the panel.
# Everything of an earlier run goes away first.
cd /; docker rm -fv $(docker ps -aq --filter label=com.docker.compose.project=shop) 2>/dev/null; docker volume rm shop_pg-data shop_files 2>/dev/null; docker network rm shop_default 2>/dev/null
rm -rf /opt/shop /var/lib/iwos-agent/docker/shop; id shopper >/dev/null 2>&1 || useradd -m shopper; mkdir /opt/shop; cp /root/docker/{compose.yml,init.sh} /opt/shop/; chmod 755 /opt/shop/init.sh
cat > /opt/shop/.env <<'X'
# Set by hand
DB_PASSWORD=it-is-secret
DATABASE_URL=postgres://shop:it-is-secret@postgres/shop

GREETING="Hello $$there"  # shown on every page
X
chown -R shopper: /opt/shop; chmod 640 /opt/shop/.env
cd /opt/shop && export SHOP_REGISTRY=127.0.0.1:5000/shop SHOP_TAG=$1 && docker compose up -d --wait --wait-timeout 90 postgres && docker compose run --rm -T migrate && docker compose up -d

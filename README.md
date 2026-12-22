# ItWorkedOnStaging

An internal panel that manages many servers from one place. One Go binary serves the dashboard, and a small Go agent runs on each server.

## What works today

- **Servers:** attach any Ubuntu 22.04 or 24.04 server with one command. Live CPU, memory, disk and network; start, stop and restart of an allowed list of services.
- **Node.js apps:** deploy from Git with live build output, a health check before traffic switches, no downtime, and rollback to any of the last five releases. Each app runs as its own Linux user.
- **Env vars:** grouped by product, with production and staging kept apart. Shared and per-app values, encrypted secrets, `.env` import, history and undo.
- **Files:** browse, search and download per app, and edit what is in `shared/`. Values in `.env` files stay hidden. Deleted files wait 7 days in a trash.
- **DigitalOcean:** lists droplets, App Platform apps and managed databases. App Platform apps can be deployed, restarted and rolled back.
- **Two-step confirmation** on every destructive action, and an audit log that can only be added to.

Not built yet: domains, Cloudflare DNS and SSL, backups, WordPress and PHP, creating or resizing droplets, alerts by email or chat, webhooks for deploy on push, and more than one user.

## Install

Build it (Go 1.27, Node 22 or newer):

    make

Copy it to the machine that will run the panel, as root:

    mkdir -p /opt/iwos-panel
    cp bin/* /opt/iwos-panel/
    cp deploy/iwos-panel.service /etc/systemd/system/
    echo 'IWOS_AGENT_HOST=panel.example.com' > /etc/default/iwos-panel
    systemctl daemon-reload && systemctl enable --now iwos-panel
    journalctl -u iwos-panel | grep code=

Open the panel, enter that setup code, and create the owner account with 2FA.

The panel uses two ports:

| Port | For | Who needs to reach it |
| --- | --- | --- |
| `127.0.0.1:8080` | The dashboard | Only your HTTPS proxy. Signing in needs HTTPS, and the proxy must pass the original `Host` header. |
| `:8443` | Agents | Your servers, **directly**. Agents check the panel's own certificate, so a proxy such as Cloudflare's orange cloud can't sit in front. |

Keep the dashboard off the open internet: put it behind Cloudflare Access or a VPN, or set `IWOS_ALLOW`.

### Settings

| Variable | Default | |
| --- | --- | --- |
| `IWOS_AGENT_HOST` | required | Name or address the servers use to reach the panel |
| `IWOS_AGENT_LISTEN` | `:8443` | Where the panel listens for agents |
| `IWOS_AGENT_PORT` | same port | If agents reach it on another port |
| `IWOS_LISTEN` | `127.0.0.1:8080` | The dashboard |
| `IWOS_DATA` | `data` | Database, keys and certificates |
| `IWOS_AGENT_DIR` | `bin` | Folder with the agent binaries |
| `IWOS_ALLOW` | everyone | Addresses that may open the dashboard, such as `203.0.113.4,10.0.0.0/8` |
| `IWOS_TRUST_PROXY` | nobody | Proxies whose client address header is believed |
| `IWOS_MASTER_KEY_FILE` | `master.key` in the data folder | Keep the key apart from the database if you can |

**Back up the data folder.** Without `master.key` the stored secrets can't be read, and whoever holds both the key and the database can read them. Without the `pki` folder every server has to be attached again.

### DigitalOcean token

Make a custom-scoped token with `app:read`, `app:update`, `database:read` and `droplet:read`, and no delete scopes. Paste it under Settings.

## How apps run

An app must listen on the `PORT` env var. Each app has two neighbouring ports, starting at 4100. A deploy starts the new release on the free one, checks it, then points nginx at it.

Until domains are built in, add your own nginx site on the server for each app:

    server {
      listen 80;
      server_name app.example.com;
      location / {
        proxy_pass http://iwos_my-app;   # iwos_ plus the app's name
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
      }
    }

Files that must survive a deploy, such as uploads, belong in `shared/`.

## Safety rules in the code

- The agent dials out to the panel over mutual TLS. It accepts a fixed list of typed operations and has no "run this command".
- Removing something takes a preview of what goes, then the typed name, and a 2FA code for the serious ones. If the thing changes in between, the preview has to be made again.
- The DigitalOcean client can only send GET and POST, so it can't delete an app, a database or a droplet.
- Detaching a server leaves the server and its apps running.

## Working on it

    make test   # unit tests
    make e2e    # attaches, deploys, breaks and restores on a real Ubuntu 24.04 in Docker (needs root)
    make dev    # panel plus the UI with hot reload

`IWOS_KEEP=/some/folder make e2e` holds the test system up for a look around, until a file named `stop` appears in that folder.

| Folder | |
| --- | --- |
| `cmd/` | The two binaries |
| `internal/panel` | API, database, jobs, confirmation, DigitalOcean |
| `internal/agent` | What runs on each server |
| `internal/wire` | The protocol between them |
| `web/` | React UI, embedded in the panel |

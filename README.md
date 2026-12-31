# ItWorkedOnStaging

An internal panel that manages many servers from one place. One Go binary serves the dashboard, and a small Go agent runs on each server.

## What it does

- **Servers:** attach an Ubuntu 22.04 or 24.04 server with one command, or create a DigitalOcean droplet that attaches itself. Live CPU, memory, disk and network, and [how they were](#usage-history) over the past year. Install Nginx, PHP 8.1 to 8.5, MariaDB and Redis. Firewall, SSH with keys only, automatic security updates, swap, time zone, the SSH port, restarts. Droplet snapshots, and the backups DigitalOcean makes itself. Tags on servers and apps to filter by.
- **Existing servers:** see [below](#servers-that-already-run-something).
- **Apps:** Node.js, WordPress, PHP and static sites. Apps from Git build into releases, switch over without downtime and roll back to any of the last five. Each app runs as its own Linux user. Scheduled commands per app. A PM2 ecosystem file can fill in a new Node.js app; it is read in the browser, never run.
- **Docker apps:** see what runs in Docker, with state, memory, ports and logs, and restart it. Deploy a version of a Compose app, go back, change its env vars and compose file, look into its databases, back it up with its volumes and databases, and bring it up on another server. See [below](#docker-apps).
- **Domains:** the panel makes the Cloudflare record and a Let's Encrypt certificate, and renews it. Redirects, password protection, hiding from search engines, wildcard names. A record that exists already is never replaced without a confirmation.
- **Databases:** MariaDB on the server, or a database and user of its own on a DigitalOcean managed MySQL or PostgreSQL cluster, over TLS. The login goes into the app's env vars. Look through tables and rows and run read-only SQL, as the app's own database user. A statement that changes something is confirmed in two steps and backed up first. See [dangerous SQL](#dangerous-sql).
- **Backups:** files and databases, encrypted, to Cloudflare R2, DigitalOcean Spaces, Amazon S3 or another S3 service. Schedules and retention per app, restore over the live app or as a copy next to it, bring an app back after its server is gone, downloads as zip and SQL. Mailboxes and a server's own settings (Nginx, PHP, databases, SSH, firewall, certificates, package list) have schedules too; settings are for downloading, and are never put back by themselves. The panel backs itself up too.
- **Mail:** domains, mailboxes, aliases, size limits, outgoing queue and live log, with Postfix, Dovecot and Rspamd. Checks MX, SPF, DKIM, DMARC, reverse name, port 25 and blocklists, and writes the records to Cloudflare. Or only sending through a provider.
- **Break-in protection:** fail2ban for SSH, website and WordPress logins, scanners and mail, with a list of blocked addresses, blocking and unblocking.
- **Products:** group apps, App Platform apps and database clusters, with production and staging.
- **Env vars:** grouped by product, with production and staging kept apart. Shared and per-app values, encrypted secrets, `.env` import, history and undo. Backed up with every app backup and as an encrypted file to download, and restored on their own from either. See [below](#backing-up-env-vars).
- **Files:** browse, search, edit with syntax highlighting, upload files up to 10 GB, download folders as zip, unpack zips, see pictures. Values in `.env` files stay hidden. Deleted files wait 7 days in a trash. The rest of a server, and the inside of containers, can be [looked through and downloaded](#files-of-a-server).
- **Uptime:** the panel opens your sites now and then and tells you when one stops answering. See [below](#uptime).
- **DigitalOcean:** droplets, App Platform apps and managed databases. App Platform apps show their size and health, can be deployed, restarted and rolled back, with live logs and a console, and are never deleted. Clusters show which apps use them and the backups DigitalOcean keeps.
- **Alerts** by Discord or email when a server goes offline, a site is down, a disk fills up, or a deploy, backup or certificate fails. Also a message each time [an app is updated](#messages-about-updates), however that was done.
- **Two-step confirmation** with a 2FA code on every destructive action, and an audit log that can only be added to.

Not built: deploy on push, a web terminal on servers, webmail, building Docker images, attaching a cluster to an App Platform app, moving existing sites or mailboxes into the panel, managed clusters other than MySQL and PostgreSQL, deleting snapshots, resizing droplets.

## Servers that already run something

The agent looks around before it does anything. If it finds websites, a control panel, apps, databases or mail, it starts **watch-only**: it shows what it found and refuses every change, whatever the panel asks. Allowing changes takes a two-step confirmation on the server's page.

| | Fresh Ubuntu server | Existing Ubuntu server, changes allowed | Watch-only, or another system |
| --- | --- | --- | --- |
| Live numbers, services, what is installed | Yes | Yes | Yes |
| List of sites, apps, databases, mail found there | Yes | Yes | Yes |
| Look into [databases](#looking-into-databases) that were there before | Yes | Yes | Yes |
| New Node.js apps, databases, backups of those apps | Yes | Yes, on local ports | No |
| New WordPress, PHP and static sites | Yes | Only where Nginx is the web server | No |
| Docker apps that were there before: state, logs, env var names, compose file | | Yes | Yes |
| Docker apps: restart, deploy, change, back up, restore, and new ones | Yes | Yes | No |
| Domains, on ports 80 and 443 | Yes | Where Nginx or [Caddy](#servers-with-caddy) is the web server, next to the sites it has. Beside OpenLiteSpeed (CyberPanel) or Apache the panel leaves those ports alone | No |
| Mail server | Yes | Not where other mail software is set up | No |
| Firewall | Yes | Only if it's off or already `ufw`; ports in use are pointed out first | Shown |
| fail2ban | Yes | Yes; rules set up by hand stay | Shown |
| Websites, SSL and mailboxes in CyberPanel, through its API | | Once connected | Once connected |
| Deploying, editing or backing up the sites that were there before | | No, they are only listed | No |

### Team

The owner invites people under **Settings, Team**, and gives each a role. An invitation is a link that works once, for 3 days. Everyone picks their own password and has their own 2FA, and the audit log names them.

| | Viewer | Developer | Admin | Owner |
| --- | --- | --- | --- | --- |
| See servers, apps, logs, domains, backups, activity, and an app's files with `.env` values hidden | Yes | Yes | Yes | Yes |
| Deploy, go back a version, restart, download an app's files | | Yes | Yes | Yes |
| Change anything else, see secrets and database content, delete | | | Yes | Yes |
| Team, connected accounts, alerts, backup storage | | | | Yes |

- A change of role works at once, and removing somebody signs them out at once.
- **Everything, or some servers and products.** With **Change access** or in the invitation you can limit somebody to the servers and products you tick. A server brings everything on it. A product brings its apps wherever they run, with their domains, databases, backups and env vars, the Docker apps assigned to it, and the App Platform apps linked to it, but not the servers. Setting up a new app needs both its server and its product. What is outside looks as if it didn't exist, also in the activity, the jobs and the alerts. Attaching servers, making products, the connected accounts, alerts, and replacing DNS records that the panel didn't make stay with people who aren't limited.
- A limit is about what the panel shows and does. Code that a developer deploys can still do on a server what its Linux user can.
- If the panel only opens from certain addresses, add theirs with the invitation or under **Who can open the panel**. Somebody who is kept out sees the address to send you. An address that came with an invitation goes when that person is removed.
- Lost password or phone: remove the person and invite them again. There is one owner, who gets back in with [`sudo iwos-panel reset-login`](#looking-after-it).

### Backing up env vars

| | Covered by |
| --- | --- |
| A wrong change | **History** on the Env vars tab, or **Earlier versions** for a Docker app |
| Going back to an app's settings of a certain day | Every backup of an app keeps its env vars from then. Under Backups, **Env vars only** puts them back. For a Docker app `.env` is part of the backup |
| Losing the panel | The panel's daily backup of itself holds all env vars |
| A copy you keep yourself, or take to another panel | **Back up** on the Env vars tab: one encrypted file (AES-256, key from your passphrase through Argon2id), after a 2FA code |

- A restore first shows which names change, then asks for the app's name and a 2FA code. It never shows values.
- If the panel looks after the app's database, the database login stays as it is. `PORT`, `HOST` and the version of a Docker app stay too.
- Shared env vars of a product have a file of their own. They aren't in the backups of its apps.
- On a watch-only server a Docker app's env vars can be downloaded, with the same 2FA code that shows them. Restoring needs changes to be allowed.
- Without its passphrase a file can't be opened, by the panel either.

### Servers with Caddy

If Caddy already serves the web, it stays in charge. The panel sends domains through it to Node.js apps, Docker apps, other local ports and redirects. WordPress, PHP and static sites need a server with Nginx.

- **What changes in your files:** the Caddyfile gets one `import` line at the end. The panel's sites are files of their own in `/etc/caddy/iwos`. The line goes away with the last of them.
- **If something is wrong:** a second Caddy process checks each change before the running one hears of it. If the check fails, the files go back to what they were and the sites don't notice. A name that the Caddyfile already serves is refused.
- **Certificates:** for a record in Cloudflare the panel gets the certificate, as with Nginx. For a record you set yourself, Caddy gets it.
- **What it needs:** Caddy running as the service `caddy`, with a Caddyfile. That is how Ubuntu's and Caddy's own packages set it up. Caddy in a container, or set up through its API or JSON, is left alone.
- A deploy or a change to a domain reloads Caddy. Requests under way finish, on every site. Under heavy load Caddy itself can drop a few connections that open in that very moment (measured without the panel: about 1 to 3 per reload at 1,700 new connections a second).
- As it is a reload of the whole Caddyfile, edits to the Caddyfile that you saved but didn't load yet go live with it.
- If something replaces the whole Caddyfile, such as a setup script, the line is gone and so are the panel's domains. The server's page says so, and the next deploy or change to a domain puts it back.
- fail2ban's rules for websites read Nginx's logs, so they don't cover sites behind Caddy.

### Servers with CyberPanel

Such a server has a CyberPanel tab. Connect it there once, with your 2FA code and the API token of CyberPanel's `admin` (Users, API Access). From then on the panel asks CyberPanel to make the changes, and never edits its files. The server can stay watch-only for everything else. The agent calls CyberPanel on the server itself, accepts only the certificate CyberPanel has on disk, and keeps the token there in a file only root can read. The panel doesn't store it. Disconnect removes it.

| Through CyberPanel's API | |
| --- | --- |
| In the panel | List websites, child domains and mailboxes. Add a website or child domain. Issue SSL. Add a mailbox, change its password. Delete any of these, with the two-step confirmation and a 2FA code |
| The API has it, the panel doesn't use it yet | Databases, DNS records in CyberPanel, mail forwarding, DKIM, PHP version, WordPress installs, backups, packages and users, suspending a site |
| Not possible | Working while `admin` has two-factor sign-in in CyberPanel 3, since the API wants a new code with every request. Using any other account than `admin`. A token that may do only some things: it is all or nothing. Getting a deleted site or mailbox back. Passwords with `;`, `\|`, `$`, a backtick, `&&` or `...` |

CyberPanel says yes to some things that didn't work, so the agent looks afterwards whether the certificate is a trusted one and whether a deleted site is gone. On 2.x the token isn't shown. It is made from admin's password there, so enter that; only the token is kept, and it changes with the password.

### Small servers (512 MB)

Before an install or a build, the agent gives a server with less than 1.5 GB of memory and no swap a 2 GB swap file, once, and says so in the log. Builds may only use the memory that is free at that moment, plus swap, so a build that is too big stops by itself instead of taking the sites down with it.

## Install

You need an Ubuntu 22.04 or 24.04 server of its own for the panel; the smallest droplet will do. For a web address, point a name such as `panel.example.com` at it first (in Cloudflare: DNS only, the grey cloud).

On the server:

    sudo curl -fsSLo /etc/apt/sources.list.d/iwos-panel.sources https://github.com/iamaaasif/ItWorkedOnStaging/releases/latest/download/iwos-panel.sources
    sudo apt update && sudo apt install iwos-panel
    sudo iwos-panel setup

This needs a public repository with a release in it. If it is private, copy the `.deb` to the server and install that with `sudo apt install ./iwos-panel_*_amd64.deb`; the package brings the apt source along, and `apt update` complains about it until there is a public release.

Setup asks for the address and who may open the panel, gets a Let's Encrypt certificate, starts everything and prints a setup code. Open the address, enter the code, and create the owner account with 2FA. Without a web address, setup can leave the panel reachable through SSH only.

| Port | For | Who needs to reach it |
| --- | --- | --- |
| 443 | The dashboard | Everyone, so that Let's Encrypt can check the name. The panel itself turns away addresses that aren't on your list. Not used in the SSH-only setup |
| 8443 | Agents | Your servers, **directly**. Agents check the panel's own certificate, so a proxy such as Cloudflare's orange cloud can't sit in front |

### Looking after it

| Command | |
| --- | --- |
| `sudo iwos-panel status` | Whether it runs, and where to open it |
| `sudo apt update && sudo apt upgrade` | Update the panel with the rest of the server. It backs up first, and if that fails the panel stays as it is. The newest five of these backups are kept |
| `sudo iwos-panel setup` | Change the address or who may open it |
| `sudo iwos-panel reset-login` | You forgot the owner's password or lost the phone: gives a link that works once, for 30 minutes, to set a new password and 2FA. It also shows the email. Everything else stays, and the owner is signed out elsewhere |
| `sudo iwos-panel token` | Only if this repository is private: save a GitHub token for updates. Fine-grained, only this repository, `Contents: Read-only` |
| `sudo iwos-panel update` | The same for the panel alone |
| `sudo iwos-panel backup` | Save data and settings in `/var/backups/iwos-panel`. The panel is off for a few seconds. The file opens everything, so keep it like a password |
| `sudo iwos-panel restore FILE` | Put a backup back, here or on a new server |
| `sudo apt remove iwos-panel` | Take the panel off. Its data stays, and your servers and apps keep running |

An update restarts the panel, which interrupts deploys and backups that are running at that moment.

### Making a release

Once: make a key with `openssl rand -base64 32`, keep a copy in a password manager, and add it to this repository as the Actions secret `IWOS_RELEASE_KEY`. Then for each version: Actions, Release, Run workflow, and enter a number such as `1.0.0`. Only people who can write to the repository can start it, and pull requests from outside never get the key.

**Without GitHub Actions**, on any Ubuntu 22.04 or 24.04 computer with an Intel or AMD processor and 2 GB of memory:

    sudo apt install -y curl ca-certificates unzip xz-utils
    bash release.sh 1.0.0

It downloads Go and Node into a temporary folder, builds, asks for the same release key (it stays invisible and isn't kept), and leaves the packages in `dist/`. Then either:

- copy the `.deb` and its `.sig` to the panel's server, side by side, and run `sudo iwos-panel update --file iwos-panel_1.0.1_amd64.deb`; or
- publish them by hand, so that `apt` finds them: on GitHub, Releases, Draft a new release, tag `v1.0.1`, and attach **every** file in `dist/`. Always leave the newest version marked as the latest release.

The release is also the apt repository: `InRelease` and `Packages` describe the packages next to them, so a release without them breaks `apt update` for every panel.

With Go 1.27 and Node 22 or newer installed, `make deb VERSION=1.0.0` does the same, with the key in `~/.config/iwos/release.key`.

### Who can reach the dashboard

The panel doesn't start until you say who may open it. Set one of these, or both, and then a visitor has to pass both:

- `IWOS_ALLOW`, a list of your addresses, such as those of your office or VPN. The owner can add more in the panel, under Settings. Behind a Cloudflare Tunnel or proxy also set `IWOS_TRUST_PROXY` to the proxy's address, or every visitor seems to come from the proxy. Don't list the proxy's own address in `IWOS_ALLOW`: that would let everyone in who comes through it.
- `IWOS_ACCESS_TEAM` and `IWOS_ACCESS_AUD`, for Cloudflare Access. The panel checks the signature Access puts on each request, so going around Access doesn't work.

`IWOS_ALLOW=0.0.0.0/0,::/0` lets everyone reach the login page, if you really want that.

### Settings

Setup writes them to `/etc/default/iwos-panel`. After a change by hand: `sudo systemctl restart iwos-panel`.

| Variable | Default | |
| --- | --- | --- |
| `IWOS_AGENT_HOST` | required | Name or address the servers use to reach the panel |
| `IWOS_HTTPS_HOST` | | Serve the dashboard on port 443 under this name, with a certificate from Let's Encrypt |
| `IWOS_AGENT_LISTEN` | `:8443` | Where the panel listens for agents |
| `IWOS_AGENT_PORT` | same port | If agents reach it on another port |
| `IWOS_LISTEN` | `127.0.0.1:8080`, or `:443` with a name | The dashboard. For a proxy of your own in front; it must use HTTPS and pass the original `Host` header |
| `IWOS_DATA` | `data` | Database, keys and certificates |
| `IWOS_AGENT_DIR` | `bin` | Folder with the agent binaries |
| `IWOS_ALLOW` | required, unless Access is set | Addresses that may open the dashboard, such as `203.0.113.4,10.0.0.0/8` |
| `IWOS_ACCESS_TEAM` | | The name before `.cloudflareaccess.com` |
| `IWOS_ACCESS_AUD` | | The Application Audience tag of the Access application |
| `IWOS_TRUST_PROXY` | nobody | Addresses of proxies that pass on Cloudflare's `CF-Connecting-IP` header |
| `IWOS_MASTER_KEY_FILE` | `master.key` in the data folder | Keep the key apart from the database if you can |

The panel needs to reach the internet over HTTPS: Cloudflare, Let's Encrypt, DigitalOcean, your storage, and GitHub once to download restic.

### The release key

Every release is signed, and agents and the `update` command only accept what is signed with the key they were built with. The key that signs the apt repository is made from it, so there is nothing else to keep. So a broken-into panel can't push its own program to your servers. Always build with the same key. `make deb` uses the one in `~/.config/iwos/release.key` and makes it if there is none (`IWOS_RELEASE_KEY_FILE` puts it elsewhere). If the key is lost, install the next package with `apt`, then stop `iwos-agent` on each server and attach it again with a new install command from its page.

### Tokens

Paste these under Settings. Each needs a 2FA code, is stored encrypted and is never shown again.

**DigitalOcean**, a custom-scoped token:

| For | Scopes |
| --- | --- |
| Seeing everything, App Platform deploys | `app:read`, `app:update`, `database:read`, `droplet:read` |
| The console of App Platform apps | `app:access_console` |
| Databases on managed clusters | `database:create`, `database:update`, `database:view_credentials` |
| Creating, snapshotting and destroying droplets | `droplet:create`, `droplet:update`, `droplet:delete`, `image:create`, `snapshot:read`, `ssh_key:read`, `regions:read`, `sizes:read`, `actions:read` |

Leave out the delete scopes of apps and databases.

**Cloudflare**, an API token with `Zone: Read` and `DNS: Edit` on the zones you want here. `Zone Settings: Read` is optional and lets the panel warn about a weak SSL mode.

**Backup storage**, a key that can read and write one bucket, added under Backups.

### If the panel is lost

The first backup destination also gets a daily backup of the panel itself: database, keys and certificates. It opens with the **recovery key** shown under Backups, so keep that key in a password manager. To bring the panel back, install the package on a new server and, before `iwos-panel setup`, as root:

    export RESTIC_PASSWORD='the recovery key' AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
    restic -r s3:https://ENDPOINT/BUCKET/panel restore latest --target /tmp/panel
    mkdir -p /var/lib/iwos-panel
    cp -r $(dirname $(find /tmp/panel -name panel.db))/* /var/lib/iwos-panel/
    chmod -R go-rwx /var/lib/iwos-panel && rm -r /tmp/panel

Then run setup with the same name as before, point that name at the new server, and the servers reconnect by themselves. The region goes in `AWS_DEFAULT_REGION` if the storage needs one.

## How apps run

An app must listen on the `PORT` env var. Each app has two neighbouring ports, starting at 4100. A deploy starts the new release on the free one, checks it, then points nginx at it.

If the agent is killed or the server loses power during a deploy, the release that was live stays live, and the agent clears up the unfinished one when it is back.

Files that must survive a deploy, such as uploads, belong in `shared/`.

## Apps that were there before

The tab "Node.js and services" of a server lists what runs under PM2, for every user who has one, and your own systemd services. The panel leaves them where they are.

- Restart, start and stop. Stopping asks for the app's name first. "Reload" shows for an app in PM2's cluster mode, which then keeps answering, and for a service that has a reload of its own. After each the panel waits a few seconds and says so if the app doesn't stay up.
- Logs, live and as a download. "Empty the log" does what `pm2 flush` does for one app, after a second confirmation. Services that log to the server's journal have nothing to empty: the journal is one for all of them.
- Updates: an owner or admin saves the folder, the commands (the panel suggests them, such as `git pull --ff-only`, `npm ci`, `npm run build`), what to do after and a health check, with a 2FA code. Developers can then press Update. The commands run as whoever owns the folder. If something fails in a Git folder, the commit from before comes back, unless a file that somebody changed on the server is in the way.
- The agent talks to PM2 over its own socket. It never starts a PM2, and `pm2 list` over SSH shows the same.

On a watch-only server you can look at them and read the logs, nothing more. Apps in Docker are on the Docker tab.

## Looking into databases

The Databases tab of a server shows PostgreSQL, MySQL, MariaDB and MongoDB that run directly on it, whoever installed them. Those in Docker are on the Docker tab. It is for the owner and admins, and works on a watch-only server. Looking only ever reads; [changes and backups](#changing-and-backing-them-up) are separate.

| | How the agent gets in |
| --- | --- |
| PostgreSQL | Over its socket file as the server's `postgres` user, which the default setup lets in |
| MySQL, MariaDB | Over its socket file as `root`, or with the login in `/root/.my.cnf`, `/etc/mysql/debian.cnf` or CyberPanel's file |
| MongoDB 3.6 or newer | Without a login if it doesn't ask for one |

If a database wants another login, press **Enter login**. A user that can only read is enough. The panel tries the login first, keeps it encrypted and sends it to that server's agent with each request.

- PostgreSQL, MySQL and MariaDB get a read-only session and take read-only SQL, with the same limits as [in Docker](#docker-apps).
- MongoDB has no read-only session, so the agent can only send it commands that read. Documents can be searched by field or with a filter in MongoDB's own language, as JSON. `$where` and other operators that run JavaScript are refused, and there is no box for commands or aggregations.
- MongoDB that accepts only TLS connections can't be opened yet.

### Slow queries

Below the tables, **Slow queries** shows what runs in a database right now, and which queries take the most time, in all or each. The panel only reads numbers that the database keeps itself and turns nothing on. If there are none, it says what would give them.

| | Where it comes from |
| --- | --- |
| PostgreSQL | The extension `pg_stat_statements`. It has to be in `shared_preload_libraries`, which takes a restart, and be created in the database |
| MySQL | `performance_schema`, on by default |
| MariaDB | `performance_schema`, off by default. It takes some memory |
| MongoDB 4.4 or newer | The last lines of its log, where it notes what takes longer than 100 ms. The login needs the role `clusterMonitor` |
| MongoDB before 4.4 | Its profiler, while that is on |

The list has no values from the queries. What runs right now is shown with them.

### Changing and backing them up

Both work for databases in Docker and for those directly on a server, once the server isn't watch-only.

**Backups** press the button next to a database, or give it a schedule under Backups. PostgreSQL, MySQL and MariaDB are dumped with the tools of the database itself, so a backup is from one moment in time. MongoDB is read collection by collection, with its indexes, and written in the format of `mongodump`. Everything goes encrypted to your backup storage. A restore either replaces the database, after making a backup of how it is now, or makes a new one next to it, also from a backup of another database of the same kind. The download is an SQL file, or a zip for MongoDB that `mongorestore` reads.

**Changes** take one statement: `INSERT`, `UPDATE`, `DELETE`, `TRUNCATE`, or a change to a table. For MongoDB a form adds, changes or removes documents, or removes a collection. You see how many rows or documents it hits, type what it does and enter a 2FA code. The panel makes a backup first and doesn't go on if that fails. Dropping a database isn't possible, and neither is reaching another database, the database's own tables, files or programs.

- A PostgreSQL database is restored beside the live one and then takes its place, so a failed restore leaves everything as it was. MySQL is tried in a copy first, but the tables are empty while the real one is filled. MongoDB is empty while it is filled too. If that fails, the backup made just before goes back.
- Both need free disk space of about the size of the database, on the server. The agent checks.
- A MongoDB backup isn't from one single moment if something writes meanwhile. Its users belong to the whole server, so they aren't in the backup of one database.
- PostgreSQL statements run as the owner of the table, not as an administrator. In MySQL and MongoDB they run with the login that the panel found or that you entered.

## Files of a server

The Files tab of a server and of a Docker app looks through folders, shows text files and downloads files and whole folders as a zip. It is for the owner and admins, takes a 2FA code before it shows what is in a file, and works on a watch-only server, as it never writes.

- On a server, Ubuntu's own folders, such as `/etc`, `/usr` and the rest of `/var` next to `/var/www`, aren't in the list. Typing the path of one still opens it.
- Inside a container you see what the container sees, also when its image has no shell. The container has to run.
- These stay closed: the panel's and the agent's own data, the files with the server's password hashes, private keys, and what isn't really a file, such as `/proc`. Other files can hold secrets too, such as `.env`, so be careful whom you make an admin.
- A folder download is made while it is sent and needs no space on the server. One runs at a time per server, up to 10 GB and 300,000 files. What had to be left out is listed in the zip.
- Links are shown and not followed into other places by a download.
- To change files, use the Files tab of an app that the panel made.

## Messages about updates

With Discord or email set up under Settings, you get a message each time an app is updated, for example by a push that a pipeline puts on the server. It has the branch, the first line of the commit message and its author where they are known. The activity log keeps it too, and the overview shows an update that went wrong for a day, or until the next one.

- **On App Platform:** when a deploy goes live or fails. The panel asks DigitalOcean each minute, for which a token with `app:read` is enough. Restarts, scaling and maintenance aren't updates.
- **On a server:** for apps under PM2 or systemd, also when the server is watch-only. The agent looks at the commit in the app's folder, or in one above it, every 20 seconds. It then waits for the app to run for a minute and says so, or says that it stopped or keeps restarting, and later that it runs again. If the app isn't restarted within 15 minutes, the message says that.
- **Without Git,** such as where a pipeline copies the files, the agent goes by the size and time of the code files, so the message can't name a commit. Folders like `node_modules`, `uploads`, `data` and `logs` don't count.
- In a Git copy only a new commit counts. A file that somebody edits on the server itself gives no message, so this is no protection against intruders.
- Containers and PHP sites aren't covered.

## Uptime

Under Uptime, add an address or pick from your domains, and how often to look: every minute to every hour. The panel opens it as a visitor would. An answer of 400 or higher, a certificate that isn't valid, no answer within 15 seconds, or a page without the text that you gave means it is down.

- After a failure the panel looks again half a minute later. Only a second failure counts as an outage and sends an alert, and another one follows when the site is back.
- A certificate that ends within 7 days gives an alert too, whoever made it.
- The history keeps 100 days of answers and a year of outages.
- The panel looks from its own server. While that is off nobody looks, and that time counts neither as up nor as down.
- Only addresses on the public internet can be checked, so that a check can't be used to look around inside the panel's network.

## Usage history

A server's page shows its CPU, memory, disk and network over 24 hours, 7 days, 30 days or a year, as charts or a table. The panel writes one line every 5 minutes for each server, keeps those for 3 days, one per hour for 100 days and one per day for 2 years. That is about 0.5 MB for a server. The time that a server was offline stays empty.

## Docker apps

The panel uses the Docker and Compose that are on the server. A server without Docker gets nothing extra; the Docker tab has a button that installs Ubuntu's own packages. Images are never built on a server. They come from a registry, where GitHub Actions or something else puts them.

An app from before the panel shows up by itself. Its page reads the compose file and the running containers, and fills in the deploy settings: which variable holds the version, which service migrates the database, which scripts there are. Look them over and save them once. A deploy then

1. pulls the images of the version you enter,
2. runs the migration service, and stops there if it fails, with nothing restarted,
3. replaces the containers that changed, and waits until they and the health address are fine,
4. brings the version from before back if they aren't.

For a versioned app the panel pulls the images that use the version variable and the requested migration image. When the other services are already healthy and no initialization job is required, the panel leaves those services running during a deploy or rollback. On first install Compose starts the dependencies. If a missing dependency or an initialization job requires a full start and the local tag of a running dependency has moved, the panel stops the deploy. Restore the original tag or upgrade that service separately.

If a rollback fails or the agent restarts during a release, the agent checks the app on its next start. It leaves a healthy replacement running. If someone started a different version and only part of the app changed, the agent leaves those containers alone and keeps the recovery record. Finish the replacement and restart the agent to verify it. It also leaves an app alone that was stopped after a failed rollback. Otherwise the agent tries to restore the previous version. The record goes away once a change in the panel brings the app up healthy, or when you stop the app or one of its containers there. If Docker is still starting or recovery fails, check the agent log, fix the underlying problem and restart the agent to retry.

**With your own script.** If something else deploys the app too, such as a GitHub workflow that runs `deploy.sh` on the server, let the panel run the same script. It gets the version as its argument and runs as the owner of the file, so both keep the same notes about versions. A script for going back gets its own button. Both scripts must leave the active Compose services on the intended images. If a deploy script exits successfully but verification fails, the panel tries the configured rollback script once when it knows the previous version and the app changed. It checks the restored release too. A script that exits with an error is responsible for its own recovery.

**How the panel checks a release.** It resolves the active Compose profiles and checks every required replica against its image and Docker health. Use the same profiles in the panel and in the scripts. A temporary container from `compose run` cannot replace a service. A migration run with `--rm` may be absent. Jobs required by `service_completed_successfully` must finish with exit code zero. So may any other service that runs once: one without a restart policy that restarts it, a health check or published ports, which was not running before the release. A configured health address must return HTTP 2xx without a redirect. Three checks two seconds apart must pass with the same containers and no restarts. Allow time for startup plus these checks.

**Looking into its databases.** The Databases tab shows what is in PostgreSQL, MySQL, MariaDB and MongoDB containers, for the owner and admins, as described [below](#looking-into-databases). It works on a watch-only server too, because nothing there is changed: the agent uses the database's own socket in the container, with the login the container was started with. No port is opened, no user is made and nothing runs in the container.

- The database session is read-only, so the database itself refuses writes. Functions that could get around that, such as `set_config` or `pg_terminate_backend`, `SELECT ... INTO` and row locks are refused before that. In PostgreSQL that includes your own functions unless they are marked `STABLE` or `IMMUTABLE`.
- One query runs at a time on a server, stops after 10 seconds, and shows at most 200 rows and 16 MB.
- The login is the container's main one, so it sees rows that row level security hides from the app. A view runs its functions with that login too.
- What is opened and every statement is in the audit log.
- [Changes and backups](#changing-and-backing-them-up) of a single database are separate from looking. PostgreSQL, MySQL and MariaDB that keep their files outside the usual folders, such as Bitnami's images, aren't found.

- Containers are replaced in place, so an app can be off for a few seconds during a deploy.
- If a release fails, what ran before comes back, including services that were stopped at the time.
- Going back changes containers only. What a migration did to the database stays.
- Env vars are the lines of the app's own `.env`, and only there. If the app doesn't come up with a change, the file is put back. The same goes for the compose file.
- A backup holds the app's folder, a dump of each PostgreSQL, MySQL and MariaDB database, and the other volumes. MongoDB is dumped with its users too. Databases in other engines are copied as they lie on the disk. Folders outside the app's own aren't in it; the Backups tab names them.
- Volumes are never deleted, and old images stay until somebody removes them.
- "Look for old images" on the Docker tab lists every image, its size and why it stays. "Remove old images" shows what goes and asks for the server's name and a 2FA code first. These always stay: images of a container, also a stopped one; the last 5 versions of each app that the panel can go back to; the 2 versions before the one in use, for apps that something else deploys; and newer versions that nothing runs yet. An image that didn't come from a registry can't be downloaded again, so removing one takes a 2FA code too. What building images left behind goes with them. Volumes and containers are never touched.
- A registry login is kept by Docker in root's home, as `docker login` does.
- Docker opens published ports past the firewall. Write `127.0.0.1:4000:4000` for one that only the server itself should reach.

## Safety rules in the code

- The agent dials out to the panel over mutual TLS. It accepts a fixed list of typed operations and has no "run this command".
- Removing something takes a preview of what goes, then the typed name and a 2FA code, for every one of them. If the thing changes in between, the preview has to be made again.
- The DigitalOcean client refuses to send any delete except for one droplet, and any change to a cluster except adding a trusted source. So it can't delete an app or a database cluster.
- Restoring over a live app, removing a database and destroying a droplet make a backup first, and stop if that fails.
- Cloudflare records the panel didn't make are left alone unless you confirm. Its own carry a comment.
- The agent dials out, so firewall and SSH changes can't cut it off, and a wrong one can be put right from the panel. A new SSH port is opened next to the old one and checked before the old one closes.
- Agents only install updates signed with your release key.
- The database browser logs in as the app's own user in a read-only session. Reads are in the audit log too.
- Detaching a server leaves the server and its apps running.

## Dangerous SQL

The SQL box has two buttons. **Run** logs in read-only, so the database itself refuses anything that writes. **Run as a change** takes one statement and goes through the two-step confirmation with a 2FA code. It makes a fresh backup of the app first, and stops if that fails.

- `DROP`, `TRUNCATE`, `DELETE`, `UPDATE`, `REPLACE` and `ALTER` that removes or changes something count as dangerous. So does anything the panel can't read, such as `CALL`, `DO` and functions.
- Before a dangerous one runs, the panel names the table, counts the rows that go, says so when that is all of them, and asks you to type the action and the table, such as `DROP orders`.
- An app that is protected refuses dangerous statements until its protection is removed. Production apps start out protected.
- Dropping a database or schema, managing its users, `SET`, `GRANT` and `/*!` comments never run here. The agent checks this again on the server.

This covers the panel's own SQL. It can't look inside an app's code, its deploy and scheduled commands, or what someone types in the App Platform console.

## Working on it

    make test   # unit tests
    make cyberpanel  # against CyberPanel's own code, 3.0.5; CP_COMMIT=v2.4.4 for the older one
    make box    # the agent's work, in a real Ubuntu 24.04 in Docker (needs root); UBUNTU=22.04 for the older one
    make docker # Docker apps, with a real Docker in it and through the dashboard
    make package # the Ubuntu package on clean 22.04 and 24.04: install, update, move
    make e2e    # panel and agents together, with stand-ins for DigitalOcean, Cloudflare,
                # Let's Encrypt and S3 (needs Docker and root)
    make dev    # panel plus the UI with hot reload

`IWOS_KEEP=/some/folder make e2e` holds the test system up for a look around, until a file named `stop` appears in that folder.

| Folder | |
| --- | --- |
| `cmd/` | The two binaries, and the tool that signs agents |
| `internal/panel` | API, database, jobs, confirmation, DigitalOcean |
| `internal/agent` | What runs on each server |
| `internal/wire` | The protocol between them |
| `internal/restic` | Backups, used by both |
| `web/` | React UI, embedded in the panel |
| `test/` | Tests in containers and the stand-ins they use |

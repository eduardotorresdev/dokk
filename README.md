<p align="center">
  <img src="ui/assets/icon-512.png" alt="dokk" width="96" height="96">
</p>

<h1 align="center">dokk</h1>

<p align="center">
  A single-binary PaaS panel over Docker Swarm and Caddy, for one server.<br>
  From a bare server to running apps with automatic HTTPS. Manage it from the browser.
</p>

<p align="center">
  <a href="https://github.com/eduardotorresdev/dokk/actions/workflows/ci.yml"><img src="https://github.com/eduardotorresdev/dokk/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/eduardotorresdev/dokk/releases/latest"><img src="https://img.shields.io/github/v/release/eduardotorresdev/dokk?display_name=tag" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue.svg" alt="MIT License"></a>
</p>

<p align="center">
  <a href="https://eduardotorresdev.github.io/dokk/">Website</a> -
  <a href="https://github.com/eduardotorresdev/dokk/releases">Releases</a>
</p>

---

## What is dokk?

dokk is one Go binary with the UI embedded. Run it on a server and you get:

- **Guided onboarding.** Installs what is missing: Docker, a single-node Swarm and Caddy as the reverse proxy. Then sets the Let's Encrypt email and an optional global domain (only a suggestion when you add a domain to an app) and walks you to your first deploy.
- **Live dashboard.** All apps with status per environment, processes and resource share, streamed over SSE. Host CPU, memory and disk.
- **App detail.** Logs kept on disk across deploys, rollbacks and restarts (streamed live, older lines on demand, a retention policy by age and size), build logs, deploy history with rollback to any past version, published tags, env vars, domains and port, networks, volumes. Start, stop, restart, rename, remove with progress.
- **Deploy from Docker images.** Public images directly, private ones after a registry login (Docker Hub, GHCR, GitLab, self-hosted). Install any published tag from the Versions tab.
- **Environments.** `prod` by default, plus `qa`, `staging`… each with its own vars, domains, version, history, certificate and network.
- **Domains and HTTPS.** Caddy issues and renews Let's Encrypt certificates on its own. Custom certificates are set from the CLI, the API or the MCP; the panel has no screen for them.
- **Users and permissions.** The first admin is created on first run and invites the others: admins, or members who only see the apps shared with them, to view or to operate. Two-factor authentication is optional per user, and an admin can require it (see [Users and permissions](#users-and-permissions)).
- **Three languages.** English, Español, Português (BR).

Each app is a Swarm service on one node; there is no multi-node scheduling. Deploy methods other than Docker image (git push, Dockerfile, buildpacks) are coming soon.

## Quick install

On a fresh Linux server, as root:

```sh
curl -fsSL https://eduardotorresdev.github.io/dokk/install.sh | sudo sh
```

The installer:

1. detects the architecture (amd64 / arm64);
2. downloads the latest release from [GitHub Releases](https://github.com/eduardotorresdev/dokk/releases);
3. verifies the archive against `checksums.txt` (sha256);
4. installs the binary to `/usr/local/bin/dokk`;
5. creates and starts a `dokk` systemd service.

Environment options for the installer:

| Variable | Effect |
| --- | --- |
| `DOKK_VERSION=v0.1.0` | Pin a specific release instead of latest. |
| `DOKK_ADDR=0.0.0.0:7070` | Listen address written into the service (default `127.0.0.1:7070`). |
| `DOKK_NO_SERVICE=1` | Install the binary only; don't create or start the systemd service. |

Example:

```sh
curl -fsSL https://eduardotorresdev.github.io/dokk/install.sh | sudo DOKK_VERSION=v0.1.0 sh
```

### Manual install

Download `dokk_linux_amd64.tar.gz` or `dokk_linux_arm64.tar.gz` plus `checksums.txt` from the [releases page](https://github.com/eduardotorresdev/dokk/releases), verify, and place the binary in your `PATH`:

```sh
sha256sum -c checksums.txt --ignore-missing
tar -xzf dokk_linux_amd64.tar.gz
sudo install -m 0755 dokk /usr/local/bin/dokk
```

## Requirements

- A Linux server (amd64 or arm64) with root (`sudo`). dokk runs as root because it drives Docker.
- **RAM:** 1 GB minimum; 2 GB is comfortable with a few apps.
- **Disk:** ~10 GB, more if you keep many images.
- **Ports:** `7070` for the panel (bound to localhost by default), `80`/`443` for apps (Caddy).

dokk is a static binary and runs on any Linux. Docker is installed with the official `get.docker.com` script when missing; on a distro it doesn't support, install Docker yourself and re-check from the onboarding.

## What happens after you install

1. **Open the panel.** It listens on `127.0.0.1:7070` by default: `ssh -L 7070:127.0.0.1:7070 root@SERVER`, then <http://localhost:7070>. If you installed with `DOKK_ADDR=0.0.0.0:7070`, open `http://SERVER:7070` directly (see [Security](#security)).
2. **First run: create superuser.** Name, email, password. This account is the first admin and can only be created this way once; other people come in by invitation.
3. **Setup 1/6, Server.** Checks Docker, Swarm and Caddy. What is missing is installed with one click, with the log streamed.
4. **Setup 2/6, Configuration.** Optional global domain (only prefilled as a suggestion, `app.your-domain`, when you add a domain to an app; `ip.sslip.io` works with no DNS) and an email for Let's Encrypt.
5. **Setup 3/6, Deploy method.** Docker image today.
6. **Setup 4/6, Docker image.** Image and tag (e.g. `ghcr.io/user/app:1.0.0`). For private images pick the provider and sign in; credentials stay on the server and never return to the browser.
7. **Setup 5/6, App.** Name, container port, environment variables (paste a whole `.env` into any field). The app is created with no domain: nothing is exposed yet.
8. **Setup 6/6, Deploy.** The image is pulled and started, then health checks, then live. If it fails, the deploy log is shown. Then a button to open the app.
9. **Add a domain.** No app gets a domain by itself. On the app page, **Add domain** (Settings tab, Domains and port), or `dokk domains set <app> <domain>`. Only then Caddy joins the app's network, routes the domain and issues HTTPS. A database or a worker simply never gets one.

## Environments

Every app has environments; `prod` is the default and the one shown when no environment is given. Each environment has its own env vars, domains, installed version, history/rollback, certificate and private network. Names match `^[a-z0-9]{1,16}$`: lowercase letters and digits, up to 16 characters, **no hyphen** (`qa`, `staging2`).

In the panel, pick the environment next to the app name (the URL becomes `/apps/web?env=qa`); create or remove one in the app's Settings tab. Removing the last environment removes the app. Removing an app or an environment keeps its named volumes and its bind-mount directories under `<data>/storage/<app>` on the server, with the data; delete them there with `docker volume rm <name>` and `rm -r /var/lib/dokk/storage/<app>`.

Editing a variable restarts the environment and waits for it. If it was running and does not come up with the new value, the value is not kept and the running version is not touched (without a volume the value is tried in a candidate first; with a volume the old container stops first, so there is a moment of downtime and the previous version comes back). If it was already down, the value is stored even if it stays down, so it can be fixed one variable at a time. If it is stopped, the value is stored without being tried.

**When a deploy counts as up.** Replacing a running environment without a volume, the new version is tried first in a candidate (see [Deploys without downtime](#deploys-without-downtime)): its container must stay up **30 s** and, when the environment has a domain (so Caddy is on its network), the port Caddy sends the traffic to (the configured one, or 80 when none is configured) must open within the environment's **port timeout** (30 s by default) of the container start: a TCP connect to the candidate from inside the Caddy container (`nc -z -w 2`), once a second. A candidate that fails is removed and the running version is not touched. The switch that follows is watched by Swarm for 5 s (`--update-monitor 5s`, the image already proved itself) and its port checked again. Everywhere else (an app with a volume, a first deploy, a start, an app that was down) Swarm watches the rollout for 30 s (`--update-monitor 30s`) and then dokk checks the port the same way, within the port timeout; an app that was running goes back to the previous version if the port never opens (with a volume there is downtime until it answers again), and one that had nothing running just reports the failure. The Swarm windows are fixed; the port timeout is set per environment with `dokk port timeout <app> <duration> [--env <env>]` (API `PUT /api/apps/{name}/port-timeout?env=` with `{"timeout":"90s"}`, MCP `set_port_timeout`): whole seconds from 5s to 300s, anything else is refused; it restarts nothing and `dokk status` shows it. The action shows the step ("Testing the new version…", "Switching…", "Checking the port…"). An environment without a domain is only watched for crashes and never failed by the check, with or without a port. With a domain and no port configured the check is on port 80, where Caddy sends the traffic; an image that does not listen there is rejected (the error says so and how to set another port with `dokk port set`). Changing the domains does not restart anything; changing the port of a served, running environment is refused if the app does not listen on it.

On the CLI:

```sh
dokk env list web
dokk env create web qa
dokk env remove web qa [--yes]   # asks for confirmation; named volumes and <data>/storage/<app> stay (docker volume rm <name> / rm -r on the server deletes them)
```

Per-app CLI commands take `--env <env>` after the command (default `prod`), e.g. `dokk install web 1.4.0 --env qa`. There is no global form (`dokk --env qa …`).

## Networks

Each app environment runs **isolated** on its own network. To let apps reach each other, create a shared network and connect them. Inside a shared network an app answers at `<app>-<env>` (e.g. `web-qa`, `pg-prod`):

```sh
dokk network list
dokk network create shared
dokk network connect shared web --env qa
dokk network disconnect shared web --env qa
dokk network remove shared      # refused while any app is connected
```

The same is in the app's Settings tab (Networks card).

### A database is just an app

There is no "service" type. A database is an app with a volume and no domain, on a network shared with the app that uses it:

```sh
# app "pg": every app is created with no domain, so it is never exposed.
# Create it in the panel, with the API or with the MCP tool create_app
# (there is no CLI command to create an app), and never give it a domain.
curl -fsS -X POST "$DOKK_URL/api/apps" -H "Authorization: Bearer $DOKK_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"pg","port":5432,"env":{"POSTGRES_PASSWORD":"…"}}'
dokk mounts set pg /var/lib/dokk/storage/pg/data:/var/lib/postgresql/data
dokk network create pgnet
dokk network connect pgnet pg
dokk network connect pgnet web     # web reaches it at pg-prod:5432
```

dokk creates the host directory of a bind mount under its data directory (`/var/lib/dokk/storage/...`). Any other host path must already exist on the server (`mkdir -p` it first; Swarm refuses a bind mount whose source is missing), or use a named volume (`pgdata:/var/lib/postgresql/data`).

## Deploys without downtime

When an environment is running and has **no volume**, every change that recreates its container (install, rollback, rebuild, restart, a variable, a network) is first tried in a temporary **candidate**: a second service with the new image and settings, on the environment's private network, next to the running version. So two instances run while it is tested and during the switch.

- The candidate must stay up for 30 s and, when the environment has a domain, open its port (checked from the Caddy container, within the port timeout). While it is tested the environment runs two instances (the current one and the candidate). A failing image (missing tag, a crash, an exit, a failing `HEALTHCHECK`, a port that never opens, a variable that breaks the boot) is removed and **the running version is never touched**: the action fails with the reason, the attempt goes to the history, and what the candidate wrote is kept in the environment's log with slot `candidate`.
- If it passes and the environment has a domain, **Caddy sends the traffic to the candidate** while the service switches start-first to the exact same image (by digest). The old task stops and the new one boots with no request waiting on them. Once the new task listens on the port (checked from Caddy, within the port timeout), traffic goes back to the service, and the candidate is removed 5 s later. The switch of traffic is a file Caddy reads on every request, not a reload (a Caddy reload drops about one in-flight connection).
- Measured in a test cluster at 20 requests/s (1 in 5 a POST, client timeout 40 s), 5 runs each of a good deploy, apps that open their port after 15 s and 45 s (port timeout 60 s), an image that never opens its port, one that crashes and a variable edit: **0 failed requests** (no 5xx, timeout or refused connection) out of about 44,000, GET and POST, the slowest answered in 0.1 s. One unexplained exception: across about 300,000 requests in all the runs, three times a POST was cut mid-response while an action was running on the environment (twice Caddy closed its connection to the app, once to the running version as the candidate started and once to the candidate during a panel shutdown; the third was a restart, 0 bytes read after 39.7 s, with no Caddy error). It never happened in 48,000 POSTs with no action running. The cause was not found: a later round of 15,222 POSTs (all POST, 20 requests/s) across 12 deploys and variable edits had no failure and no Caddy error, so it is rare and not reproduced.
- **A port published on the host** (`mode=host`, for a service that was given one outside the usual flow): two instances cannot share a host port, so such an environment has no candidate and is replaced **stop-first**, like one with a volume: a few seconds without the app on every change. (Before, the switch hung: the new task found no node, "host-mode port already in use", and the update never finished.) Existing services get the right order on their next change.
- What it does not cover: a request still open on the candidate 5 s after traffic went back (a long download, a WebSocket or an event stream opened during the switch) is cut when the candidate is removed, unless the app finishes it on SIGTERM (Swarm gives 10 s). Long connections to the old version are cut when it stops, as on any restart. An environment without a domain has no Caddy in front: it still gets the candidate test, then switches directly. With a domain but no port configured, Caddy uses port 80, and the candidate must open it like a configured port.
- Outside a switch Caddy retries a refused connection for 5 s: a request to an app that is down gets the 502 after 5 s.
- The candidate has no domain of its own and is never listed (not in the apps, status, events, networks or history). If dokk dies or is stopped in the middle of a switch, the candidate keeps serving until dokk starts again; the start waits for the switch to finish and the service port to open, then sends the traffic back and removes the candidate. Leftover candidates that were not serving are removed at once.
- The action shows the step it is in: testing the new version, switching, checking the port.
- An environment that is not running (first deploy, stopped, already down) has nothing to protect and is updated directly.
- Changing the port of a served, running environment checks that the app listens on the new port first; if it does not, the change is refused and nothing changes.

Apps with a volume update **stop-first**, with no candidate: the old container stops before the new one starts, so two instances never write the same data. Expect a few seconds of downtime on each deploy, restart or variable change of such an app.

Restarting the panel (SIGTERM, e.g. `systemctl restart dokk`) takes at most about 30 s: it stops accepting connections, lets in-flight requests finish (up to 10 s; the event streams and `exec` close with a notice; an `exec` that is cut this way, by the 5-minute limit or by the client disconnecting also has its process killed inside the container, it does not keep running there), refuses new actions, stops a deploy that is still testing its candidate (nothing changed; the history says so), and waits for one that is already switching. A switch it cannot wait for is finished by Swarm, and the history gets its real result when the panel is back; if the candidate was serving, the candidate keeps serving while the panel is down; when it is back, it waits for Swarm to finish the switch and for the service to open its port (within the port timeout), then sends the traffic back and removes the candidate 5 s later. Apps keep running the whole time.

## Domains, port and volumes

Each environment has its own domains, container port and volumes. Domains and port are in the app's Settings tab. The panel shows an app's volumes but has no editor for them: give an app a volume with `dokk mounts set <app> host:container[:ro]`, the MCP tool `set_mounts` or `PUT /api/apps/{name}/mounts` (`{"mounts":[{"host":"/srv/data","container":"/data","readonly":false}]}`). On the CLI (all take `--env <env>`):

```sh
dokk domains set web app.example.com www.example.com   # replaces the list; no domain removes them all
dokk port set web 3000                                 # container port that receives the traffic
dokk mounts set web /srv/data:/data /srv/conf:/conf:ro # host:container[:ro]; replaces the list and recreates the container
```

## Logs

dokk keeps each environment's log on the server, so the lines of a version are still there after the next deploy, a rollback, a restart or a variable change (Docker alone drops them with the old container).

- **Where.** `<data>/logs.db`, a SQLite database (`0600`, in WAL mode; see [Data directory](#data-directory-backup-and-downgrade)). Each line carries its timestamp and the version that wrote it (image and Swarm task). Variables and their values are never written there by dokk; what the app itself prints is stored as printed. Lines are written in batches, one transaction about every second (or every 2000 lines), so a new line shows up in the panel within about a second.
- **Reading.** The Logs tab, `dokk logs`, `app_logs` and `GET /api/apps/{name}/logs?lines=N&before=<cursor>` all read the stored log, newest page first. Each answer brings `before`, the cursor of the previous page (empty at the start of the log). The live stream (`Accept: text/event-stream`) sends one `history` event with the last stored lines and then every new line. No read loads the whole log: pages come from an index, at most 10000 lines and 4 MiB each. When a read reaches the oldest line left and retention already deleted older ones, the answer says so: `truncated` (the timestamp of the newest deleted line) in the API, a line on stderr in `dokk logs`, a sentence in `app_logs` and a discreet line at the top of the Logs tab.
- **Retention.** Per environment, by maximum age and maximum size, whichever is hit first: 14 days and 200 MB unless you change it. There is a global default and an optional override per app + environment. Cleanup deletes the oldest lines first, on every pass of the panel (`-interval`) and, for size, also as lines are written, so an environment never stays above its maximum: once over it, it is cut back to 90 %. The space is counted as the bytes of the lines as text (what the panel shows as used); the database file is somewhat larger (index and page overhead), and the space freed by cleanup goes back to the disk (`PRAGMA incremental_vacuum`). On top of `logs.db`, its write-ahead log `logs.db-wal` takes up to 64 MiB more, outside every policy: count that when sizing the disk. The panel shows the policy and the space used; changing it is for the server administrator:

  ```sh
  dokk logs policy show                                  # the global default (on the server, as root)
  dokk logs policy set --max-age 30d --max-size 1GB      # change the global default
  dokk logs policy set shop-api --env qa --max-age 2d    # override for one environment
  dokk logs policy reset shop-api --env qa               # back to the global default
  ```

  Ages take `m`, `h` or `d` (at least `1m`), sizes `KB`, `MB` or `GB` (at least `1MB`). The same is available as `GET|PUT|DELETE /api/logs/policy` and `/api/apps/{name}/logs/policy` (body `{"maxAge":"30d","maxSize":"1GB"}`) and as the MCP tools `logs_policy_show|set|reset`. A running panel picks a change up on its next cleanup pass.
- **Rename and removal.** Renaming an app carries its logs and its own policy to the new name. Removing an app or an environment deletes its logs.
- **Restarts of dokk.** On start dokk asks Docker for what each task wrote while it was away and continues exactly where the stored log ends: no line twice, none skipped. This holds for a crash too (`kill -9`, OOM): each batch is written together with the position of every task in the same transaction, so the batch that was being written is either all there or all asked again from Docker. What it cannot recover: lines of tasks Docker itself no longer has (Swarm keeps the last 5 tasks per slot, and a removed or renamed service loses its tasks at once, so the last lines printed during shutdown can be missed), lines the Docker log driver already rotated away or does not serve (`docker service logs` needs `json-file`, `local` or `journald`), and anything past the first 64 KiB of a single line. If the server clock jumps backwards, lines stamped inside the repeated interval can be skipped.

## HTTPS and certificates

Caddy issues and renews Let's Encrypt certificates for each domain automatically; there is nothing to schedule. The panel shows the certificate type (Let's Encrypt or custom) and its expiry, read-only. A domain whose public DNS does not point to the server yet (and with no custom certificate) is redirected from port 80 to HTTPS and fails the TLS handshake until a certificate exists; other apps are not affected.

A custom certificate (a wildcard, an internal CA) has no screen in the panel. Set it from the CLI on the server, through the API or through the MCP; the three run the same validation and refuse a key that is not the certificate's, a certificate that does not cover the environment's domains, or an expired one:

```sh
# on the server (reads the files, talks to the local Docker)
dokk certs set web --cert cert.pem --key key.pem [--env qa] [--data /var/lib/dokk]
dokk certs show web [--env qa]
dokk certs remove web [--env qa]   # back to Let's Encrypt

# from anywhere, over the API (admin session or API token)
jq -n --rawfile cert cert.pem --rawfile key key.pem '{cert:$cert,key:$key}' |
  curl -fsS -X PUT "$DOKK_URL/api/apps/web/cert?env=qa" -H "Authorization: Bearer $DOKK_TOKEN" -H "Content-Type: application/json" -d @-
curl -fsS "$DOKK_URL/api/apps/web/cert?env=qa" -H "Authorization: Bearer $DOKK_TOKEN"            # type, domains, issuer, expiry
curl -fsS -X DELETE "$DOKK_URL/api/apps/web/cert?env=qa" -H "Authorization: Bearer $DOKK_TOKEN"  # back to Let's Encrypt
```

An agent uses the MCP tools `set_cert {app, env?, cert_file, key_file}` (paths on the agent's machine), `show_cert` and `remove_cert`. The private key is accepted only in the request body (64 KiB at most, never in the URL), is stored on the server as a `0600` file and is never returned: every answer carries only the type, the domains, the issuer and the expiry.

The `dokk certs` commands read the files and talk to the local Docker, so they work on the server itself, not through `dokk login`; from another machine use the API or the MCP tools.

### Client certificates (mTLS by path)

Some callers (a bank's payment webhook, a partner API) authenticate with a TLS **client certificate**. dokk can ask for one on an environment and require a valid one on chosen paths, without touching the other paths or the other apps. It is an admin-only setting, like custom certificates, with no screen in the panel:

```sh
# on the server (reads the CA file, talks to the local Docker)
dokk mtls set seletivos --ca bb.cer --path /api/pagamentos/ --cn api.webhook.bb.com.br [--env prod] [--data /var/lib/dokk]
dokk mtls show seletivos [--env prod] [--json]
dokk mtls remove seletivos [--env prod]

# from anywhere, over the API (admin session or API token); the CA goes in the body, never in the URL
jq -n --rawfile ca bb.cer '{ca:$ca, paths:["/api/pagamentos/"], cn:"api.webhook.bb.com.br"}' |
  curl -fsS -X PUT "$DOKK_URL/api/apps/seletivos/mtls" -H "Authorization: Bearer $DOKK_TOKEN" -H "Content-Type: application/json" -d @-
curl -fsS "$DOKK_URL/api/apps/seletivos/mtls" -H "Authorization: Bearer $DOKK_TOKEN"
curl -fsS -X DELETE "$DOKK_URL/api/apps/seletivos/mtls" -H "Authorization: Bearer $DOKK_TOKEN"
```

MCP: `set_mtls {app, env?, ca_file, paths?, cn?, subject?}` (or `ca` with the PEM text), `show_mtls`, `remove_mtls`.

What it does, as measured on the real Caddy (not as documented elsewhere):

- **The client certificate is optional on the whole site** (`client_auth` with `verify_if_given`, only on the domains of that app and environment). A browser or a caller with no certificate keeps working: the app receives `X-Client-Verify: NONE`.
- **`FAILED` never happens.** nginx's `ssl_verify_client optional` lets a client with a bad certificate through with `FAILED`; Caddy's `verify_if_given` instead **ends the TLS handshake** when the client sends a certificate that does not validate (TLS alert `unknown ca`; curl exits with error 56, a browser shows a connection error). No HTTP response exists, so the app sees nothing, on any path. The values the app can receive are only `SUCCESS` and `NONE`.
- **A valid certificate** is one that chains to the CA you gave. The whole chain is verified against that bundle; there is no "verify depth" (nginx's `ssl_verify_depth`). The bundle may hold a root and intermediates (PEM, up to 20 certificates, 256 KiB); the client may send only its own certificate or the leaf plus intermediates. Every certificate must be a CA (`basicConstraints CA:TRUE`) and unexpired; a client certificate or a private key in the file is refused (a key is never stored or echoed).
- **Paths** (`--path`, repeatable, up to 32): a text prefix, like nginx's `location` (`/api/pagamentos/` covers everything below it; `/api/pagamentos` also covers `/api/pagamentosX`). The match ignores case and is made after Caddy normalises the path, so `//`, `/./`, `/../` and `%`-escapes do not get around it. Only letters, digits and `. _ ~ : @ + , = / -` are accepted (no `*`, `%`, spaces). Because Caddy forwards the raw path while a backend may read it differently, a site with `--path` also answers `403` to any request WITHOUT a valid certificate whose raw path has `;`, a backslash (or `%5c`) or a `.`/`..` segment (also `%2e`), e.g. `/api/pagamentos;x/y` or `/api/pagamentos/%2e%2e/x`, even outside the protected prefixes (so a `;jsessionid=` in a path is refused for callers without a certificate; in the query string it is fine).
- On a protected path, **no valid certificate (or the wrong CN or subject) gives `403 client certificate required` from the proxy, and nothing reaches the app.** Other paths do not need a certificate. Without `--path` the site only forwards the headers below and enforces nothing.
- **Filter** (only with at least one `--path`; one of the two): `--cn` is an exact CN (letters, digits, space and `. _ @ -`); `--subject` is the exact subject in the form shown by `dokk mtls show` and by `X-Client-S-DN` (RFC 2253, most specific first, e.g. `CN=api.webhook.bb.com.br,O=Banco do Brasil`).
- **Headers for the app**, set by the proxy only, on every request of an environment that has mTLS: `X-Client-Verify` (`SUCCESS` or `NONE`) and, with a certificate, `X-Client-S-DN` (its subject).
- **Always, on every app, with or without mTLS**: Caddy deletes `X-Client-Verify` and `X-Client-S-DN` from the incoming request before it reaches the app, and also `X_Client_Verify` and `X_Client_S_DN` (servers that turn `_` into `-`, such as CGI and WSGI, would read those as the real ones). A client can no longer forge them.
- **A host with no app** (a domain in the middle of a rename or removal) and an environment whose route file is missing now answer `503` from the proxy, never an empty `200` or a call to the proxy itself: a webhook sender that gets `503` retries.
- **One side effect on the whole server.** As soon as one environment has client authentication, Caddy turns on strict SNI/Host matching for the entire proxy: a request whose `Host` header differs from the TLS server name now gets `421` on every app. Browsers and normal clients never do that; `curl -H 'Host: other' https://this-app/` does.
- Everything else is as for custom certificates: the Caddyfile is validated before the reload and the old configuration comes back if Caddy refuses; it works with a custom certificate and with Let's Encrypt; a rename moves it, removing the environment or the app deletes it, and a zero-downtime switch applies the same rules to the candidate (the proxy is in front of both).

The configuration lives in `dokk.db` (document `mtls`, one entry per `<app>/<env>`); the CA file Caddy reads is derived from it on every sync, in `<data>/caddy/certs/<app>-<env>.ca.pem` (`0600`). If that document cannot be read, the Caddyfile is not generated (a protected path is never opened by accident).

### Request body limit

By default Caddy puts **no limit** on the size of a request body (measured: a 300 MB POST goes through to the app), unlike nginx's 1 MB `client_max_body_size`. To cap an environment, from anywhere you are logged in (operating the app is enough):

```sh
dokk proxy body-limit web 50MB [--env qa]        # also: body-limit set web 50MB
dokk proxy body-limit show web [--env qa] [--json]
dokk proxy body-limit remove web [--env qa]       # back to Caddy's default: no limit
# API: PUT /api/apps/web/body-limit?env=qa {"size":"50MB"}, GET and DELETE on the same path
# MCP: set_body_limit {app, env?, size}, show_body_limit, remove_body_limit
```

Sizes run from `1KB` to `1TB` and use binary units like nginx's `50m`: `50MB` is 52,428,800 bytes. Above the limit the proxy answers `413` and the app does not receive the request when the size is known up front (a `Content-Length`). A body sent in chunks (`Transfer-Encoding: chunked`, no length) is only discovered to be too big while it is read: the app receives the request and its first N bytes, then the connection is cut: the app's read of the body fails with an error (`unexpected EOF`), never a complete-looking truncated body, and the client gets `413`. Measured with a 50 MB limit: 49 MB passes and 51 MB gets `413` both ways (the app never saw the 51 MB one with a `Content-Length`); other apps are unaffected. The limit is kept in `dokk.db` (document `body-limit`), follows a rename and goes away with the environment.

### Access log

The proxy can keep an access log per environment, optional and off by default (nothing is added to the Caddyfile and nothing is collected while it is off). It is meant for cases like a payment webhook: *did the bank call, and what did the proxy answer?* Turn it on (operate permission on the app is enough), read it with permission to view the app:

```sh
dokk proxy access-log seletivos on --path /api/pagamentos/ [--path /hook] [--env prod]   # no --path: the whole app
dokk proxy access-log seletivos show | off [--env prod]
dokk logs seletivos --access [--path /api/pagamentos/] [-n 200] [--before <cursor>] [--json]
# API: PUT|GET|DELETE /api/apps/seletivos/access-log {"paths":["/api/pagamentos/"]}; GET /api/apps/seletivos/access-log/lines?path=&lines=&before=
# MCP: set_access_log {app, env?, paths?}, show_access_log, remove_access_log, app_access_log {app, env?, paths?, lines?, before?} (or app_logs with access: true)
```

What is recorded, per request: the time, the client IP, the method, the path, the status, the duration in ms, the response bytes, and, on an environment with [mTLS](#client-certificates-mtls-by-path), `X-Client-Verify` and the certificate subject as the proxy set them. **Never** the body, `Authorization`, cookies, any other header or response header, and **never the query string or the `#fragment`**: they are dropped whole (not masked), because tokens in queries are common and masking is fragile. A request in absolute form (`GET https://user:pass@host/x`) is logged as just its path. The paths filter is applied by Caddy itself (`--path` is a text prefix, same rules as mTLS paths), so requests outside it are not even produced. The `403` of an mTLS path and the `413` of the body limit are in the log (that is the point of it); a TLS handshake that fails (a certificate from another CA) is **not**, because no HTTP request ever exists. With mTLS paths set, the raw-path attempts the proxy refuses (`;`, `..`, `\`, see above) are logged even outside the prefix, since they are attempts on it.

How it works and what to expect:

- Caddy writes one JSON line per request to a **file** (`<data>/caddy/data/access/<app>-<env>/<generation>/access.log`, in a folder the Caddy container already mounts; Caddy rolls it at 10 MiB, uncompressed, and keeps the 4 latest rolled files) and the panel reads the files every second, following the rotation, and stores the lines in `logs.db` (table `access`). It is a file and not a socket on purpose: a socket whose reader is alive but frozen (a stopped process, a debugger) holds every request of the site in the log write; a file never makes Caddy wait. Measured with the panel frozen (`SIGSTOP`) for 30 s under load on a logged path: no error and a maximum latency of 80 ms, and every line was stored when the panel came back.
- **Best effort, with a real limit.** While the panel is stopped or dead the lines wait in the files and are read when it is back, in order and without repeats (a restart skips what is already stored, by time and fields, with a 1 s tolerance for lines Caddy wrote slightly out of order). Measured: 120,000 requests with the panel running (several rotations) and 70,000 (about 27 MB, three rotations) with the panel frozen were all stored, 0 missing and 0 repeated by sequence number, also after two `kill -9` and restarts. What is lost is what Caddy deletes before the panel reads it: more than about 50 MB of unread lines (the current file plus 4 rolled ones of 10 MiB), or about 200,000 requests stopped. If an older Caddy process still holds the file with compression on (a Caddy reload keeps the options of a log file it already has open, so this is what happens after upgrading dokk until the Caddy container restarts), it rolls to `.log.gz` and the new file can even reuse the inode number of the old one; those are read too (never matched by inode, only by time), measured with a manual `gzip` of the rolled files while the panel was frozen: 90,000 and 40,000 requests, none missing or repeated. Turning the log off deletes the files. Each time the log is turned on it gets its own file name (`access/<app>-<env>/<generation>/access.log`): Caddy keeps the writer of a log file open even after the log is gone from its configuration and the file deleted, so reusing the path of a previous activation (turning it off and on, or deleting an app and creating another with the same name) would write into a deleted file and the log would stay empty; changing only the paths of a log that is already on keeps the file. The writer Caddy keeps for the old file stays open (a few bytes of kernel state, no disk space: dokk empties the file before deleting it) until the Caddy container restarts. The generation is also renewed when an app is renamed, so renaming back to a name it had before does not reopen an old file either. If `dokk.db` is restored from a backup, restart the Caddy container (`docker restart dokk-caddy`) so it does not hold writers for generations the restored configuration brings back.
- The **time** is the end of the response, not the start. The **IP** is the connection's: behind another proxy in front of dokk it is that proxy's address (dokk does not configure Caddy's trusted proxies; Docker's published ports also show the bridge address `172.17.0.1` for clients that arrive through them).
- **Retention is the same account as the app's log** (`dokk logs policy`, default 14d and 200MB per environment): access lines and app lines are counted together and the oldest of either go first, so a lot of access traffic pushes the app's own log lines out sooner. Measured with a 1MB policy: 15,000 requests took the environment to 943 KB and the app's 6,091 older log lines were deleted. Rename carries the lines and the setting; removing the environment deletes them.
- No screen in the panel for now.

## Users and permissions

There are two roles. An **admin** can do everything. A **member** only sees the apps an admin shared with them, each at one level that is valid for every environment of that app:

| | View | Operate |
| --- | --- | --- |
| Status, logs, build logs, deploy history, versions, domains, networks | yes | yes |
| Environment variables | names only | names and values, edit |
| Deploy, install, rollback, start, stop, restart, `exec` | no | yes |
| Domains and port | no | yes |

An app that was not shared is invisible to the member: it is missing from the list and from the links and networks of other apps, and every route answers the same `404` as an app that does not exist. Creating, renaming and removing apps, environments, volumes, networks, certificates, registries, GitHub/GitLab and the users themselves are admin only (except linking an app to a GitHub repository the GitHub App already sees, from the app's **Connect GitHub** button or `dokk github link`, which needs only operate on that app).

- **Invite.** Settings → Users → Invite: choose the role and, for a member, the level per app. dokk shows a link once; send it yourself (dokk sends no email). The link works once and expires in 7 days; only its hash is stored.
- **Edit or remove.** An admin changes the role and the per-app access, or removes the user; both take effect on the next request. The last admin cannot be removed or demoted.
- **API tokens and sessions** belong to the user who created them and can do at most what that user can do right now, cut down by their scope (see [Sessions and API tokens](#sessions-and-api-tokens)). Removing the user, changing their password or resetting their 2FA revokes their tokens and sessions at once.
- **Password.** Everyone changes their own in Settings (the current password is required and, with two-factor authentication on, also a code from the app, a recovery code or a security key). Nobody can reset someone else's password or two-factor authentication through the panel, the API or the MCP (an admin can still remove the user). If a password or a second factor is lost, on the server:

```bash
dokk user reset-password ana@example.com [--data /var/lib/dokk]   # prints a temporary password
dokk user reset-2fa ana@example.com [--data /var/lib/dokk]        # removes the authenticator app, security keys and recovery codes
```

Run them as the same system user as the panel (they write `<data>/dokk.db`, which must stay readable by the panel). Both end the user's sessions and API tokens, and the running panel picks the change up without a restart: each side writes in a database transaction, so neither overwrites the other.

### Two-factor authentication

Each user can turn on a second factor in Settings → Two-factor authentication; it is optional unless an admin requires it.

- **Authenticator app (TOTP).** dokk shows a QR code and the same key as text; 2FA is only on after you type a code the app shows. From then on a correct password does not sign you in: it only leads to a second step that asks for the 6-digit code. Codes are accepted for the current 30-second step and the one before or after it, and a code that was already used is refused.
- **Recovery codes.** Turning 2FA on shows 10 codes once; keep them somewhere safe. Each one replaces the app code a single time. Only their hashes are stored. "Generate new codes" replaces all of them.
- **Security keys (WebAuthn).** With 2FA on you can add security keys and use one instead of the code at sign-in. Browsers only allow this when the panel is opened over **HTTPS with a domain name, or on `localhost`** (an SSH tunnel to `http://localhost:7070` works); it is not available when you open the panel by IP address, and the panel says so instead of offering it. A key only works on the host where it was registered. Behind a reverse proxy that terminates TLS, add the proxy's address to the trusted proxies (`dokk proxy set <ip>`) so the panel knows the browser is on HTTPS (see [Security](#security)).
- **Changing it.** Generating new codes, adding or removing a key and turning 2FA off ask for your current password and a code (from the app or a recovery code). Turning it off removes the app, the keys and the codes.
- **Requiring it.** Settings → Users → "Require two-factor authentication for everyone" (the admin turning it on must already have 2FA). A user without it can still sign in with the password, but lands on the setup screen and can do nothing else until 2FA is on; their API tokens are refused until then.
- **Limits.** Wrong codes count against the same limiter as wrong passwords, per IP and per user (8 failures every 15 minutes), and starting again from the password does not clear it. When the per-user limit trips, the panel log gets one line with the account and the IP of the last attempt (`2fa: limite de tentativas da conta …`), for the admin to see who is guessing.
- **Lost everything?** `dokk user reset-2fa <email>` on the server, as above. There is no other way to reset another user's 2FA.

### Sessions and API tokens

Every token has a **scope**: a level and a set of apps. The levels are `read` (what `view` allows), `operate` (also includes `read`) and `admin` (the admin-only routes, apart from the other two and only for admins); the apps are all of them or a list. On every request the token can do what its scope allows **and** what its owner can do at that moment: an app outside the scope answers `404`, like an app that does not exist, and a level the scope lacks answers `403`. Only the hash of a token is stored on the server.

- **`dokk login` and the MCP `login`** open the consent screen in the browser: `read` and `operate` come checked, `admin` is unchecked (and shown only to admins), and you can limit it to some apps. You can narrow what the client asked for, never widen it. The client gets an access token that lasts **1 hour** and a single-use refresh token, both saved in `~/.config/dokk/credentials.json` (`0600`); the refresh token goes only in the body of `POST /oauth/token`, never in a URL or log. Each refresh returns a new pair; presenting a refresh token that was already used (outside a 30-second grace for two processes renewing together) revokes the whole session, since it was likely copied. A session ends **30 days after login**, or after **7 days without use**, whichever comes first; then `dokk login` again. The CLI and `dokk mcp` share the file and renew it under a lock, so running both at once is fine.
- **Manual tokens** (for CI) are created **only in the panel**: Settings → API tokens, from a browser session (which has already passed the second factor, when it is on). The scope and a validity of 7, 30 or 90 days are required; there are no tokens that never expire. The token is shown once. A `dokk login` session, the MCP or `DOKK_TOKEN` cannot create one: `POST /api/tokens` answers `403` and says to create it in Settings (a leaked 1-hour access token must not become a 90-day credential that outlives the 30-day cap of the session). This is the one exception to the CLI/MCP parity, like user management: `dokk token create` only prints where to go, and there is no `token_create` tool. Listing and revoking tokens and sessions stay available to the CLI and the MCP; a manual token itself cannot revoke anything.
- **Revoking.** Settings lists your sessions (one per `dokk login`/MCP login) and your tokens, each with a button that revokes it at once; also `dokk token revoke <id>` and `DELETE /api/sessions/{id}`.
- **What a token sees.** `GET /api/session` with a token or an OAuth session also returns `scope` (`{levels, apps}`) and shows `role` and `apps` already cut down by it: an admin with a `read`-only scope appears as `member` with the apps at `view` (`"*"` stands for every app). `/oauth/token` keeps the standard OAuth error codes (`invalid_grant`, `invalid_request`…) and writes `error_description` in English, or in the language of `Accept-Language`.
- **Rate limit.** Each token or session may make **300 requests per minute**; above that the panel answers `429` with `Retry-After`. Browser sessions are not limited. An admin changes the limit with `dokk rate-limit set <n>` (the MCP tool `rate_limit_set`, `PUT /api/rate-limit {"perMinute":n}`). The counters live in `dokk.db`, so a restart does not reset them.

**Upgrading from a version with tokens that never expire.** Tokens created before this version have no scope and keep working, with the permissions of their owner, for **7 days after the upgrade**. During that time each use carries a warning (on stderr in the CLI, in the result of the MCP tools, as a banner in Settings) with the date it stops; after it, the token gets a `401` that says it expired. Before then:

1. CI: create a token with only what the pipeline needs, in Settings → API tokens (for example scope `read`+`operate`, app `web`, 90 days), and replace the `DOKK_TOKEN` secret. Put a reminder to rotate it before it expires.
2. Your machine: run `dokk login <url>` again; the saved credential becomes a session that renews itself.
3. Revoke the old token in Settings → API tokens.

Users live in `<data>/dokk.db` (mode `0600`). An installation from before multiple users is migrated on start: the superuser in `auth.json` becomes the first admin with the same password, open sessions and API tokens keep working, and the old file is kept as `auth.json.migrated`.

## Configuration

### Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-addr` | `127.0.0.1:7070` | HTTP listen address. |
| `-data` | `/var/lib/dokk` | Data directory (users, API tokens, preferences). |
| `-interval` | `5s` | Interval between status checks. |
| `-base-path` | *(empty = root)* | Serve the panel under a URL sub-path, e.g. `/panel` (see [Behind a reverse proxy on a sub-path](#behind-a-reverse-proxy-on-a-sub-path)). Also `DOKK_BASE_PATH`. |
| `-gitlab-insecure-tls` | `false` | Skip TLS certificate verification for the configured GitLab host and its subdomains (e.g. its registry), for a self-managed GitLab with an expired or self-signed certificate. Logs a warning at startup. Also `DOKK_GITLAB_INSECURE_TLS=1`. |
| `-version` | | Print the version and exit. |

### Behind a reverse proxy on a sub-path

To serve the panel at `https://example.com/panel` next to another site, start dokk with `-base-path /panel` (or `DOKK_BASE_PATH=/panel`), trust the proxy (`dokk proxy set 127.0.0.1` when it runs on the same host) and have the proxy forward `/panel/` **without stripping the prefix**:

```nginx
location /panel/ {
    proxy_pass http://127.0.0.1:7070;   # no trailing path: /panel/... reaches dokk as is
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header Connection "";
    proxy_buffering off;                # live events and logs (SSE)
    proxy_read_timeout 1h;
}
```

dokk then answers only under `/panel/` (`/panel` redirects to `/panel/`, anything else is 404), the session cookie is scoped to `/panel/`, and every URL it builds includes the prefix: OAuth metadata for `dokk login https://example.com/panel`, the GitHub App manifest and the GitLab Redirect URI (`https://example.com/panel/gitlab/callback`). Without the flag nothing changes.

### systemd

The installer writes `/etc/systemd/system/dokk.service`. Useful commands:

```sh
systemctl status dokk
journalctl -u dokk -f
systemctl restart dokk
```

To change flags (for example the listen address), edit the `ExecStart` line in the unit, then:

```sh
systemctl daemon-reload && systemctl restart dokk
```

## Data directory, backup and downgrade

Everything dokk keeps lives in the data directory (`-data`, default `/var/lib/dokk`, mode `0700`):

| Path | What |
|---|---|
| `dokk.db` | The panel's state: users, invites and second factors, API tokens, the sign-in limiter, language, trusted proxies, global settings (domain, ACME e-mail), deploy history, GitHub App and GitLab connections and repository links, onboarding, log retention policy. |
| `logs.db` | The stored app logs. |
| `dokk.db.wlock` | Empty lock file (`0600`): the panel and the local CLI take it before every write to `dokk.db`, so writers from different processes queue instead of retrying blindly. Safe to leave in a backup or delete while the panel is stopped. (`logs.db.lock` is the log collector's own lock.) |
| `caddy/`, `storage/` | Caddy's files (Caddyfile, certificates, routes) and the apps' bind-mount volumes. |
| `onboarding.log` | The output of the last onboarding job. |

Apps themselves (image, variables, domains, port, volumes, networks, port timeouts) live in the Swarm service labels, not here. Both databases are SQLite (built into the binary, no `sqlite3` needed to run) in WAL mode: each has `-wal` and `-shm` files next to it while the panel runs, and they are part of the database.

**Upgrading from a version with JSON files.** On the first start, dokk imports `users.json` (or the older `auth.json`), `tokens.json`, `prefs.json`, `proxy.json`, `settings.json`, `deploys.json`, `github.json`, `github-apps.json`, `gitlab.json`, `onboarding.json` and `logs/policy.json` into `dokk.db` in a single transaction, then renames each file to `<name>.migrated`. Then it imports every stored log line from `logs/<app>/<env>/*.log` into `logs.db`, again in one transaction, with each task's resume position, and renames `logs/` to `logs.migrated/`: no line is lost and collection continues where it stopped. If anything fails (an unreadable file, a full disk), nothing is renamed, no half-written database is left, and the panel does not start: the log says which file and why. Fix it and start again; it is safe to repeat. Afterwards, if a state file reappears next to a migrated `dokk.db` (an older dokk was started on the same directory), the panel refuses to start instead of guessing which copy is right.

**Backup, with the panel running.** Do not copy `dokk.db` or `logs.db` alone with `cp`: recent changes may still be in the `-wal` file. Use SQLite's own copy, which is consistent while the panel writes:

```sh
umask 077   # sqlite3 creates the copy with the default umask (0644 otherwise)
sqlite3 /var/lib/dokk/dokk.db ".backup '/root/dokk-$(date +%F).db'"
sqlite3 /var/lib/dokk/dokk.db "VACUUM INTO '/root/dokk-$(date +%F).db'"   # same, compacted
```

(`sqlite3` is the `sqlite3` package on Debian/Ubuntu, `sqlite` on Alpine.) Back up `logs.db` the same way if you want the logs. To restore, stop the panel, put the copy in place as `dokk.db` (and remove `dokk.db-wal` and `dokk.db-shm`), and start it. Keep backups private: `dokk.db` holds password hashes, the TOTP secrets and the GitHub App private key.

**Downgrade to a version with JSON files.** Stop the panel, bring the `.migrated` files back and move the databases aside:

```sh
systemctl stop dokk
cd /var/lib/dokk
for f in *.json.migrated logs.migrated/policy.json.migrated; do mv "$f" "${f%.migrated}"; done
mv logs.migrated logs
mkdir -p /root/dokk-sqlite && mv dokk.db* logs.db* /root/dokk-sqlite/
# install the older binary (DOKK_VERSION=vX.Y.Z with the installer), then:
systemctl start dokk
```

Everything changed after the upgrade is lost on the way back: users, tokens, settings and deploy history as they were before the upgrade return, and log lines collected since then are gone (the older version asks Docker for what it still has).

## Upgrade

Re-run the installer. It fetches the latest release, replaces the binary and restarts the service:

```sh
curl -fsSL https://eduardotorresdev.github.io/dokk/install.sh | sudo sh
```

Pin a version with `DOKK_VERSION=vX.Y.Z` if you need to roll back.

API tokens created before scoped tokens existed stop working 7 days after the upgrade: create a scoped token for CI and run `dokk login` again before then (see [Sessions and API tokens](#sessions-and-api-tokens)).

### Migrating from the Dokku-based dokk

Earlier versions of dokk were a panel over Dokku; this one runs apps on Docker Swarm behind Caddy and never calls `dokku`. There is no importer. Migration is manual, one app at a time: take the inventory of the old server (image, variables, domains, port, volumes, databases, certificates), recreate each app here (a database becomes an app with a volume, a link becomes a variable plus a shared network), carry dumps and files by hand, then switch ports 80/443 or the DNS. Deploy history, git-push and buildpack deploys and plugins do not come along. An nginx `access_log` for one location becomes `dokk proxy access-log`, an nginx `client_max_body_size` becomes `dokk proxy body-limit` and an `ssl_verify_client` (a client certificate required on some paths) becomes `dokk mtls`; the guide has the mapping and the one behaviour that differs (`FAILED` never reaches the app). The step-by-step guide, written for an agent to follow, is the section "Migrating from the Dokku-based dokk" of [`llms.txt`](https://eduardotorresdev.github.io/dokk/llms.txt). The old apps' logs are not imported: the stored log of each app starts at its first deploy on the new dokk.

## Uninstall

```sh
systemctl disable --now dokk
rm /usr/local/bin/dokk /etc/systemd/system/dokk.service
systemctl daemon-reload
```

dokk's data lives in `/var/lib/dokk`; remove it if you want a clean slate. The Swarm services (your apps) and Caddy keep running until you remove them with `docker service rm`.

## Security

- dokk runs as root and controls Docker. Treat access to the panel like SSH access to the server.
- The default bind is `127.0.0.1:7070`. The recommended way in is an SSH tunnel (`ssh -L 7070:127.0.0.1:7070 root@SERVER`).
- If you expose it, put it behind a reverse proxy with TLS (nginx, Caddy, or a dokk app) and restrict with a firewall.
- By default dokk ignores `X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto` and `X-Real-IP`: any client could forge them. The panel's public address (WebAuthn relying party ID and origin, invite links, OAuth metadata and redirects, the GitHub App manifest, the GitLab Redirect URI), the `Secure` flag of the session cookie (set only over TLS) and the IP used by the rate limit of sign-in, 2FA and invites all come from the request's own `Host`, TLS state and connection address. Behind a reverse proxy, an admin lists the proxy's address (IP or CIDR) as trusted: `dokk proxy set 127.0.0.1` (also `PUT /api/proxy {"trusted":[…]}` or the MCP tool `proxy_set`; `dokk proxy show` lists them, `dokk proxy set` with no address clears the list). Only a request that arrives from one of those addresses has its forwarded headers read; the client IP is the first address of `X-Forwarded-For` read from the right that is not a trusted proxy (or `X-Real-IP` when there is no `X-Forwarded-For`). Without a trusted proxy, behind a TLS-terminating proxy security keys are refused (the panel looks like plain HTTP), cookies are not `Secure`, links use `http://` and every client shares the proxy's IP for the rate limit. List only the proxy itself, never a range that clients can connect from. Upgrading from a version that trusted these headers by default: until the proxy is listed, the panel behaves as if reached directly. If forwarded headers arrive from an address that is not in the list, the panel writes a warning to its log (at most one every 10 minutes, with the `dokk proxy set <ip>` to run) and, while the list is empty, shows a banner to admins, but only when that address is a loopback or private one (`127.0.0.0/8`, `::1`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7`, which covers Docker's networks): the banner says to set it only if that IP is your own reverse proxy. Headers from a public address get only the log line, since anyone on the internet can send them. The banner goes away when the list is set or the headers stop for 10 minutes.
- The first admin can only be created once, on first run. Choose strong passwords; failed logins are limited to 8 attempts per IP every 15 minutes.
- Turn on [two-factor authentication](#two-factor-authentication), and require it from everyone if more people have access. The TOTP secret, the recovery codes and the QR code never appear in a URL or in the logs; the QR image is served only to the user who is enrolling.
- Give members the lowest level that works: `operate` lets them read the app's variable values and run commands inside its containers. Sessions and tokens are tied to the user's password: changing it, resetting 2FA or removing the user revokes them immediately. Give each token the smallest scope and validity that works (see [Sessions and API tokens](#sessions-and-api-tokens)).
- Registry credentials stay on the server and are never sent back to the browser.
- The proxy deletes `X-Client-Verify` and `X-Client-S-DN` (and the `X_Client_…` spellings) from every incoming request, on every app; only the proxy sets them, and only on environments with mTLS (see [Client certificates](#client-certificates-mtls-by-path)).
- Certificate private keys go in only (`dokk certs set` on the server, `PUT /api/apps/{name}/cert`, the MCP tool `set_cert`): accepted in the request body, stored as a `0600` file, never logged and never returned by any endpoint or tool.
- The panel's state (`<data>/dokk.db`) and the stored app logs (`<data>/logs.db`) are `0600` files, with their `-wal` and `-shm` companions, in a `0700` directory: readable by root only. Deleted secrets do not linger in the database file: `dokk.db` zeroes what it frees (`secure_delete`) and empties its write-ahead log after every change, so a TOTP secret removed by `reset-2fa` or a replaced GitHub App key is gone from the disk. The `*.migrated` files left by the upgrade still hold the old copies; delete them once you no longer need a downgrade.
- Reading stored app logs takes the same login as the rest of the app; the retention policy is changed on the server, over the API or the MCP, never from a screen of the panel.

## Building from source

Requires Go 1.26 and Node. The UI has no build step, but its one dependency is embedded in the binary from `ui/node_modules`, so a clean checkout needs `npm ci` in `ui/` before anything compiles (`make build`, `make run`, `make test` and `make vet` do it for you; with plain `go build`, run `npm ci --prefix ui` first).

```sh
git clone https://github.com/eduardotorresdev/dokk
cd dokk
make build          # npm ci --prefix ui (first time) + go build -o bin/dokk .
sudo ./bin/dokk -addr 127.0.0.1:7070
```

Development:

```sh
make run            # go run .
make dev            # UI dev server (cd ui && npm run dev)
make check          # go vet, go test, UI syntax + i18n checks
make build-linux    # static linux/amd64 binary in bin/
```

`dokk version`, the MCP `serverInfo.version` and `GET /api/host` (`version`) say which build is running: a release tag, or `git describe` from `make build`, or, with a plain `go build` in a regular clone, `dev+<commit>` (`-dirty` with uncommitted changes). Go does not stamp the commit in a `git worktree`, so build there with `make build`.

### Dependencies

dokk keeps third-party code to a minimum; every module below is in the binary for a stated reason.

| Module | Why |
| --- | --- |
| `golang.org/x/sync` | `errgroup`, to collect the state of the services in parallel |
| `rsc.io/qr` | The QR code of the TOTP enrollment, generated on the server (no external service sees the secret) |
| `github.com/go-webauthn/webauthn` | WebAuthn security keys as a second factor. Parsing CBOR, COSE keys and attestation statements by hand is not safe |

TOTP itself (RFC 6238) uses only the standard library. The rest comes in through `go-webauthn/webauthn` (`go mod why -m <module>` shows the path): `github.com/fxamacker/cbor/v2` and its `github.com/x448/float16` (CBOR decoding), `github.com/go-webauthn/x` (ASN.1, secp256k1 and certificate revocation helpers), `github.com/go-viper/mapstructure/v2` (decoding extension and metadata maps), `github.com/golang-jwt/jwt/v5` (signed FIDO metadata and SafetyNet attestation), `github.com/google/go-tpm` with `golang.org/x/sys` (TPM attestation format), `github.com/google/uuid` (authenticator AAGUIDs), `github.com/tinylib/msgp` and its `github.com/philhofer/fwd` (serialization the library generates for its own types) and `golang.org/x/crypto` (OCSP). The other lines in `go.sum` are only needed by the tests of those modules and are not compiled in.

## CLI and MCP

The same `dokk` binary is also a client for a remote panel, in two thin layers over the same code: a CLI for people and CI, and an MCP server for agents. Both do the same things.

```sh
dokk login https://dokk.example.com   # opens the browser (OAuth + PKCE), saves ~/.config/dokk/credentials.json
dokk apps                             # table with status, image and URL
dokk release --app web --bump minor --install
```

In CI, set `DOKK_URL` and `DOKK_TOKEN` (a manual API token, `dokk_...`, with a scope and a validity of 7, 30 or 90 days; see [Sessions and API tokens](#sessions-and-api-tokens)) instead of logging in; they take precedence over the saved credential.

| CLI | MCP tool | What it does |
| --- | --- | --- |
| `dokk login [url]` / `logout` / `whoami` | `login {url}` | Browser login and the saved credential |
| `dokk apps` | `list_apps` | Apps with status, image and URL |
| (panel or API only) | `create_app {name, image?, port?, env?, variables?}` | Creates an app, with no domain (add one with `set_domains`) |
| `dokk status <app> [--env e]` | `app_status {app, env?}` | Image, version, commit, URL, processes, checks |
| `dokk logs <app> [--env e] [-n N] [--before <cursor>]` | `app_logs {app, env?, lines?, before?}` | Last lines of the stored app log, each with its time and version; `before` pages back (see [Logs](#logs)) |
| `dokk logs policy show\|set\|reset [app] [--env e] [--max-age 14d] [--max-size 200MB] [--data <dir>]` (on the server) | `logs_policy_show` / `logs_policy_set` / `logs_policy_reset` `{app?, env?, max_age?, max_size?}` | Log retention: the global default, or one environment's override when `app` is given |
| `dokk start\|stop\|restart <app> [--env e]` | `start_app` / `stop_app` / `restart_app` | Runs the action and waits for it (start/restart: until healthy) |
| `dokk exec <app> [--env e] [--run] [--process web] -- <cmd…>` | `exec {app, command, env?, mode?, process?}` | Runs a command **inside the app's container** (never on the host); the CLI exits with the remote exit code |
| `dokk releases <app> [--env e]` | `list_releases` | Releases of the linked repository (GitHub or GitLab), the installed one marked (also when the app runs an image by digest) |
| `dokk versions <app> [--env e]` | `list_versions` | Deploy history of the environment, with the id that `rollback --version` takes |
| `dokk install <app> <tag> [--env e] [--no-hooks]` | `install_release {app, tag, env?, dir?, skip_hooks?}` | Installs a tag of the app's image, with the `dokk.yml` hooks, and waits until healthy |
| `dokk rollback <app> [tag] [--version <history-id>] [--env e] [--no-hooks]` | `rollback_release {app, version?, version_id?, env?, dir?, skip_hooks?}` | Installs the given registry tag, or the deploy `<history-id>` from `dokk versions`, or, with neither, the highest stable registry version below the current one |
| `dokk release --app <app> [--env e] …` | `create_release {app, bump\|version, dir, image?, platform?, …}` | Next version → commit pushed? → `docker buildx build --platform linux/amd64 --push` → tag + release on GitHub or GitLab → optional install |
| `dokk build-log <app> <id> [--env e]` | `build_log` | Log of a build |
| `dokk env list <app>` / `env create <app> <env>` / `env remove <app> <env> [--yes]` | `list_envs` / `create_env` / `remove_env` | Environments of an app (see [Environments](#environments)) |
| `dokk network list` / `network create\|remove <net>` / `network connect\|disconnect <net> <app> [--env e]` | `list_networks` / `create_network` / `remove_network` / `connect_network` / `disconnect_network` | Shared networks (see [Networks](#networks)) |
| `dokk domains set <app> [domain…] [--env e]` | `set_domains` | Replaces the environment's domains (HTTPS automatic) |
| `dokk port set <app> <port> [--env e]` | `set_port` | Container port that receives the traffic |
| `dokk mounts set <app> [host:container[:ro]…] [--env e]` | `set_mounts {app, mounts, env?}` | Replaces the environment's volumes (recreates the container) |
| `dokk certs set <app> --cert <file> --key <file>` / `certs remove <app>` / `certs show <app>`, each with `[--env e] [--data <dir>]` | `set_cert {app, cert_file, key_file, env?}` / `remove_cert` / `show_cert` | Custom certificate (see [HTTPS](#https-and-certificates)). The CLI command runs on the server; the tools go through the API |
| `dokk mtls set <app> --ca <file> [--path <p>…] [--cn <name> \| --subject <dn>]` / `mtls remove <app>` / `mtls show <app>`, each with `[--env e] [--data <dir>]` | `set_mtls {app, ca_file, paths?, cn?, subject?, env?}` / `remove_mtls` / `show_mtls` | Optional client certificate on the environment, required on the paths given (see [Client certificates](#client-certificates-mtls-by-path)). Admin only; the CLI command runs on the server, the tools go through the API |
| `dokk config get\|set\|unset builder [value]` / `config list` | `config {action, key, value?}` | This machine's config (the builder, see [Builder](#builder)); not the app's variables |
| `dokk token list` / `token revoke <id>` | `token_list` / `token_revoke {id}` | Manual API tokens (see [Sessions and API tokens](#sessions-and-api-tokens)). Creating one is only possible in the panel (Settings → API tokens), by design |
| `dokk github link <app> <repo> [--force]` | `github_link {app, repo, force?}` | Links the app to a GitHub repository the GitHub App already sees (operate permission is enough); a repository already linked to another app is refused with `409` (admin only: `--force`); the error carries the install address when the App does not see it |
| `dokk proxy body-limit <app> <size>` / `proxy body-limit show <app>` / `proxy body-limit remove <app>`, each with `[--env e]` | `set_body_limit {app, size, env?}` / `show_body_limit` / `remove_body_limit` | Request body limit of the environment (see [Request body limit](#request-body-limit)); operate permission |
| `dokk proxy access-log <app> on [--path <p>…]` / `off` / `show`, each with `[--env e]`; `dokk logs <app> --access [--path <p>…]` | `set_access_log {app, paths?, env?}` / `remove_access_log` / `show_access_log`; `app_access_log {app, paths?, lines?, before?}` | Per-environment proxy access log (see [Access log](#access-log)); operate to turn it on or off, view to read |
| `dokk rate-limit show` / `rate-limit set <n>` | `rate_limit_show` / `rate_limit_set {per_minute}` | Requests per minute per token (admin) |
| `dokk user reset-password <email> [--data <dir>]` / `user reset-2fa <email> [--data <dir>]` | none, on purpose | On the server only: sets a temporary password, or removes the user's two-factor authentication; both revoke the user's sessions and tokens (see [Users and permissions](#users-and-permissions)) |
| `dokk help` | `tools/list` | List of commands |

Everything the CLI does has an MCP tool; the only commands without one are those about this machine (`logout`, `whoami`, `config list`, `version`, `help` and `mcp` itself) and `user reset-password` / `user reset-2fa`, which are a security boundary. The CLI and the MCP act with the permissions of the user who owns the token, cut down by the token's scope. Creating an app and editing its environment variables is done in the panel (or the HTTP API); neither the CLI nor the MCP has a command for them. Per-app commands take `--env <env>` after the command (default `prod`); MCP app tools take an optional `env`. Everything that lists or shows something takes `--json` for scripts. On an interactive terminal the CLI uses colors, spinners and boxes; when piped, in CI (`CI=true`), with `NO_COLOR` or `TERM=dumb` it prints plain text with timestamps. The MCP server never prints colors: tool results are plain text, with ANSI stripped from logs and command output, and errors say what to do next.

`dokk release` flags: `--app`, `--bump patch|minor|major`, `--version`, `--dir`, `--notes`, `--install`, `--prerelease`, `--image` (override the image repository), `--platform`, `--builder`, `--no-hooks`, `--json`. It needs `git` and a builder (docker buildx or podman, see [Builder](#builder)) logged in to the app's registry, an app that deploys from an image and is linked to a GitHub or GitLab repository (see [Git providers](#git-providers-github-and-gitlab)). A non-zero exit code means failure.

**Versions.** The next version starts from the highest of the app's git tags (in its tag format, e.g. `back@{version}`) and the semver tags already in the image's registry, so a registry ahead of the repository releases is never overwritten. On the remote's default branch the version is a stable bump (`--bump`, default patch). On any other branch it is a **hash version**, `<next patch of the highest stable>-sha.<UTC commit time YYYYMMDDHHMMSS>.g<sha7>`, published as a prerelease; `--bump` is refused there. `--version` always wins.

### Git providers (GitHub and GitLab)

`dokk release` creates the tag and the release on the server side, in the repository linked to the app (Settings tab of the app: provider, repository picked from a list, tag format such as `v{version}` or `back@{version}`). The panel's **Settings** page has one card per provider:

- **GitHub**: "Connect to GitHub" creates a private GitHub App for this panel through the App Manifest flow (one click; the App needs `contents: write`), then you install it on the repositories you want.

  **Connecting from the app.** In an app's Settings tab, **Connect GitHub** does the whole trip in the same tab. Without a GitHub App it creates one (admin only: a member who can operate the app sees "ask an admin to set up GitHub"), then sends you to install it; with the App already there it goes straight to the install/update page. Coming back, dokk compares the repositories the App can see with the ones it saw before you left: **one new repository** is linked to the app automatically (with a toast); **several** are listed for you to pick; **none** (you cancelled, or changed nothing) returns to the app with a notice, never an error. Operating the app is enough to use the button and to link. How the trip is protected: the `state` that travels in `installations/new?state=` is a random 160-bit value only the panel knows (so it cannot be forged), single use, valid for 10 minutes and tied to your browser session. GitHub does not promise to return it, so the panel also keeps one pending return per session (single use, 10 minutes) and uses it when `state` is missing; a `state` that is present but reused, expired or from another session is refused. The first real call to the App's setup URL is logged (parameter names only, never values). The setup and callback URLs use `X-Forwarded-Host` only from a trusted proxy (see Security). Without a browser: `dokk github link <app> <owner/repo>` (MCP `github_link {app, repo}`, `POST /api/apps/{name}/github/link`) links a repository the App already sees; if it is not installed there, the error carries the install address. A repository that is already linked to **another app** is refused (`409`, "the repository X is already linked to another app"; the other app's name is shown only to who can see it); an admin can force it with `--force` (`force:true`). The same rule keeps **Connect GitHub** from linking such a repository on its own, and the admin's manual link (the app's Repository card, `PUT /api/apps/{name}/repo`) gets the same `409` naming the other app; the card then asks before resending with `force` (the same rule applies to GitLab repositories). For GitHub Enterprise Server, start the panel with `DOKK_GITHUB_URL` (web) and `DOKK_GITHUB_API_URL` (API).
- **GitLab** (gitlab.com or self-managed): GitLab has no manifest flow, so there is one manual step. Set the GitLab URL, open the applications page the card links to (your user's, or a group's) and create an application with the values the card shows ready to copy: name `dokk-<host>`, Redirect URI `<panel origin>/gitlab/callback`, **Confidential** checked, scope `api`. If your self-managed GitLab has an expired or self-signed certificate, start the panel with `-gitlab-insecure-tls` (or `DOKK_GITLAB_INSECURE_TLS=1`): only that GitLab host and its subdomains skip verification; the CLI never talks to GitLab directly, so it needs nothing. Paste the Application ID and Secret, then "Connect to GitLab" runs OAuth (authorization code + PKCE). The access and refresh tokens are kept in `<data>/dokk.db` (0600) and refreshed automatically (gitlab.com tokens last 2 h); "Disconnect" revokes them. The project list shows projects where the connected user is at least Developer.

Links live in `<data>/dokk.db` with a `provider` field (links without it are GitHub). The API is `/api/repos` (repositories of every connected provider) and `/api/apps/{name}/repo[/releases]`; the older `/api/apps/{name}/github[/releases]` routes remain as aliases, and the client falls back to them on older servers.

Registry tags (versions, rollback, the digest → tag lookup) work with any registry that speaks the Docker Registry v2 token protocol (ghcr.io, registry.gitlab.com or a self-managed GitLab registry, Harbor…): dokk follows the `WWW-Authenticate` challenge of `/v2/`, using the registry login saved on the server.

### `dokk.yml`

The client looks for `dokk.yml` (or `dokk.yaml`, `dokk.json`) from `--dir` (default: the current directory) up to the git root:

```yaml
apps:
  pbs-back:
    build: { context: ., dockerfile: api/Dockerfile }   # default: context = dir, dockerfile = <context>/Dockerfile
    hooks:
      pre-install: ops/dokk/backup-pb.sh                 # relative to the repo root
      post-install: ""                                   # optional
    config: { PBS_BUILD_VERSION: "{version}" }           # set before each install
  pbs-back-qa:
    build: { context: ., dockerfile: api/Dockerfile }
```

The parser covers only this subset of YAML: maps (block and `{ a: b }`), strings (plain, `'single'`, `"double"`) and lists of strings, with `#` comments.

**Hooks run on the client machine** (your laptop, the MCP server's machine or the CI runner), never on the server: `sh -c <hook>` with the repo root as cwd, the output in the progress. They wrap every install: `dokk install`, `dokk release --install`, `dokk rollback` and the MCP tools. A failing `pre-install` aborts before anything touches the app, and the error names the hook; a failing `post-install` marks the result as failed (the install already happened). Besides the process environment, hooks get:

| Variable | Value |
| --- | --- |
| `ACTION` | `install` or `rollback` |
| `APP`, `DOKK_URL` | the app and the panel |
| `FROM_IMAGE`, `TO_IMAGE` | the current and the target image |
| `FROM_VERSION`, `TO_VERSION` | their tags (for an image pinned by digest, the tag the registry resolves for it) |
| `FROM_DIGEST`, `TO_DIGEST` | the digest, when the image is pinned as `repo@sha256:…` |

`--no-hooks` skips them only after typing the app name (or with `--yes` in scripts); the MCP `skip_hooks` parameter is meant to be used only when the user asks, and is refused without `confirm` set to the app name.

**`config`** sets app variables before each install, so the new image already starts with them. Each change is a rollout the CLI waits for. If the app was running and does not come up with the new value, the value is not kept, the previous version comes back and the install is aborted. If the app was already down, the value is stored even if it stays down (and the install is aborted with that message); if it is stopped, the value is stored without being tried. Placeholders: `{version}` (semver, e.g. `2.9.1`), `{tag}` (git tag, e.g. `back@2.9.1`), `{image}` and `{sha}` (the release commit).

### Builder

The image is built **on the client machine**, with the builder that machine has: podman on a Mac, `docker buildx` in CI. The builder is per machine, so it is never in `dokk.yml`.

| Builder | Commands |
| --- | --- |
| `docker` | `docker buildx build --platform … -t <image> [-f …] --push <context>` |
| `podman` | `podman build --platform … -t <image> [-f …] <context>`, then `podman push <image>` |
| `auto` (default) | `docker` if `docker buildx version` works, else `podman` (on the PATH or `/opt/podman/bin/podman`), else an error asking to install one or configure it |

Precedence: `--builder` (`dokk release`, `builder` in `create_release`) > `DOKK_BUILDER` > `~/.config/dokk/config.json` (`{"builder":"podman"}`, 0600, next to `credentials.json`) > `auto`. A binary path also works (`DOKK_BUILDER=/opt/podman/bin/podman`); the kind comes from its name.

```sh
dokk config set builder podman     # or a path; `unset` goes back to auto
dokk config get builder
dokk config list                   # effective value and where it came from (flag/env/config/auto)
```

The MCP `config` tool (`{action: get|set|unset, key: "builder", value?}`) writes the same file. The release step shows the builder used ("Build e push (podman)"). Logging in to the registry is the machine's job (`docker login` / `podman login`); when a push is refused for auth, the error says which command to run, e.g. `podman login ghcr.io`.

GitHub Actions example:

```yaml
name: Release app
on:
  workflow_dispatch:
    inputs:
      bump: { type: choice, options: [patch, minor, major], default: patch }
jobs:
  release:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: docker/setup-buildx-action@v3
      - uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}
      - name: Install dokk (client only)
        run: |
          curl -fsSL https://eduardotorresdev.github.io/dokk/install.sh | DOKK_CLIENT_ONLY=1 sh
          echo "$HOME/.local/bin" >> "$GITHUB_PATH"
      - name: Release
        env:
          DOKK_URL: https://dokk.example.com
          DOKK_TOKEN: ${{ secrets.DOKK_TOKEN }}
        run: dokk release --app web --bump ${{ inputs.bump }} --install
```

MCP in Claude Code (log in first with `dokk login`, or ask Claude to call the `login` tool):

```sh
claude mcp add dokk -- dokk mcp
```

The MCP server sends a short usage guide in its `initialize` response, so the agent knows the release flow and the rules (no installs nobody asked for, never `skip_hooks` unless asked). For an agent without the MCP, or to paste into a prompt, the full guide is at [`llms.txt`](https://eduardotorresdev.github.io/dokk/llms.txt).

## Release process

Releases are built by GitHub Actions. Push a tag and the workflow builds `linux/amd64`, `linux/arm64`, `darwin/amd64` and `darwin/arm64` archives, generates `checksums.txt` and publishes a GitHub Release:

```sh
git tag v0.2.0
git push origin v0.2.0
```

The install script always points at the latest release unless `DOKK_VERSION` is set.

## Contributing

Issues and pull requests are welcome. Before opening a PR:

1. run `make check`;
2. keep UI strings in all three locales (`ui/src/locales/{en,es,pt-BR}`); `make check` fails on missing keys;
3. for Docker/Swarm interactions, add a test alongside the code in `swarm/`.

If you're unsure whether something fits, open an issue first.

## Acknowledgements

dokk stands on [Docker](https://www.docker.com) (Swarm mode) and [Caddy](https://caddyserver.com), which do the real work of running apps and serving HTTPS, and on:

- **[shablon](https://github.com/ganigeorgiev/shablon)** by [Gani Georgiev](https://github.com/ganigeorgiev) (MIT) is the tiny no-build reactive UI library dokk's entire frontend is written with. No bundler, no framework runtime, just ES modules served by the Go binary. It made the panel small and fast and was a joy to work with. Thanks, Gani.

## License

[MIT](LICENSE)

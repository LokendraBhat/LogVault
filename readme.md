# LogVault ⬡

> Open-source Docker app to browse, view, tail, and download server logs from `/app/logs` via a clean web UI. Supports folder navigation, live tail streaming, full file viewer with keyword search, and optional session-based auth. Built in Go on a `scratch` base image (~9.21 MB).

---

## Features

- 📁 Browse nested log directories like a file explorer
- 👁️ View full file content with line numbers and keyword search
- ⬇️ One-click download for any log file
- 📡 Live tail via Server-Sent Events (SSE) with real-time keyword filter
- 🔍 Keyword search with highlight, prev/next navigation, and filter mode
- 🔃 Sortable table columns — click Name, Size, or Modified to sort (asc/desc)
- 🔐 Optional session-based login page (env-driven, no config files)
- 🔒 Login lockout after repeated failed attempts (`MAX_LOGIN_ATTEMPTS` / `LOGIN_LOCKOUT_HOURS`)
- 🗂️ Mount multiple services under `/app/logs/<service>`
- 🌐 `BASE_PATH` support for reverse proxy subpath deployments
- 🖼️ Custom logo/favicon across every page via `LOGO_URL` or a mounted `LOGO_PATH` file
- 🐳 Final Docker image built on `scratch` — ~9.21 MB, zero OS overhead
- 🛡️ Path traversal blocked, logs mounted read-only, `HttpOnly` session cookies
- 🤖 Built-in **MCP server** (`/mcp`) so AI assistants can list, tail, and search logs
- 🔌 Read-only **JSON API** (`/api/files`, `/api/read`, `/api/search`) with bearer-token auth
- 🌍 **Multi-host sources**: deploy the read-only LogVault agent on each worker and browse all hosts from one central UI/API/MCP
- 👥 Optional **per-user RBAC** with flat groups, folder grants, PBKDF2 password hashes, and per-user API/MCP tokens

---

## Architecture

```
golang:alpine  ── build stage (compiles static binary, CGO_ENABLED=0)
     │
     └── scratch ── runtime stage (binary + CA certs only, ~9.21 MB)
```

---

## Quick Start

### 1. Clone & configure

Edit `docker-compose.yml` to mount your service log directories:

```yaml
volumes:
  ## Format: /host/path/to/logs:/app/logs/<service-name>:ro
  - /app/api/logs:/app/logs/api:ro
  - /app/identity/logs:/app/logs/identity:ro
```

Each mounted path becomes a browsable folder in the UI.

The container runs as non-root `65532:65532`, so mounted logs must be readable by that UID/GID (directories need `r-x`, files need `r`). If your apps write group-readable logs (for example `640 root:adm`), keep `user: "65532:65532"` and list the host log group IDs under `group_add`:

```yaml
user: "65532:65532"
group_add:
  - "1001"   # app A log group
  - "1002"   # app B log group
```

Alternatively, set `user` to the app's own non-root UID:GID (e.g. `"1000:1000"`). Check ownership with `stat -c '%u:%g %a %n' <path>`. Avoid `chmod o+r` on sensitive logs; use groups or ACLs, and make sure log rotation preserves the group.

### 2. Run

`docker-compose.yml` enables login as `admin` but ships no password. Put one in a `.env` file next to it, or compose refuses to start:

```bash
AUTH_PASSWORD=your-secret-password
```

```bash
docker compose up -d
```

Open [http://localhost:8080/logvault/](http://localhost:8080/logvault/) (the sample config sets `BASE_PATH: "/logvault"`)

---

## Multi-Host Sources (Agent)

The same binary includes a small read-only agent for other machines. The central LogVault keeps auth, UI, API, and MCP; each worker only serves its configured log root.

On each worker, run `logvault agent` (same image, override the command) with:

```yaml
services:
  logvault-agent:
    image: ghcr.io/tspry/logvault:latest
    command: ["agent"]
    user: "65532:65532"
    environment:
      LOGS_DIR: /app/logs
      AGENT_LISTEN: ":9090"
      AGENT_TOKEN: "replace-with-a-long-random-token"
    volumes:
      - /var/log:/app/logs:ro
    ports:
      - "10.0.0.11:9090:9090"   # private interface only
```

On the central instance, mount a sources file and set `SOURCES_FILE=/app/sources.json`:

```json
{
  "web-01": {"url": "https://web-01:9090", "token": "the-same-agent-token"},
  "web-02": {"url": "http://10.0.0.12:9090", "token": "another-agent-token"}
}
```

Remote sources then appear at the root of the browser (for example `web-01:`), and paths can be source-qualified everywhere: `/browse/web-01:/nginx`, `/api/read?path=web-01:/nginx/access.log`, `/view/web-01:/nginx/access.log`. Local paths work unchanged (or explicitly with `local:/...`).

- The agent exposes read-only `/v1/files`, `/v1/read`, `/v1/search`, `/v1/stat`, `/v1/download`, and `/v1/tail` endpoints protected by `AGENT_TOKEN` (constant-time bearer check).
- Run agents only over a private network/VPN; for untrusted networks terminate TLS/mTLS in front of the agent. If that certificate comes from your own CA, mount the CA file into the central container and set `SSL_CERT_FILE` to its path; an untrusted certificate shows as "remote source unavailable". Do not send `AGENT_TOKEN` over plain HTTP across networks you don't trust.
- `AGENT_TOKEN` opens every log under that agent's `LOGS_DIR`, so RBAC only protects access through the central server. Use a different token per agent.
- Update the agents together with the central server: reading, searching and tailing remote logs runs on the agent, so fixes apply only once it is updated.
- If an agent is offline or unreachable, that source returns an error (HTTP 502 in the central UI and API); it reconnects on the next request. A rejected agent token also shows as a 502, with the reason. A search or listing that takes the agent longer than 60 seconds returns HTTP 504; try a smaller folder or time range. No log data is stored centrally.

---

## File Viewer

Click **≡ View** on any log file to open the full file viewer:

- Line numbers with scrollable content
- **Search** input (or press `Ctrl+F`) — highlights all keyword matches in amber
- `↑` / `↓` buttons or `Enter` / `Shift+Enter` to jump between matches
- **Filter** toggle — hides non-matching lines entirely
- Files over 5 MB show only the last 5 MB with a warning banner

---

## Live Tail

Click **⊞ Tail** to open the real-time log tail:

- Opens with the last 200 lines for context, then streams new lines via Server-Sent Events
- Only complete lines are sent — half-written lines are held until their newline arrives
- Follows log rotation (rename + new file) and truncation (`copytruncate`), with a marker in the view
- Auto-reconnects and resumes after the last line received; if lines were lost meanwhile (log rotated, or more than 8 MB written), a marker says so
- Right after a rename, lines the app still writes to the old file are not shown
- A tail of a symlink such as `current.log` moves to the new file when the link changes (checked every 15 seconds)
- New lines are batched into one event per poll, keeping high-volume logs cheap to stream
- Heartbeat every 15s keeps reverse proxies (nginx `proxy_read_timeout`) from dropping idle streams
- Streams end after logout or session expiry (checked every 15 seconds)
- **Filter** input in the toolbar — matching lines are highlighted, non-matching lines are dimmed
- **↺ Clear** button clears the view and keeps following from the current position

---

## AI Access (MCP Server)

LogVault includes a built-in [Model Context Protocol](https://modelcontextprotocol.io) server at `/mcp`
(Streamable HTTP transport), so AI assistants like Claude Code, Claude Desktop, or Cursor can
browse and investigate your logs directly. It is read-only and bounded to `/app/logs`.

### 1. Set a token

```yaml
environment:
  API_TOKEN: "<output of: openssl rand -hex 32>"
```

### 2. Connect your AI client

**Claude Code**

```bash
claude mcp add --transport http logvault https://your-host/logvault/mcp \
  --header "Authorization: Bearer <API_TOKEN>"
```

**Other MCP clients** (JSON config — exact key names vary slightly per client)

```json
{
  "mcpServers": {
    "logvault": {
      "type": "http",
      "url": "https://your-host/logvault/mcp",
      "headers": { "Authorization": "Bearer <API_TOKEN>" }
    }
  }
}
```

Then just ask: *"Check the api logs for errors in the last hour"* or *"Why is nginx returning 502s?"*

### Tools

| Tool | What it does |
| --- | --- |
| `list_logs` | List folders/files (optionally recursive) with size and modified time; `time_range=true` adds each file's first/last log timestamp |
| `read_log` | Tail the last N lines, read a **time window** (`from` / `to`), or page by line with `offset` / `limit` (max 2000 lines per call, continue with `cursor`) |
| `search_logs` | grep a file or whole folder — keyword or regex, case-insensitive by default, optional context lines, filename glob, and time window |

Responses are capped (lines, matches, files scanned, line length) so a single call can't flood the AI's context. One reply holds at most 512 KB of log text. If a search result has `files_unreadable`, some files could not be read (no permission or damaged), so the result is incomplete. Only a few searches run at the same time (one per CPU, at least two); the rest take turns. Each user has their own place in the queue, so sending many searches does not hold up others; without RBAC, users are told apart by IP address.

A search query can be at most 1000 bytes, and very complex regular expressions are rejected or only applied to the first part of very long lines. A `note` in the reply says when lines or times were left out.

### Time ranges

Ask for *"this morning's api log"* and the AI can call `read_log(path="api/app.log", from="06:00", to="12:00")`
instead of only seeing the latest lines.

- `from` (inclusive) / `to` (exclusive) accept `06:00` (today), `2026-12-10 06:00`, RFC 3339, `today`, `yesterday`, `-2h`, `30m ago`
- Timestamps are detected automatically: ISO 8601 / `2026-12-10 06:00:01` (Laravel, Python, Go, JSON logs),
  syslog `Dec 10 06:00:01`, and nginx/Apache `[10/Dec/2026:06:00:01 +0000]`
- The time can also be at the end of a JSON line (Docker, logrus); `UTC`, `GMT` and offsets such as `+05:45` in the line are respected
- Lines without a timestamp (stack traces) stay with the entry above them, and so do indented lines that contain a date
- For logs without a zone, windows around the autumn clock change can miss entries
- On plain files the start time is found by binary search, so a window deep inside a multi-GB file is instant
- Times without a zone use the container timezone — set `TZ` (e.g. `Asia/Kathmandu`) to match your logs

### Rotated & compressed logs

Gzipped files (`app.log.2.gz`) are decompressed transparently by all tools and the JSON API; the web UI only offers **Download** for them. If a window isn't in `app.log`,
the response says so and `list_logs` with `time_range=true` shows which rotated file covers it.

---

## JSON API

The same functionality as plain HTTP endpoints, for scripts and dashboards. Send
`Authorization: Bearer <API_TOKEN>` (a logged-in browser session also works).

| Endpoint | Query params |
| --- | --- |
| `GET /api/files` | `path`, `recursive`, `time_range` |
| `GET /api/read` | `path` (required), `tail`, `offset`, `limit`, `from`, `to`, `cursor` |
| `GET /api/search` | `q` (required), `path`, `regex`, `case_sensitive`, `context`, `limit`, `glob`, `from`, `to` |

```bash
TOKEN=...; HOST=http://localhost:8080/logvault   # without BASE_PATH: http://localhost:8080
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/files?recursive=true"
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/read?path=api/app.log&tail=100"
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/search?q=timeout|refused&regex=true&context=2"
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/read?path=api/app.log&from=06:00&to=12:00"
```

Listing the top level (empty `path`) also shows remote sources such as `web-01:`. Recursive listing and search of the root cover only the local source; pass `web-01:/` to cover a remote one. The MCP tools behave the same way.

| Auth setup | API / MCP access |
| --- | --- |
| `API_TOKEN` set | Bearer token (or logged-in session) required. Without a login, the web UI itself stays open |
| No `API_TOKEN`, login enabled | Logged-in browser session only |
| No `API_TOKEN`, no login | Open — same as the UI |

---

## Reverse Proxy / Subpath Deployment

LogVault supports being served under a URL subpath via the `BASE_PATH` env var.

### Nginx config

```nginx
location /logvault/ {
    proxy_pass         http://logvault:8080/logvault/;
    proxy_set_header   Host              $host;
    proxy_set_header   X-Real-IP         $remote_addr;
    proxy_set_header   X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_set_header   X-Forwarded-Proto $scheme;
}
```

### docker-compose env

```yaml
environment:
  BASE_PATH: "/logvault"
```

All internal links, redirects, breadcrumbs, form actions, and cookie paths are automatically prefixed.

Set `TRUST_PROXY=true` so login lockout sees the real client IP (the last `X-Forwarded-For` entry); without it, all clients share the proxy's IP. Set it only when all traffic comes through your own proxy, otherwise clients can fake their IP. For HTTPS sites, also set `COOKIE_SECURE=true`.

---

## Authentication

Authentication is **disabled by default**. There are two ways to enable it: legacy single-user env auth, or per-user RBAC with a JSON file. When `RBAC_FILE` is set, it takes precedence and `AUTH_USER`, `AUTH_PASSWORD`, and `API_TOKEN` are ignored.

### Legacy single-user login

Set both env vars to enable the login page (with only one of them, LogVault refuses to start):

```yaml
environment:
  AUTH_USER: "admin"
  AUTH_PASSWORD: "your-secret-password"
```

### RBAC (users, groups, tokens)

Set `RBAC_FILE=/app/rbac.json` and mount the file. Passwords and API tokens are stored only as hashes.

Generate hashes with the same binary:

```bash
printf 'your-password\n' | docker run --rm -i ghcr.io/tspry/logvault:latest hash-password
docker run --rm ghcr.io/tspry/logvault:latest new-token
```

`new-token` prints the token once and its `sha256` for the JSON file. Example:

```json
{
  "groups": {
    "admins": {"allow": ["*"]},
    "web-team": {"allow": ["local:/api", "local:/team-a", "web-01:/nginx"]},
    "nginx": {"allow": ["web-01:/nginx"]}
  },
  "users": {
    "admin": {"password_hash": "pbkdf2-sha256$600000$<salt>$<hash>", "groups": ["admins"]},
    "alice": {
      "password_hash": "pbkdf2-sha256$600000$<salt>$<hash>",
      "groups": ["web-team"],
      "allow": ["local:/notes"],
      "tokens": [{"name": "laptop", "sha256": "<64-char sha256 hex>"}]
    }
  }
}
```

- Effective grants are `user.allow` plus all listed groups' `allow`.
- Grant forms: `"*"` (everything), `"source:*"` (whole source), `"source:/folder"` (folder subtree). `local` is the local log root; remote agent IDs come from `SOURCES_FILE`. Prefix matching is folder-boundary aware (`/api` does not match `/api2`), and folder names may contain spaces.
- A folder grant may end in `*` to match every file or folder whose name starts that way, including ones created later: `"source:/pods/shop_web-*"` covers `/pods/shop_web-1` and `/pods/shop_web-2`, not `/pods/shop_db-1`. The `*` only works at the end and doesn't match across a `/`. Useful for Kubernetes pod logs, whose folder names change with every new pod.
- Missing grants mean no access (deny by default). Users without grants see nothing.
- Granting a folder that is itself a symlink does not work; grant its target instead. Startup prints a warning for granted local folders that are symlinks or don't exist.
- Keep `rbac.json` and `sources.json` out of git (this repo's `.gitignore` covers both). Changes require a container restart; in-memory sessions reset. Invalid or unknown config fails startup.
- Per-user tokens work as `Authorization: Bearer <token>` on `/api/*` and `/mcp` and inherit that user's permissions. In RBAC mode the legacy global `API_TOKEN` is ignored.
- Permissions are enforced across the UI, downloads, live tail, JSON API, MCP tools, and remote agent scopes, including symlinks that point outside a granted folder.

| Behaviour | Detail |
| --- | --- |
| Auth disabled | All pages accessible without login |
| Legacy auth enabled | Single login user via env vars |
| RBAC enabled | Per-user login + API tokens, folder grants via groups |
| Session TTL | 8 hours by default, configurable via `SESSION_TTL_HOURS` (in-memory, resets on container restart) |

---

## Endpoints

All endpoints are prefixed with `BASE_PATH` when set (e.g. `/logvault/browse/`).

| Endpoint | Description |
| --- | --- |
| `GET /` | Redirects to `/browse/` |
| `GET /browse/` | Root log directory browser |
| `GET /browse/<path>` | Browse a subdirectory |
| `GET /view/<path>` | View full file content with search |
| `GET /tail/<path>` | Live tail viewer page |
| `GET /tail-stream/<path>` | SSE stream (used by tail page). `?n=` backlog lines (default 200, max 2000); resumes via `Last-Event-ID` or `?since=<id of the last event>` (a plain byte offset also works) |
| `GET /download/<path>` | Download a log file |
| `GET /api/files` | JSON directory listing (API auth) |
| `GET /api/read` | JSON read / tail of a file (API auth) |
| `GET /api/search` | JSON keyword / regex search (API auth) |
| `POST /mcp` | MCP server endpoint for AI assistants (API auth) |
| `GET /logo` | Serves the `LOGO_PATH` file — always public |
| `GET /login` | Login page (only when auth is enabled) |
| `POST /logout` | Clears session cookie |

---

## Configuration

Configuration is via environment variables plus optional `SOURCES_FILE` JSON.

| Variable | Default | Description |
| --- | --- | --- |
| `BASE_PATH` | _(unset)_ | URL prefix for reverse proxy (e.g. `/logvault`). No trailing slash. |
| `SOURCES_FILE` | _(unset)_ | JSON file defining remote LogVault agents, e.g. `{"web-01":{"url":"https://web-01:9090","token":"..."}}`. When unset, only the local source exists. |
| `RBAC_FILE` | _(unset)_ | JSON file enabling per-user/group folder permissions and per-user tokens. When set, overrides `AUTH_USER`/`AUTH_PASSWORD`/`API_TOKEN`. |
| `AUTH_USER` | _(unset)_ | Username for legacy single-user login. Auth disabled if both are blank; startup fails if only one is set. Ignored when `RBAC_FILE` is set. |
| `AUTH_PASSWORD` | _(unset)_ | Password for legacy single-user login. See `AUTH_USER`. Ignored when `RBAC_FILE` is set. |
| `PORT` | `8080` | Port the server listens on. |
| `LOGO_URL` | _(unset)_ | Image URL or `data:` URI to use as the logo instead of the default icon. Shown on the login page, navbar, tail, and viewer pages. Ignored if `LOGO_PATH` is also set. |
| `LOGO_PATH` | _(unset)_ | Path to a logo file mounted into the container (e.g. `/app/logo.png`). Served publicly at `/logo`; takes priority over `LOGO_URL`. |
| `SESSION_TTL_HOURS` | `8` | Session lifetime in hours before requiring re-login. |
| `MAX_LOGIN_ATTEMPTS` | `5` | Failed login attempts per client IP + username (IPv6: per /64) before a temporary lockout. |
| `LOGIN_LOCKOUT_HOURS` | `1` | Longest lockout. The first one is 1 minute and doubles with each further failure up to this. Resets on restart. |
| `TRUST_PROXY` | `false` | Take the client IP from the last `X-Forwarded-For` entry. Set only when all traffic comes through your own reverse proxy. |
| `COOKIE_SECURE` | `false` | Set the `Secure` flag on the session cookie. Use for HTTPS sites. |
| `API_TOKEN` | _(unset)_ | Legacy global bearer token for `/api/*` and `/mcp`. Ignored when `RBAC_FILE` is set. See [AI Access](#ai-access-mcp-server). |
| `TZ` | `UTC` | Timezone for log timestamps without a zone and for `from`/`to` like `06:00`. Zone data is built in. |
| `LOGS_DIR` | `/app/logs` | Log root directory. Only needed when running the binary outside Docker. |
| `AGENT_TOKEN` | _(required)_ | `logvault agent` only: bearer token the central server must send. |
| `AGENT_LISTEN` | `:9090` | `logvault agent` only: address to listen on. |
| `SSL_CERT_FILE` | _(built in)_ | CA file to trust for `https://` agents, if their certificate comes from your own CA. |

---

## Volume Convention

Mount each service's log directory under `/app/logs/<name>`:

```yaml
volumes:
  - /app/api/logs:/app/logs/api:ro
  - /app/identity/logs:/app/logs/identity:ro
  - /var/log/nginx:/app/logs/nginx:ro
```

This makes each service appear as a top-level folder in the browser.

---

## Image Size

| Stage | Base | Approx. Size |
| --- | --- | --- |
| Build | `golang:alpine` | ~350 MB |
| **Final** | **`scratch`** | **~9.21 MB** |

---

## Security Notes

- Compiled with `CGO_ENABLED=0` — fully static, no libc dependency
- Mount logs as `:ro` (read-only) to prevent any writes
- Path traversal is rejected and files are opened through `os.Root`, confined to the logs root, so symlinks or junctions escaping the root are rejected
- No shell or OS utilities inside the final image — minimal attack surface; the container runs as non-root (`USER 65532:65532`)
- Session tokens are 16-byte cryptographically random hex strings
- Session cookie is `HttpOnly` and `SameSite=Lax`; serve over HTTPS and set `COOKIE_SECURE=true` to add the `Secure` flag
- Login credentials and the legacy API token are compared in constant time
- RBAC mode stores PBKDF2 password hashes and SHA-256 token hashes only; permissions are default-deny and enforced before files are opened, including symlink targets
- Remote agents accept only a bearer token, expose read-only endpoints, and support per-request `scope` prefixes so central RBAC restrictions hold inside each agent's log root
- API and MCP are strictly read-only
- `/mcp` does not restrict browser `Origin` headers; protect it with `API_TOKEN` / login auth and keep it behind your reverse proxy

---

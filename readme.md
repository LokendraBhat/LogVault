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

```bash
docker compose up -d
```

Open [http://localhost:8080](http://localhost:8080)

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
- Run agents only over a private network/VPN; for untrusted networks terminate TLS/mTLS in front of the agent. Do not send `AGENT_TOKEN` over plain HTTP across networks you don't trust.
- If an agent is offline or unreachable, that source returns an error (HTTP 502 in the central UI); it reconnects on the next request. No log data is stored centrally.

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
- Auto-reconnects and resumes from the exact byte offset, so no lines are lost during a disconnect
- New lines are batched into one event per poll, keeping high-volume logs cheap to stream
- Heartbeat every 15s keeps reverse proxies (nginx `proxy_read_timeout`) from dropping idle streams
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

Responses are capped (lines, matches, files scanned, line length) so a single call can't flood the AI's context.

### Time ranges

Ask for *"this morning's api log"* and the AI can call `read_log(path="api/app.log", from="06:00", to="12:00")`
instead of only seeing the latest lines.

- `from` (inclusive) / `to` (exclusive) accept `06:00` (today), `2026-12-10 06:00`, RFC 3339, `today`, `yesterday`, `-2h`, `30m ago`
- Timestamps are detected automatically: ISO 8601 / `2026-12-10 06:00:01` (Laravel, Python, Go, JSON logs),
  syslog `Dec 10 06:00:01`, and nginx/Apache `[10/Dec/2026:06:00:01 +0000]`
- Lines without a timestamp (stack traces) stay with the entry above them
- On plain files the start time is found by binary search, so a window deep inside a multi-GB file is instant
- Times without a zone use the container timezone — set `TZ` (e.g. `Asia/Kathmandu`) to match your logs

### Rotated & compressed logs

Gzipped files (`app.log.2.gz`) are decompressed transparently by all tools. If a window isn't in `app.log`,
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
TOKEN=...; HOST=http://localhost:8080
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/files?recursive=true"
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/read?path=api/app.log&tail=100"
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/search?q=timeout|refused&regex=true&context=2"
curl -H "Authorization: Bearer $TOKEN" "$HOST/api/read?path=api/app.log&from=06:00&to=12:00"
```

| Auth setup | API / MCP access |
| --- | --- |
| `API_TOKEN` set | Bearer token (or logged-in session) required |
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

---

## Authentication

Authentication is **disabled by default**. Set both env vars to enable the login page:

```yaml
environment:
  AUTH_USER: "admin"
  AUTH_PASSWORD: "your-secret-password"
```

| Behaviour | Detail |
| --- | --- |
| Auth disabled | All pages accessible without login |
| Auth enabled | Login page shown on first visit |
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
| `GET /tail-stream/<path>` | SSE stream (used by tail page). `?n=` backlog lines (default 200, max 2000); resumes via `Last-Event-ID` or `?since=<byte offset>` |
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
| `AUTH_USER` | _(unset)_ | Username for login. Auth disabled if blank. |
| `AUTH_PASSWORD` | _(unset)_ | Password for login. Auth disabled if blank. |
| `PORT` | `8080` | Port the server listens on. |
| `LOGO_URL` | _(unset)_ | Image URL or `data:` URI to use as the logo instead of the default icon. Shown on the login page, navbar, tail, and viewer pages. Ignored if `LOGO_PATH` is also set. |
| `LOGO_PATH` | _(unset)_ | Path to a logo file mounted into the container (e.g. `/app/logo.png`). Served publicly at `/logo`; takes priority over `LOGO_URL`. |
| `SESSION_TTL_HOURS` | `8` | Session lifetime in hours before requiring re-login. |
| `MAX_LOGIN_ATTEMPTS` | `5` | Failed login attempts (global, not per-IP/user) before login is blocked entirely. |
| `LOGIN_LOCKOUT_HOURS` | `24` | How long login stays blocked after hitting `MAX_LOGIN_ATTEMPTS`. Resets on restart. |
| `API_TOKEN` | _(unset)_ | Bearer token for `/api/*` and `/mcp`. See [AI Access](#ai-access-mcp-server). |
| `TZ` | `UTC` | Timezone for log timestamps without a zone and for `from`/`to` like `06:00`. Zone data is built in. |
| `LOGS_DIR` | `/app/logs` | Log root directory. Only needed when running the binary outside Docker. |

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
- Session cookie is `HttpOnly` and `SameSite=Lax`; serve over HTTPS and set the `Secure` flag at the reverse proxy
- Login credentials and the API token are compared in constant time
- API and MCP are strictly read-only
- `/mcp` does not restrict browser `Origin` headers; protect it with `API_TOKEN` / login auth and keep it behind your reverse proxy

---

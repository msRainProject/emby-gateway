# Relay — Emby Federation Gateway

**Relay** is a single-binary Go **Emby Federation Gateway** with an embedded SvelteKit (Svelte 5) Admin & Account Web UI and a pure-Go SQLite (WAL) database. It exposes a unified, Emby-protocol-compatible HTTPS endpoint to clients (such as Infuse, SenPlayer, VidHub, Fileball, and official Emby apps) while authenticating local users, enforcing per-user isolation and atomic concurrency quotas, and proxying media streams from authorized upstream Emby servers.

> **Scope & Honesty**: Relay is **not** a media server, **not** a video transcoder, and **not** a blind Nginx reverse proxy. It never bypasses upstream device authorization, IP policies, concurrency limits, or DRM, and unimplemented Emby endpoints return an honest `501 Not Implemented`.

---

## 1. Phase 1 Capabilities / 第一阶段核心能力

- **Single Binary, Zero External Runtime**: Compiles Go backend + embedded SvelteKit static UI into one `./relay` executable backed by pure-Go SQLite (`modernc.org/sqlite`, WAL mode). No Docker, Redis, FFmpeg, Elasticsearch, or Node.js runtime required in production.
- **Strict Auth & Per-User Isolation**: Argon2id password hashing, SHA-256 opaque access tokens, login rate limiting, CSRF protection, and strict separation of upstream tokens, device identities, and cached responses between local users.
- **Encrypted Upstream Credentials & SSRF Protection**: Upstream secrets are encrypted at rest with AES-256-GCM using an external master key stored outside SQLite. All outbound upstream requests (including redirects and HTTP/SOCKS5 proxies) are guarded by `SSRFGuard` with DNS-before-dial IP validation.
- **Emby API Compatibility Layer**: Supports both `/` and `/emby` prefixes, case-insensitive static path segments, standard Emby auth headers/query parameters (`X-Emby-Authorization`, `Authorization`, `X-Emby-Token`, `X-MediaBrowser-Token`, `api_key`), on-demand library browsing, item details, seasons/episodes, search hints, `PlaybackInfo`, playback progress reporting, favorites/played state, subtitles, and images with persistent virtual IDs.
- **Session-Bound Streaming Proxy Pass**: Bounded 64 KiB buffer streaming with `Range`, `206 Partial Content`, `416 Range Not Satisfiable`, `HEAD`, request context cancellation, and strict `PlaySessionId` affinity (no short global timeouts on video streams).
- **Device Mapping & Atomic Concurrency Quotas**: Stable per-`(user, device, upstream_account)` device identity mapping and atomic SQLite quota reservation distinguishing `local_tracked` sessions from upstream-reported state.
- **Honest Client IP Resolution & Forwarding**: Trusted-proxy CIDR validation, spoofed-header stripping, explicit `standard` vs `trusted_forward` policies, and unverified status honesty.
- **Embedded Admin & User Web UI**: First-run setup, login, overview, upstream diagnostics, user/device/session management, settings, and personal account portal.
- **OpenID Connect (OIDC / Identity) Single Sign-On**: Explicit 1:1 local-user binding with PKCE S256, RS256/ES256/EdDSA JWKS verification, AES-256-GCM encrypted `client_secret` storage, SSRF-guarded discovery/token requests, Back-Channel Logout (revoking only matching OIDC Web sessions without interrupting Emby players), and self-service Emby local password rotation in `/account`.

See [ARCHITECTURE.md](ARCHITECTURE.md) and [ROADMAP.md](ROADMAP.md) for architectural details and upcoming phases.

---

## 2. Quick Local Development / 本地开发与构建

### Prerequisites

- **Go 1.24+** (ensure `/usr/local/go/bin` is on `PATH`; `Makefile` automatically includes `/usr/local/go/bin`)
- **Node.js & npm** (only required when building the frontend bundle in `web/`)

### Common Make Targets

```bash
# Run in local development mode (builds web/ if web/build/index.html is missing)
make dev

# Build embedded frontend + single Go binary (./relay)
make build

# Run all Go unit and integration tests with race detector
make test

# Run unit tests or integration tests separately
make test-unit
make test-integration

# Run static analysis
make vet

# Remove compiled ./relay binary
make clean
```

`make dev` starts Relay with `configs/relay.example.yaml` (listening on `127.0.0.1:8096`, writing local SQLite data to `./data/relay.db` and master key to `./data/master.key`).

---

## 3. First-Run Admin Setup / 首次启动管理员初始化

**Relay has NO hardcoded default administrator password.** Before using the Admin UI, initialize the first administrator using either method:

### Option A: CLI Bootstrap (Recommended for Production)

For local development:
```bash
./relay setup-admin -config configs/relay.example.yaml
```

For Debian systemd production deployments (run as user `relay` so SQLite files keep `relay:relay` ownership):
```bash
sudo -u relay /opt/relay/relay setup-admin -config /etc/relay/relay.yaml
```

### Option B: Web UI One-Time Setup Token

1. Start Relay when no administrator account exists yet.
2. Relay generates a cryptographically random **one-time setup token** and prints it to stdout / `journalctl -u relay`.
3. Open `https://relay.example.com/admin/setup` (or `http://127.0.0.1:8096/admin/setup` locally), submit the one-time token, and create your administrator username and password.
4. Once an admin exists, `/admin/setup` is permanently disabled.

---

## 4. Connecting Emby Clients / 连接 Emby 客户端

After creating a local user account and configuring an authorized upstream Emby server in the Admin UI:

1. Open your Emby-compatible client (**Infuse**, **SenPlayer**, **VidHub**, **Fileball**, or the **official Emby app**).
2. Enter your Relay server address:
   - `https://relay.example.com`
   - or `https://relay.example.com/emby` (both root `/` and `/emby` are routed identically)
3. Sign in with your **local Relay username and password** (never hand out upstream credentials to end users).

---

## 5. Honest Real Client IP Forwarding / 真实客户端 IP 透传说明

Relay strictly separates **five distinct IP fields** in diagnostics, session views, and logs, and never conflates them:

| Field | 中文名称 | Meaning |
| --- | --- | --- |
| **Client Real Egress IP** | 客户端真实出口 IP | Resolved by walking `X-Forwarded-For` / `Forwarded` from the rightmost untrusted hop when the peer matches `security.trusted_proxies` (or taken directly from TCP `RemoteAddr` when exposed directly). Forwarded headers from untrusted peers are stripped. |
| **Relay Inbound IP** | Relay 入站对端 IP | Direct TCP peer address reaching Relay (e.g., `127.0.0.1` when behind local Caddy or Nginx). |
| **Relay Outbound IP** | Relay 出站 IP | Egress IP of the Relay host (or configured outbound HTTP/SOCKS5 proxy) that establishes TCP connections to the upstream Emby server. |
| **Forwarded Client IP** | 转发给上游的客户端 IP | Canonical IP written into `X-Real-IP` / `X-Forwarded-For` / `Forwarded` **only** when the upstream explicitly enables `client_ip.mode = trusted_forward` and `forward_real_ip = true`. Empty in `standard` mode. |
| **Upstream Observed IP** | 上游实际识别 IP | Client IP reported back by an authorized upstream verification mechanism. Always displays **`unverified`** whenever upstream confirmation is unavailable. |

### Important Network Reality

- **HTTP headers never alter TCP source IP**: Adding `X-Forwarded-For` or `X-Real-IP` does **not** change the Layer-3/4 TCP source IP observed by an upstream server (which remains the Relay Outbound IP).
- **Use `standard` mode by default**: Only enable `trusted_forward` for upstreams you control or that explicitly authorize and trust Relay's reverse-proxy headers.
- **No fabricated verification**: If an upstream does not confirm what IP it observed, Relay honestly reports `unverified` rather than claiming IP forwarding succeeded.
- **Configure `security.trusted_proxies` tightly**: Only list actual reverse-proxy IPs/CIDRs (default: `127.0.0.1/32`, `::1/128`). Never trust `0.0.0.0/0`.

---

## 6. Master Key & SQLite Backup / Recovery / 主密钥与数据库备份恢复

Relay stores the 32-byte AES-256-GCM master key **outside SQLite** at `/etc/relay/master.key` (mode `0600`, or via the `RELAY_MASTER_KEY` environment variable as 64 hex characters or 32-byte base64).

### Backup

1. **Back up `/etc/relay/master.key` separately** from the database (e.g., offline password vault or encrypted secrets manager). Never bundle the unencrypted master key into the same public backup bucket as `relay.db`.
2. **Back up `/var/lib/relay/relay.db` safely using SQLite's online backup API** (never use plain `cp` while Relay is actively writing in WAL mode):
   ```bash
   sudo sqlite3 /var/lib/relay/relay.db ".backup '/var/lib/relay/backups/relay-$(date -u +%Y%m%dT%H%M%SZ).db'"
   ```

### Recovery

```bash
# 1. Stop Relay
sudo systemctl stop relay

# 2. Restore the database (remove stale WAL/SHM files when restoring a single-file .backup)
sudo rm -f /var/lib/relay/relay.db-wal /var/lib/relay/relay.db-shm
sudo cp /path/to/backup/relay.db /var/lib/relay/relay.db
sudo chown relay:relay /var/lib/relay/relay.db
sudo chmod 0640 /var/lib/relay/relay.db

# 3. Restore the matching master key
sudo cp /path/to/vault/master.key /etc/relay/master.key
sudo chown relay:relay /etc/relay/master.key
sudo chmod 0600 /etc/relay/master.key

# 4. Restart Relay
sudo systemctl start relay
sudo systemctl status relay --no-pager
```

> **Warning**: If `/etc/relay/master.key` is lost or replaced with a different key, encrypted rows in `upstream_credentials` cannot be decrypted and must be re-entered in the Admin UI.

---

## 7. Debian 12/13 Production Deployment (systemd + Caddy / Nginx) / 生产部署指南

### 1. Build and Install

```bash
# Build the single binary with embedded Web UI
make build

# Install binary, relay system user, /etc/relay, /var/lib/relay, master.key, and systemd unit
sudo ./scripts/install.sh
```

### 2. Configure Relay & Initialize Admin

1. Edit `/etc/relay/relay.yaml`:
   - Set `server.public_url` to your HTTPS origin (e.g., `https://relay.example.com`).
   - Verify `security.trusted_proxies` matches your reverse proxy (`127.0.0.1/32`, `::1/128` for local Caddy/Nginx).
   - Keep `server.listen_addr: "127.0.0.1:8096"` so Relay is only reachable through your TLS reverse proxy.
2. Initialize the first admin account:
   ```bash
   sudo -u relay /opt/relay/relay setup-admin -config /etc/relay/relay.yaml
   ```
3. Enable and start the hardened systemd service (`deploy/relay.service`):
   ```bash
   sudo systemctl enable --now relay
   sudo systemctl status relay --no-pager
   ```

### 3. Configure HTTPS Reverse Proxy

Choose either **Caddy** (automatic TLS, simplest) or **Nginx**:

- **Caddy**: Adapt [deploy/Caddyfile](deploy/Caddyfile) into `/etc/caddy/Caddyfile` (`flush_interval -1` for zero-buffer streaming & SSE) and reload Caddy (`sudo systemctl reload caddy`).
- **Nginx**: Adapt [deploy/nginx.conf](deploy/nginx.conf) into `/etc/nginx/sites-available/relay.conf`, configure your TLS certificates, enable the site, run `sudo nginx -t`, and reload Nginx (`sudo systemctl reload nginx`).

### 4. Upgrading & Uninstalling

```bash
# Build a new binary and upgrade safely (stops service, backs up SQLite DB, atomically swaps binary, restarts)
make build
sudo ./scripts/update.sh

# Uninstall binary & systemd unit while preserving /etc/relay and /var/lib/relay
sudo ./scripts/uninstall.sh

# Complete removal including /etc/relay (master.key), /var/lib/relay (relay.db), and 'relay' user/group
sudo ./scripts/uninstall.sh --purge
```

---

## 8. Compatibility & Verification Honesty / 兼容性与测试诚实声明

Passing automated `httptest` mock upstream integration tests (`Verified (Mock)`) validates HTTP protocol compliance, authentication, quota atomicity, Range/206 handling, and error mapping, **but does NOT replace verification against real Emby client builds (`Verified (Real Client)`)**.

Before claiming compatibility with Infuse, SenPlayer, VidHub, Fileball, or official Emby apps, refer to [COMPATIBILITY.md](COMPATIBILITY.md) for the exact per-endpoint and per-client verification status.

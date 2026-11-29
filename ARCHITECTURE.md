# Relay — System Architecture

## 1. Overview

**Relay** is a modular-monolith Emby Federation Gateway written in Go with an embedded SvelteKit (Svelte 5) administration and user portal UI, backed by SQLite (WAL mode). It presents a unified, Emby-protocol-compatible HTTPS endpoint to clients (Infuse, SenPlayer, VidHub, Fileball, and official Emby apps) while federating, authenticating, scheduling, and streaming media from one or more authorized upstream Emby servers.

Relay is **not** a media server, **not** a video transcoder, and **not** a blind Nginx reverse proxy. It enforces strict local authentication, per-user authorization isolation, stable virtual media IDs, atomic concurrency quotas, honest client IP forwarding, and session-bound HTTP streaming proxy pass.

## 2. Deployment Topology

```text
Infuse / SenPlayer / VidHub / Fileball / Emby Client
                         │
                         ▼ (HTTPS)
             Caddy / Nginx (Trusted Reverse Proxy)
                         │
                         ▼ (HTTP on 127.0.0.1:8096)
                   Relay Gateway (Go single binary)
          ┌──────────────┴──────────────┐
          │                             │
    Control Layer                  Data Layer
    ├─ Auth & Setup Bootstrap      ├─ Streaming Proxy Pass (HTTP Range/206/416)
    ├─ Client IP Resolver          ├─ Subtitle & Image Proxy
    ├─ User & Account Manager      ├─ HLS Rewriter (Phase 2+)
    ├─ Device Auth Mapper          ├─ Session Affinity Enforcement
    ├─ Atomic Quota Manager        └─ In-Memory Traffic Aggregator
    ├─ Virtual ID & Metadata Store
    ├─ Federation & Scheduler
    ├─ Emby API Adapter (/ & /emby)
    └─ Admin/Account API + Embedded SvelteKit UI
                         │
                         ▼ (SSRF-guarded HTTP/SOCKS5)
              Authorized Upstream Emby Servers
```

## 3. Core Architectural Principles

1. **On-Demand Federation**: Relay does not perform full library crawls by default. Library browsing, search, and item resolution query authorized upstreams on demand with user-scoped short-lived TTL caching and singleflight deduplication.
2. **Modular Monolith**: Control plane and streaming data plane are strictly separated in Go package boundaries (`internal/emby`, `internal/api`, `internal/scheduler`, `internal/quota` vs. `internal/proxy`, `internal/metrics`) while running inside a single Go process with zero external infrastructure (no Docker, Redis, Elasticsearch, FFmpeg, or Node.js runtime).
3. **Strict User & Credential Isolation**:
   - Local users authenticate to Relay and receive Relay-issued tokens (stored as SHA-256 hashes).
   - Upstream passwords and access tokens are encrypted at rest with AES-256-GCM using a master key stored **outside** SQLite (`/etc/relay/master.key` or `RELAY_MASTER_KEY`).
   - Different users never share upstream tokens, upstream device identities, or cached private responses.
4. **Honest Client IP Forwarding**:
   - `internal/clientip` strictly distinguishes five IP concepts:
     1. **Client Real Egress IP**: Determined from the rightmost untrusted hop in validated proxy chains (or directly from TCP `RemoteAddr` if no trusted proxy is matched).
     2. **Relay Inbound IP**: Direct TCP peer address reaching Relay.
     3. **Relay Outbound IP**: Relay server's egress interface / configured outbound proxy address (HTTP headers never alter TCP source IP).
     4. **Forwarded Client IP**: The canonical IP Relay places in `X-Real-IP` / `X-Forwarded-For` / `Forwarded` ONLY when the upstream explicitly uses `client_ip.mode = trusted_forward` and `forward_real_ip = true`.
     5. **Upstream Observed IP**: The IP reported back by an authorized upstream verification mechanism; defaults to `unverified` whenever unconfirmed.
5. **Session-Bound Streaming**:
   - Every playback starts through `PlaybackInfo`, which resolves a `VirtualItemID`, verifies user authorization, device authorization, and atomic quota reservation, then creates a bound `playback_session`.
   - Video stream requests (`/Videos/{Id}/stream*`) validate the bound `PlaySessionId` and `MediaSourceId`, ensuring all HTTP `Range` / seek requests within a session hit the exact same upstream media file and never splice mismatched encodes.
   - Multiple HTTP `Range` requests under the same `PlaySessionId` increment/decrement HTTP connection telemetry without double-counting active playback sessions.
6. **SSRF & Open Proxy Defense**:
   - Clients can never specify arbitrary proxy target URLs.
   - All upstream dials pass through `internal/upstream.SSRFGuard`, which resolves DNS before dialing, checks every resolved IP against private/loopback/link-local/metadata/CGNAT ranges, and connects to the validated IP directly to prevent DNS rebinding.
   - Private/LAN upstream servers require explicit per-upstream CIDR allowlisting (`allow_private_cidrs`) rather than disabling SSRF protection globally.
   - Redirect targets are re-validated through the same guard and cross-origin redirects strip upstream auth headers.

## 4. Package Structure

| Package | Responsibility |
| --- | --- |
| `cmd/relay` | Entrypoint, CLI subcommands (`serve`, `setup-admin`, `version`), graceful shutdown, background workers |
| `internal/config` | YAML + environment config loading, defaults, validation, external master key management |
| `internal/storage` | Pure-Go SQLite (`modernc.org/sqlite`) dual-pool WAL setup, embedded versioned migrations, repositories |
| `internal/auth` | Argon2id password hashing, SHA-256 opaque tokens, first-run bootstrap token, login rate limiter, CSRF |
| `internal/clientip` | Trusted proxy CIDR matching, header sanitization, canonical IPv4/IPv6 resolution, upstream header builder, log masking |
| `internal/account` | AES-256-GCM credential encryption, upstream account lifecycle & user bindings |
| `internal/device` | Local device registry and deterministic per-(user, device, upstream_account) upstream device identity & auth state |
| `internal/quota` | Atomic SQLite transaction quota reservation/release, connection vs. session tracking, TTL expiry & boot recovery |
| `internal/session` | Playback session binding, heartbeat renewal, progress tracking, explicit termination |
| `internal/upstream` | Emby upstream HTTP client, SSRF-guarded dialer, HTTP/SOCKS5 outbound proxy, 9-class error taxonomy, diagnostics |
| `internal/metadata` | Persistent `VirtualItemID` / `MediaSourceID` mapping and Emby DTO identifier rewriting |
| `internal/federation` | On-demand upstream query orchestration (Phase 1 single-source; Phase 2 concurrent/fallback/hybrid) |
| `internal/matcher` | Cross-upstream media matching types & rules (foundation for Phase 2) |
| `internal/scheduler` | Explainable source selection enforcing hard authorization/device/quota/health constraints |
| `internal/proxy` | Bounded-buffer streaming HTTP proxy (Range, 206/416, GET/HEAD, context cancellation, subtitles, images, HLS hook) |
| `internal/cache` | User-scoped TTL cache and singleflight helper |
| `internal/metrics` | Lock-free/sharded in-memory traffic counters with periodic batched flush to `traffic_records` + SSE hub |
| `internal/emby` | Emby REST API compatibility adapter (`/` and `/emby`, case-insensitive static route normalization, auth parser) |
| `internal/api` | Admin API (`/api/v1/*`), Account API (`/api/v1/account/*`), SSE stream, SPA static handler |
| `web` | SvelteKit + Svelte 5 + TypeScript + Tailwind CSS static build embedded via `go:embed` |

## 5. Master Key Backup & Recovery

Relay stores the 32-byte AES-256-GCM master key outside SQLite (default: `/etc/relay/master.key`, mode `0600`, or via `RELAY_MASTER_KEY` hex/base64 environment variable).

- **Backup**: Back up `/etc/relay/master.key` separately from `/var/lib/relay/relay.db` (e.g., encrypted secrets manager or offline vault).
- **Recovery**: Restore both `relay.db` and `master.key` (with `0600` ownership by `relay:relay`). Without the original master key, rows in `upstream_credentials` cannot be decrypted and must be re-entered in the Admin UI.
- **Rotation (planned)**: Future key-version column (`key_version` already present in `upstream_credentials`) supports zero-downtime key rotation.

## 6. Storage & Concurrency Strategy

- SQLite runs in **WAL mode** with `foreign_keys = ON`, `busy_timeout = 10000`, `synchronous = NORMAL`.
- `internal/storage` maintains a serialized writer pool (`MaxOpenConns(1)`) and a concurrent reader pool (`MaxOpenConns(8)`) pointing to the same WAL database, preventing `SQLITE_BUSY` errors while keeping read latency low.
- High-frequency streaming byte counts are accumulated in memory (`internal/metrics`) and flushed to `traffic_records` in batches every 15 seconds (and on graceful shutdown), never per video chunk.

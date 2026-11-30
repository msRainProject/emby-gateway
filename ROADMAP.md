# Relay — Development Roadmap

## Phase 1: Real Single-Source Pass-Through MVP (Completed — Verified via Mock Upstream)

**Objective**: Deliver a compileable, deployable, end-to-end verified Go + embedded SvelteKit gateway capable of authenticating local users, connecting to an authorized upstream Emby server, browsing libraries with stable virtual IDs, resolving `PlaybackInfo`, streaming video with HTTP Range/Seek, enforcing device mapping and basic quotas, resolving/forwarding client IPs safely, and operating through a clean Admin & Account UI.

### Phase 1 Deliverables & Acceptance Criteria
- [x] Project scaffolding, architecture docs, roadmap, compatibility matrix, and agent guidelines
- [x] Pure-Go SQLite (WAL) storage layer with versioned migration covering all 23 core schema tables
- [x] External master key management (`0600`, permission-checked) & AES-256-GCM encryption for upstream credentials
- [x] Safe first-run admin bootstrap (one-time setup token + CLI `setup-admin`; zero hardcoded passwords)
- [x] Local authentication (Argon2id passwords, SHA-256 opaque tokens, non-resetting IP + per-(IP, user) login rate limiting, token revocation on password change, single-use SSE ticket)
- [x] Client IP Resolver with Trusted Proxies CIDR validation, `X-Forwarded-For` precedence & forged-header stripping, IPv4/IPv6 canonicalization, `standard` vs `trusted_forward` policies, and honest verification status
- [x] SSRF-guarded Upstream Emby client with validated-IP `socks5://` and HTTP `CONNECT` proxy support (`socks5h://` rejected), HTTPS downgrade & cross-origin POST redirect blocking, 9-category error taxonomy, and connection/auth/API/Range/IP diagnostic tests
- [x] Device Manager with stable per-(user, device, upstream_account) identity mapping, strict token-device pinning, and authorization status tracking
- [x] Atomic Quota Manager distinguishing registered devices, online devices, active playback sessions, and HTTP connections, plus active stream cancellation leases on Stop/Terminate, coordinated idle reaping, and boot recovery
- [x] Persistent Virtual ID mapping (`VirtualItemID`, `SeriesId`, `SeasonId`, `ParentId`, `MediaSourceID`) with unified MediaSource secret stripping and zero plaintext upstream tokens in SQLite
- [x] Emby API compatibility layer supporting both root (`/`) and `/emby` prefixes, case-insensitive static path segments, `X-Emby-Authorization` / `Authorization` / `X-Emby-Token` / query auth, library browsing, item detail, seasons/episodes, search hints, `PlaybackInfo`, `/Videos/{Id}/stream*`, subtitles, images, playback reporting, favorites/played state, and honest `501 Not Implemented` fallback
- [x] Streaming Proxy Pass with bounded 64 KiB pooled buffer copy, HTTP `Range` / `206` / `416` / `HEAD`, context cancellation, session affinity, private `Cache-Control`, and batched inbound+outbound traffic accounting
- [x] Embedded SvelteKit (Svelte 5 + Tailwind CSS + Lucide) Admin & Account Web UI with real backend data (Setup, Login, Overview with ticket-authenticated SSE, Upstreams, Users, Devices/Sessions, Logs, Settings, Account Portal)
- [x] Comprehensive `httptest` Mock Emby Upstream suite covering all 14 required scenarios (login, query, PlaybackInfo, Range, 206, device unauthorized, quota full, 401, 403, 429, 502, timeout, disconnect, IP forwarding headers)
- [x] Deployment assets (`systemd` unit, Caddyfile, nginx.conf, install/update/uninstall scripts, `Makefile`, `configs/relay.example.yaml`)
- [x] Independent multi-agent code review (GPT-6.1 Sol + Grok 4.7), confirmed issue remediation, full local `-race` test & `make build` verification

## Phase 2: Multi-Source Federation, Virtual Libraries & Intelligent Scheduling (In Progress)

- [x] **Virtual Library Federation Architecture** (`migrations/0003_virtual_libraries.sql`, `internal/library`, `internal/matcher`, `internal/federation`, `web/src/routes/admin/libraries`)
  - [x] Persistent independent Virtual Libraries (`Movies`, `TV Shows`, `Anime`, `Documentary`, `Variety` + custom CRUD, drag-and-drop reorder, enable/hide, per-user allowlists)
  - [x] Upstream Library Discovery & Conservative Mapping Engine (auto-suggest/auto-map without forcing ambiguous/adult/special libraries, N:1 mapping, batch remap/ignore/unmap, per-upstream drawer tab)
  - [x] Cross-upstream Media Deduplication (`TMDB > IMDb > TVDB > Series/Season/Episode hierarchy > Title+Year+Runtime`, provider-ID conflict guard, `EditionTag` preservation, persistent `VirtualItemID`)
  - [x] Lightweight SQLite Metadata Index (`virtual_items`, `item_mappings`, `library_sync_state`) with batched rate-limited sync, incremental sync, periodic sync, stale-item pruning on full scan, crash-recovery, and seamless live fan-out fallback
  - [x] Multi-upstream `MediaSources` aggregation under stable `VirtualItemID`, playback failover, unused-reservation alternate source swap, and multi-upstream poster/image failover
  - [x] Independent multi-agent code review (GPT-6.1 Sol + Grok 4.7), confirmed security/correctness fixes, full `-race` test suite, and live 7-upstream verification
- [x] **Video Transport Optimization (`Smart Auto` / `Direct Redirect` / `Proxy Pass`)** (`migrations/0004_transport_manager.sql`, `internal/transport`, `internal/proxy`, `internal/upstream`, `internal/api`, `web/src/lib/components/UpstreamDrawer.svelte`, `TRANSPORT_COMPATIBILITY.md`)
  - [x] Dedicated non-following video redirect client (`http.ErrUseLastResponse`) handling 301/302/303/307/308, relative/absolute `Location`, multi-hop internal-to-CDN resolution, loop/hop guards, and public-only SSRF validation
  - [x] Strict credential-leak & cross-origin isolation (blocks `AccessToken`/`Password`/`api_key`/percent-encoded path leaks, allowlists cross-origin streaming headers, pins origin cookies to exact host, redacts diagnostic paths and logs)
  - [x] Per-media-source `Smart Auto` decision with zero-double-fetch Proxy Pass fallback (`OpenResponse` handoff), expiry-bounded short-lived redirect binding, ephemeral/download forced Proxy Pass for quota integrity, scheduler preference for verified direct-redirect sources, and PlaybackInfo advertisement of query-auth-safe absolute origin/CDN `DirectStreamUrl` so header-auth players do not forward Relay `X-Emby-Token` across HTTP 302
  - [x] Admin REST API (`/api/v1/upstreams/{id}/transport/test`, `/checks`, global `transport_default_mode` & `transport_disabled_clients`) and Liquid Glass Web UI controls (Upstream `Transport` tab, Session transport badges, Settings policy controls)
  - [x] Independent multi-agent review (GPT-6.1 Sol + Grok 4.7), confirmed issue fixes, `-race` tests, and isolated 7-upstream real-account compatibility & network-path verification (`TRANSPORT_COMPATIBILITY.md`)
- [x] **Realtime Multi-Source Federated Search Architecture** (`SEARCH_RESEARCH.md`, `SEARCH_BENCHMARK.md`, `internal/search`, `internal/matcher`, `internal/federation/search.go`, `internal/library/service.go`, `internal/api`, `web/src/routes/admin/settings`)
  - [x] Disabled automatic/forced background full library scanning by default (`search.full_library_scan: false`) and prevented `partial`/`failed` sync rows from silently downgrading into full scans
  - [x] Bounded concurrent realtime federated search coordinator (`internal/search`) collapsing safe global searches to 1 request per upstream (88 → 7 requests, -92%), with per-upstream concurrency cap, reactive failure cooldown, and preserved HTTP `429 Retry-After` backoff
  - [x] Non-empty-triggered Grace Period (`grace_period_ms`) + bounded background completion (`bgSem`, typeahead per-user supersede, graceful `Coordinator.Close()` barrier) that persists stable `VirtualItemID` mappings and atomically upgrades user-scoped cache snapshots
  - [x] Unicode NFKC + Simplified/Traditional Chinese folding, release-tag stripping with edition/special/multi-episode (`IndexNumberEnd`) protection, arrival-order-independent canonical dedup, zero-redundant-fsync fast path for mapped items, pure-local relevance ranking, and honest `TotalRecordCount`
  - [x] Admin Settings UI for runtime Search Policy controls + Live Search Diagnostics (`POST /api/v1/search/diagnose`) showing per-upstream latency/status and per-item match provenance
  - [x] Independent multi-agent review (GPT-6.1 Sol + Grok 4.7), confirmed fixes, full `-race` test suite, and isolated 7-upstream Before/After live benchmark & Emby API verification (`SEARCH_BENCHMARK.md`)
- [x] **Single Catalog · Multi-Source Playback Architecture** (`migrations/0005_single_catalog_roles.sql`, `internal/federation/{catalog.go, source_resolver.go, federation.go, search.go}`, `internal/scheduler`, `internal/metadata`, `internal/emby`, `internal/api`, `web/src/routes/admin/{upstreams, settings}`)
  - [x] Per-upstream roles (`primary_catalog` with DB partial unique index enforcing a single global primary catalog, `search_enabled`, `playback_enabled`) and 1-click Primary Catalog switch API (`PUT /api/v1/upstreams/{id}/roles`) with cache invalidation and zero loss of `VirtualItemID`, favorites, or playback history
  - [x] Eliminated virtual library browsing and background periodic library scanning (`StartPeriodicSync` removed from `StartBackground`); normal browsing (`Views`, `Items`, `Latest`, `Resume`, `NextUp`, `Genres`, `Persons`) proxies exclusively to the Primary Catalog with Gateway ID translation and explicit `503 primary_catalog_unavailable` when primary is offline while federated search remains operational
  - [x] Bounded on-demand cross-upstream source resolver (`ResolveCrossUpstreamSources`: global semaphore of 4, Singleflight + 10m TTL, prefetch-safe Detail gating, Movie & TV Episode resolution) plus full non-primary exclusive search-hit lifecycle (Detail, Poster, Seasons, Episodes, Playback)
  - [x] Automatic stream quality extraction (`8K`/`4K`/`1080P`/`720P`, `AV1`/`HEVC`/`H264`, `Dolby Vision`/`HDR10+`/`HDR10`/`HLG`/`SDR`, bitrate, `audio_tracks`, `subtitle_count`, `supports_direct_play`) and honest split telemetry (`api_latency_ms` vs Proxy Pass `media_ttfb_ms`, never fabricating Direct Redirect client latency)
  - [x] Equal-competition Smart Auto scheduler (`balanced` default with zero primary bias, `quality_first`, `speed_first`, `primary_first`) configurable from Admin Settings UI, plus simplified Liquid Glass Admin UI (removed `/admin/libraries` navigation and virtual-library tabs)
  - [x] Full `-race` test suite (`18/18` packages) and isolated 16-item live HTTP verification against 7 real upstreams (manual on-device Infuse/SenPlayer re-test pending)
- [x] **Local User State · Cross-Source Playback Architecture** (`migrations/0007_local_user_state.sql`, `internal/userstate`, `internal/session`, `internal/federation`, `internal/emby`, `internal/api`, `web/src/routes/admin/users`)
  - [x] Non-destructive SQLite migration (`0007_local_user_state.sql`) adding cross-source resume & multi-device conflict tracking columns (`runtime_ticks`, `last_upstream_id`, `last_media_source_id`, `last_session_id`, `last_device_id`, `last_edition_tag`, `last_event_at`, `play_counted_session_id`), backfilling existing `playback_history.runtime_ticks` without losing historical records, and adding composite per-user indexes
  - [x] Unified authoritative `internal/userstate` service (`types.go`, `repository.go`, `service.go`, `overlay.go`, `history.go`, `resume.go`, `nextup.go`, `favorites.go`, `played.go`, `filters.go`) decoupling media catalog display, multi-source playback, and per-user personal state across all auth modes (`authorized_shared`, `user_binding`, `personal`)
  - [x] Zero-fallback batched `UserData` overlay (strips upstream `UserData` before caching, zero N+1 queries, Series/Season local `UnplayedItemCount`, cross-source version/runtime compatibility guard)
  - [x] Local playback event engine (`Playing`/`Progress`/`Stopped`, `min_resume_seconds=30`, `played_threshold_percent=90`, backward-seek preservation, single-session `play_count` dedup, multi-device out-of-order rejection, `upstream_state_sync=false` default with protocol-only `/Stopped` session slot release)
  - [x] Local `GET /Items/Resume`, `GET /Shows/NextUp` (unfinished Resume dedup, season rollover, sparse numbering, Season 0 Specials, skipped episodes, multi-version dedup, bounded per-series on-demand fetch + offline fallback), local `FavoriteItems`/`PlayedItems`, and local personal-state `Items` filters (`IsFavorite`, `IsResumable`, `IsPlayed`, bounded hybrid `IsUnplayed`)
  - [x] On-demand minimal display snapshots in `virtual_items.metadata_json` (no full library scan, no virtual libraries) enabling non-primary exclusive items & offline resilience in Resume/Favorites/NextUp/Detail
  - [x] Lightweight per-user local state summary (`state_summary`) in Admin `/api/v1/users` & Users table, full `-race` test suite (`19/19` packages), and isolated live 7-upstream 2-user staging verification + `stormhost` deployment (manual on-device Emby/Infuse/SenPlayer verification pending)
- [ ] Federation query engine: `Concurrent`, `Fallback`, and `Hybrid` modes with bounded concurrency, singleflight, user-scoped TTL cache, circuit breaker, rate limiter, and exponential backoff
- [ ] Full Clash-inspired Routing & Source Scheduler (`Auto`, `Select`, `Fallback`, `Quality`, `Latency`, `Bandwidth`) with configurable weights and explainability traces
- [ ] HLS Master/Media Playlist parsing & session-bound URL rewriting

## Phase 3: Full Account Binding, Device Authorization & Quota Enforcement

- Complete Personal, User Binding, and Authorized Shared authorization modes (including per-`(user, device, upstream_account)` isolated upstream token storage for `authorized_shared`)
- Full per-user, per-upstream, per-account, per-device bandwidth throttling (`bandwidth_limit_bps`) and daily/monthly traffic cap enforcement (`traffic_limit_bytes`, `max_online_devices`)
- Automated token refresh and explicit admin/user upstream device re-authorization workflows
- Optional per-upstream full metadata sync job (opt-in only)

## Phase 4: Full Liquid Glass Control Center UI

- Complete 10-page Web UI (Overview, Sources, Discovery with simulation, Routing groups, Sessions, Users, Devices, Traffic charts with ECharts/lightweight SVG, Categorized Logs with redaction, Settings & DB backup)
- Refined Apple Liquid Glass surfaces on floating nav, toolbars, modals, drawers, segmented controls, and mobile bottom navigation
- Live SSE dashboards, responsive desktop + mobile experience, light/dark/system themes

## Phase 5: Hardening, Compatibility Verification & Release

- Real client verification against Infuse, SenPlayer, VidHub, Fileball, and official Emby clients
- Large-file streaming soak tests, Range stress tests, concurrent quota race tests (`-race`)
- Memory & goroutine leak profiling (`pprof`), security audit, and Debian 12/13 `systemd` deployment verification

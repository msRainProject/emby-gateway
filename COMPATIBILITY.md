# Relay — Emby API & Client Compatibility Matrix

> **Honesty Policy**: Passing mock `httptest` upstream tests does **not** prove real-world client compatibility. Endpoints are marked `Verified (Mock)` after automated integration tests pass, and are only promoted to `Verified (Real Client)` after testing against an actual Emby client build.

## Status Legend

- `Planned` — Not yet implemented (returns honest `501 Not Implemented` if invoked).
- `Implemented (Unverified)` — Code written, pending automated tests.
- `Verified (Mock)` — Verified against Relay's `httptest` Emby upstream simulator and HTTP protocol tests.
- `Verified (Real Client)` — Verified against real Infuse / SenPlayer / VidHub / Fileball / Emby client traffic.

## 1. Protocol & Transport Capabilities

| Capability | Phase | Status | Notes |
| --- | --- | --- | --- |
| Root path (`/`) and `/emby` prefix | Phase 1 | Verified (Mock) | Both prefixes routed identically |
| Case-insensitive static Emby path segments | Phase 1 | Verified (Mock) | Preserves case of IDs and query values |
| `X-Emby-Authorization` & `Authorization` (`MediaBrowser` / `Emby`) | Phase 1 | Verified (Mock) | Parses Client, Device, DeviceId, Version, Token |
| `X-Emby-Token`, `X-MediaBrowser-Token`, `?api_key=`, `?X-Emby-Token=` | Phase 1 | Verified (Mock) | Accepted across API and stream endpoints |
| HTTP `Range`, `206 Partial Content`, `416 Range Not Satisfiable`, `HEAD` | Phase 1 | Verified (Mock) | Bounded 64 KiB streaming copy, session-bound |
| Video Transport Optimization (`Smart Auto` / `Direct Redirect` / `Proxy Pass`) | Phase 2 | Verified (Mock + Server-Side Live Probe) | Dedicated non-following redirect client (`http.ErrUseLastResponse`), multi-hop credential/SSRF/downgrade guards, short-lived in-memory redirect binding, Proxy Pass fallback (`OpenResponse` reuse), ephemeral/download forced proxy. CDN hops keep Relay-relative `DirectStreamUrl` and 302 at `/Videos/stream` (so a client-side CDN 403 still falls back to Proxy Pass). Origin-direct (`allow_token_redirect`) may advertise a tokenized origin URL in PlaybackInfo. Repeat PlaybackInfo for the same user/device/item reuses the live session (stable PlaySessionId, no Smart Auto flip). Live Range/302 verified on all 7 configured upstreams (2026-12-01); on-device SenPlayer re-test pending. |
| Realtime Federated Search (`Grace Period` + Bounded Background Completion) | Phase 2 | Verified (Mock + Server-Side Live HTTP) | Bounded concurrent per-upstream search across `search_enabled` upstreams (1 request/upstream, zero virtual-library scans), non-empty-triggered Grace Period, bounded background completion with typeahead supersede, NFKC + Simplified/Traditional folding, conservative canonical dedup + relevance ranking, user-scoped LRU+TTL cache with generation guards, reactive cooldown + `429 Retry-After` isolation, real per-upstream `api_latency_ms` recording. |
| Single Catalog · Multi-Source Playback (`Primary Catalog` + On-Demand Source Resolver + Smart Auto Scheduler) | Phase 2 | Verified (Mock + Server-Side Live HTTP) | Normal browsing (`Views`, `Items`, `Latest`, `Genres`, `Persons`) proxies exclusively to the single global `Primary Catalog` upstream (no virtual libraries, no periodic/full library sync, explicit `503 primary_catalog_unavailable` if primary is offline while federated search remains active); full Detail / `PlaybackInfo` resolves multi-upstream sources on demand with bounded Singleflight + 10m TTL and Smart Auto (`balanced` / `quality_first` / `speed_first` / `primary_first`) equal-competition scoring. |
| Local User State · Cross-Source Playback (`internal/userstate`, `migrations/0007_local_user_state.sql`) | Phase 2 | Verified (Mock + Server-Side Live HTTP) | Relay SQLite is the single authoritative store for per-user `UserData`, watch progress, `Resume`, `NextUp`, `Favorites`, `Played`, and personal-state filters (`IsFavorite`, `IsResumable`, `IsPlayed`, `IsUnplayed`, `IsFavoriteOrLikes`) across all auth modes (`authorized_shared`, `user_binding`, `personal`). Upstream `UserData` is stripped before caching and replaced by batched local SQLite overlay (zero N+1, zero cross-user cache bleed). Cross-upstream resume shares unified Gateway Media IDs with edition/runtime compatibility guards (`>10%` AND `>5m` or differing `EditionTag`). Personal state write-back to upstreams is disabled by default (`user_state.upstream_state_sync: false`), retaining only minimal protocol-level `/Sessions/Playing/Stopped` (`PositionTicks: 0`) session release when an upstream `PlaySessionId` was issued. Note: Relay cannot prevent an upstream Emby server from logging internal server-side views when media streams are fetched. |
| HLS Master/Media Playlist rewriting | Phase 2 | Planned | Phase 1 returns honest `501 Not Implemented` |
| WebSocket (`/embywebsocket`, `/socket`) | Phase 2/5 | Planned | Returns honest `501 Not Implemented` in Phase 1 |

## 2. REST API Endpoints

| Method & Path | Phase | Status | Notes |
| --- | --- | --- | --- |
| `GET /System/Info/Public` | Phase 1 | Verified (Mock) | Returns Relay server identity only |
| `GET /System/Info` | Phase 1 | Verified (Mock) | Authenticated Relay server metadata |
| `GET/POST /System/Ping` | Phase 1 | Verified (Mock) | Health ping used by Emby/Infuse clients |
| `GET /Users/Public` | Phase 1 | Verified (Mock) | Returns `[]` (no user enumeration) |
| `POST /Users/AuthenticateByName` | Phase 1 | Verified (Mock) | Local user auth, device registration, Relay token |
| `POST /Sessions/Logout` | Phase 1 | Verified (Mock) | Revokes current Relay access token |
| `POST /Sessions/Capabilities/Full` | Phase 1 | Verified (Mock) | Records client device capabilities, returns `204` |
| `GET /Users/Me` | Phase 1 | Verified (Mock) | Current authenticated local user DTO |
| `GET /Users/{UserId}` | Phase 1 | Verified (Mock) | Strict user isolation (`UserId == caller` or admin) |
| `GET /Users/{UserId}/Views` & `/UserViews` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Single Catalog proxy to the designated `Primary Catalog` upstream's real libraries (zero virtual libraries, zero secondary-upstream hits); explicit `503 primary_catalog_unavailable` when primary is offline or unauthorized |
| `GET /Users/{UserId}/Items` & `GET /Items` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Single Catalog browsing against `Primary Catalog` with authoritative local `UserData` overlay; intercepts personal-state filters (`IsFavorite`, `IsResumable`, `IsPlayed`, `IsUnplayed`, `IsFavoriteOrLikes`) locally (bounded hybrid catalog + local exclusion for `IsUnplayed`, never delegating personal filters to upstream and never running full library scans); routes to realtime Federated Search across all `search_enabled` upstreams when `SearchTerm` is present |
| `GET /Users/{UserId}/Items/{ItemId}` & `GET /Items/{ItemId}` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Resolves item details from Primary Catalog or owning non-primary upstream (for exclusive search hits) with authoritative local `UserData` overlay and offline local snapshot fallback for watched/favorited items; lightweight `Fields` prefetch (`Overview,ImageTags`) never hits secondary upstreams; full Detail / `MediaSources` triggers bounded on-demand cross-upstream source resolution & Smart Auto ranking |
| `GET /Users/{UserId}/Items/Latest` & `GET /Items/Latest` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Single Catalog proxy returning JSON array `[]BaseItemDto` from Primary Catalog with batched authoritative local `UserData` overlay |
| `GET /Users/{UserId}/Items/Resume` & `GET /Items/Resume` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Computed strictly from Relay local SQLite `playback_history` (`position_ticks >= min_resume_seconds` and `played = 0`) + on-demand `virtual_items` snapshots; supports non-primary exclusive items and offline upstreams; never inherits upstream Resume |
| `GET /Genres`, `GET /Genres/{Name}`, `GET /Users/{UserId}/Genres` | Phase 2 | Verified (Mock + Server-Side Live HTTP) | Single Catalog proxy to Primary Catalog with Gateway ID rewriting |
| `GET /Persons`, `GET /Persons/{Name}`, `GET /Users/{UserId}/Persons` | Phase 2 | Verified (Mock + Server-Side Live HTTP) | Single Catalog proxy to Primary Catalog with Gateway ID rewriting |
| `GET /Shows/{ItemId}/Seasons` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Primary Catalog or owning non-primary upstream Series/Season hierarchy under persistent `VirtualItemID` with local `UnplayedItemCount` & `UserData` overlay |
| `GET /Shows/{ItemId}/Episodes` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Primary Catalog or owning non-primary upstream Episodes with `SeasonId`/`SeriesId` mapping and authoritative local `UserData` overlay |
| `GET /Shows/NextUp` & `GET /Users/{UserId}/Shows/NextUp` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Computed strictly from Relay local per-user watch history + per-series on-demand episode order (60s stripped structural cache + offline local fallback); handles unfinished Resume dedup (`EnableResumable`), next episode, next season E01, sparse numbering, Season 0 Specials, skipped episodes, multi-version dedup, and unreleased filtering |
| `GET /Search/Hints` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Realtime federated search hints across all `search_enabled` upstreams via `internal/search.Coordinator` with `ProviderIds`/`OriginalTitle` dedup, relevance ranking, authoritative local `UserData` overlay, and stable `ItemId` matching `/Items` |
| `GET/POST /Items/{ItemId}/PlaybackInfo` & `/Users/{UserId}/Items/{ItemId}/PlaybackInfo` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Auth + device + quota + `playback_enabled` enforcement + on-demand cross-upstream source resolution (Movies & Episodes) + Smart Auto (`balanced`/`quality_first`/`speed_first`/`primary_first`) equal-competition scheduling + failover + bound session. Repeat PlaybackInfo for the same item reuses the live session. CDN `DirectStreamUrl` stays Relay-relative; tokenized origin-direct URLs may be advertised when `allow_token_redirect` is on. |
| `GET/HEAD /Videos/{ItemId}/stream[.Container]` & `/original[.Container]` & `/universal` | Phase 1 | Verified (Mock) | Session-bound streaming proxy pass (incl. `/{MediaSourceId}/...`, unused reservation swap on alternate source selection, & repeated `/emby` prefix) |
| `GET/HEAD /Items/{ItemId}/Download` & `/Items/{ItemId}/File` | Phase 1 | Verified (Mock) | Session-bound direct download/stream proxy pass |
| `GET/HEAD /Videos/{ItemId}/{MediaSourceId}/Subtitles/{Index}[/{StartPositionTicks}]/Stream.{Format}` | Phase 1 | Verified (Mock) | Subtitle proxy pass bound to authorized source |
| `GET /Items/{ItemId}/Images/{ImageType}` & `/{ImageIndex}` | Phase 1 / Phase 2 | Verified (Mock) | Multi-upstream poster/image failover proxy pass with private `Cache-Control` |
| `POST /Sessions/Playing` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Updates local session & local SQLite watch state; does not sync personal watch state to upstream by default (`upstream_state_sync: false`) |
| `POST /Sessions/Playing/Progress` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Heartbeat renewal, atomic local SQLite progress save (backward-seek safe, multi-device out-of-order protected, sessionless `ItemId` fallback); does not sync personal progress to upstream by default |
| `POST /Sessions/Playing/Stopped` | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Cancels streams, atomically updates local history (single-session `play_count` dedup, completion threshold `90%`), releases local quota, and sends only minimal protocol-level `/Stopped` (`PositionTicks: 0`) when an upstream `PlaySessionId` was opened |
| `POST/DELETE /Users/{UserId}/FavoriteItems/{ItemId}` (+ `/Delete`) | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Strictly local SQLite favorite state per user (supports non-primary exclusive items & offline un-favoriting; zero upstream write-back when `upstream_state_sync: false`) |
| `POST/DELETE /Users/{UserId}/PlayedItems/{ItemId}` (+ `/Delete`) | Phase 1 / Phase 2 | Verified (Mock + Server-Side Live HTTP) | Strictly local SQLite played state per user (clears resume position on played, resets state on unplayed; zero upstream write-back when `upstream_state_sync: false`) |

## 3. Client Verification Matrix

| Client | Login | Library Browse | Search | Playback & Seek | Subtitles | Progress Sync | Status |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Infuse | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |
| SenPlayer | Verified (Real Client: 6.2.3 iOS — pre-refactor) | Pending on-device re-test (Single Catalog live HTTP verified) | Pending on-device re-test (live HTTP verified) | Verified (CLI + HTTP 302/206 Range; pending device re-test) | Untested | Partial (Progress 204 observed) | Post-refactor Single Catalog · Multi-Source Playback (`Views`, `Items`, `Latest`, `Genres`, `Persons`, `WallPrefetch`, federated `Search`, exclusive non-primary Detail/Poster/Playback, TV `Seasons`/`Episodes`, Smart Auto `PlaybackInfo`, CDN Redirect `302` & Proxy Pass `206`, Favorites, Progress, restart ID stability, and Primary Offline `503` degradation) verified via isolated live HTTP script against 7 real upstreams; manual on-device Infuse/SenPlayer re-test pending. Custom `/play/video` upstream (`Upstream F`) still returns empty HTTP 403 from this host's egress IP (CDN/IP policy, not Relay auth). |
| VidHub | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |
| Fileball | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |
| Official Emby Client | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |

## 4. Known Upstream Quirks

| Upstream | Browse | Playback | Notes |
| --- | --- | --- | --- |
| Upstream F (custom `/play/video` gate) | Verified (Real: SenPlayer 6.2.3) | Blocked on this host | PlaybackInfo succeeds and DirectStreamUrl is `/play/video/{id}?api_key=…`. That gate 401s without a token and 403s (empty body, `X-Cdn-Node`, `X-Cache-Status=BYPASS`) with a valid token from this server's egress IP. `/Videos/stream*` 302s to the same URL. Transcoding is disabled. Configure `outbound_proxy_url` to an IP the upstream allows, rather than treating this as a broken Relay credential. |

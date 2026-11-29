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
| Video Transport Optimization (`Smart Auto` / `Direct Redirect` / `Proxy Pass`) | Phase 2 | Verified (Mock + Server-Side Live Probe) | Dedicated non-following redirect client (`http.ErrUseLastResponse`), multi-hop credential/SSRF/downgrade guards, short-lived in-memory redirect binding, Proxy Pass fallback (`OpenResponse` reuse), ephemeral/download forced proxy. Live server-side 302 + 206 Range verified on 2 CDN-backed upstreams (`Upstream A`, `Upstream B`); external client direct playback status documented in [TRANSPORT_COMPATIBILITY.md](TRANSPORT_COMPATIBILITY.md). |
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
| `GET /Users/{UserId}/Views` & `/UserViews` | Phase 1 / Phase 2 | Verified (Mock) | Returns Relay's persistent Virtual Libraries only (`Movies`, `TV Shows`, `Anime`, `Documentary`, `Variety`, custom); never exposes raw upstream library trees; enforces user allowlists & caller-scoped `ChildCount` |
| `GET /Users/{UserId}/Items` & `GET /Items` | Phase 1 / Phase 2 | Verified (Mock) | Virtual Library aggregation with cross-upstream dedup, global sorting, global pagination, SQLite local index acceleration + live fan-out fallback |
| `GET /Users/{UserId}/Items/{ItemId}` & `GET /Items/{ItemId}` | Phase 1 / Phase 2 | Verified (Mock) | Item details with strict Virtual Library & library-scope authorization + aggregated sanitized MediaSources/UserData |
| `GET /Users/{UserId}/Items/Latest` | Phase 1 / Phase 2 | Verified (Mock) | Returns JSON array `[]BaseItemDto` scoped to authorized Virtual Library mappings with cross-upstream dedup |
| `GET /Users/{UserId}/Items/Resume` | Phase 1 / Phase 2 | Verified (Mock) | Returns `QueryResult` of resumable items scoped to authorized mapped libraries with cross-upstream dedup |
| `GET /Shows/{ItemId}/Seasons` | Phase 1 / Phase 2 | Verified (Mock) | Unified multi-upstream Series/Season hierarchy under persistent `VirtualItemID` |
| `GET /Shows/{ItemId}/Episodes` | Phase 1 / Phase 2 | Verified (Mock) | Unified multi-upstream Episodes aggregated across mapped sources with `SeasonId`/`SeriesId` |
| `GET /Shows/NextUp` | Phase 1 / Phase 2 | Verified (Mock) | Next-up episodes scoped to authorized mapped libraries with cross-upstream dedup |
| `GET /Search/Hints` | Phase 1 / Phase 2 | Verified (Mock) | Quick search hints scoped to authorized mapped libraries with cross-upstream dedup |
| `GET/POST /Items/{ItemId}/PlaybackInfo` & `/Users/{UserId}/Items/{ItemId}/PlaybackInfo` | Phase 1 / Phase 2 | Verified (Mock) | Auth + device + quota + library-scope enforcement + multi-upstream MediaSource aggregation + failover scheduling + bound session |
| `GET/HEAD /Videos/{ItemId}/stream[.Container]` & `/original[.Container]` & `/universal` | Phase 1 | Verified (Mock) | Session-bound streaming proxy pass (incl. `/{MediaSourceId}/...`, unused reservation swap on alternate source selection, & repeated `/emby` prefix) |
| `GET/HEAD /Items/{ItemId}/Download` & `/Items/{ItemId}/File` | Phase 1 | Verified (Mock) | Session-bound direct download/stream proxy pass |
| `GET/HEAD /Videos/{ItemId}/{MediaSourceId}/Subtitles/{Index}[/{StartPositionTicks}]/Stream.{Format}` | Phase 1 | Verified (Mock) | Subtitle proxy pass bound to authorized source |
| `GET /Items/{ItemId}/Images/{ImageType}` & `/{ImageIndex}` | Phase 1 / Phase 2 | Verified (Mock) | Multi-upstream poster/image failover proxy pass with private `Cache-Control` |
| `POST /Sessions/Playing` | Phase 1 | Verified (Mock) | Updates local session & forwards to upstream |
| `POST /Sessions/Playing/Progress` | Phase 1 | Verified (Mock) | Heartbeat renewal, atomic progress save, upstream forward |
| `POST /Sessions/Playing/Stopped` | Phase 1 | Verified (Mock) | Cancels streams, saves history once, releases quota |
| `POST/DELETE /Users/{UserId}/FavoriteItems/{ItemId}` | Phase 1 | Verified (Mock) | Local favorite state + upstream sync |
| `POST/DELETE /Users/{UserId}/PlayedItems/{ItemId}` | Phase 1 | Verified (Mock) | Local played state + upstream sync |

## 3. Client Verification Matrix

| Client | Login | Library Browse | Search | Playback & Seek | Subtitles | Progress Sync | Status |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Infuse | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |
| SenPlayer | Verified (Real Client: 6.2.3 iOS — pre-Virtual-Library) | Pending re-test (Virtual Libraries live CLI verified) | Untested | Verified (CLI + HTTP 206 Range + ffprobe; pending device re-test) | Untested | Partial (Progress 204 observed) | Pre-refactor real browsing verified; post-refactor Virtual Library Federation (`Views`, global sort/pagination, TV hierarchy, poster fetch, `PlaybackInfo`, Range `206`, `Stopped`) verified via live HTTP client against 7 real upstreams, pending on-device Infuse/SenPlayer re-test. Custom `/play/video` upstream (`Upstream F`) still returns empty HTTP 403 from this host's egress IP (CDN/IP policy, not Relay auth). |
| VidHub | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |
| Fileball | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |
| Official Emby Client | Untested | Untested | Untested | Untested | Untested | Untested | Pending real device test |

## 4. Known Upstream Quirks

| Upstream | Browse | Playback | Notes |
| --- | --- | --- | --- |
| Upstream F (custom `/play/video` gate) | Verified (Real: SenPlayer 6.2.3) | Blocked on this host | PlaybackInfo succeeds and DirectStreamUrl is `/play/video/{id}?api_key=…`. That gate 401s without a token and 403s (empty body, `X-Cdn-Node`, `X-Cache-Status=BYPASS`) with a valid token from this server's egress IP. `/Videos/stream*` 302s to the same URL. Transcoding is disabled. Configure `outbound_proxy_url` to an IP the upstream allows, rather than treating this as a broken Relay credential. |

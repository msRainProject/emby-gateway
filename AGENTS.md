# Relay — Engineering & Agent Guidelines

This document supplements global coding rules with repository-specific conventions for **Relay (Emby Federation Gateway)**.

## 1. Non-Negotiable Engineering Rules

1. **Zero Fabrication**: Never present mock data as live backend state, never mark mock-tested endpoints as real-client verified, and never report unverified IP forwarding as successful.
2. **Strict Security Boundaries**:
   - Never hardcode default admin passwords or master encryption keys.
   - All upstream credentials must be encrypted at rest via `internal/account.Cipher` using an external master key.
   - Never proxy unvalidated client-supplied URLs; all outbound upstream dials must use `internal/upstream.SSRFGuard`.
   - Never share upstream tokens, device identities, or private cached items across different local users.
   - Never implement features that bypass upstream device authorization, IP policies, concurrency quotas, or DRM.
3. **Streaming Safety**:
   - Always stream using bounded buffers (e.g., 64 KiB); never read full media objects into memory.
   - Never apply short global request timeouts (`http.Server.WriteTimeout` / `http.Client.Timeout`) to video streams; use transport-level dial/header/idle timeouts plus request context cancellation.
   - Enforce playback session affinity: all HTTP Range requests for a `PlaySessionId` must target the exact bound upstream media file.
4. **Honest API Semantics**:
   - Unimplemented Emby endpoints must return `501 Not Implemented`, never fake `200 OK`.
   - Quota displays must distinguish `local_tracked` sessions from upstream-reported state.

## 2. Build & Test Commands

Ensure `/usr/local/go/bin` is on `PATH` if Go is installed under `/usr/local/go`.

```bash
# Build frontend static bundle and Go binary (single executable ./relay)
make build

# Run all Go unit & integration tests with race detector
make test

# Run development server (builds web bundle first if missing)
make dev
```

## 3. Code Organization Conventions

- Go code lives in `cmd/relay` and `internal/*`; avoid circular imports by keeping `internal/storage` focused on persistence and `internal/config` dependency-free.
- All database schema changes must be added as numbered SQL files in `migrations/` (never edit applied migrations in place once released).
- Keep frontend source in `web/` (SvelteKit + Svelte 5 + TypeScript + Tailwind CSS, `@sveltejs/adapter-static`), built to `web/build` and embedded via `web/embed.go`.
- Update `COMPATIBILITY.md` and `ROADMAP.md` whenever endpoints or phases are verified.

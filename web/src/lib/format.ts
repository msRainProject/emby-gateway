import { i18n } from './i18n/index.svelte';
import type { SessionView, TransportDefaultMode, TransportPolicyMode, Upstream } from './types';

export function canonicalTransportDefault(raw: string | undefined | null): TransportDefaultMode {
  const m = (raw || '').toLowerCase().trim();
  if (m === 'redirect' || m === 'direct') return 'direct';
  if (m === 'relay' || m === 'proxy') return 'proxy';
  return 'auto';
}

export function canonicalTransportPolicy(raw: string | undefined | null): TransportPolicyMode {
  const m = (raw || '').toLowerCase().trim();
  if (m === 'inherit' || m === '') return 'inherit';
  if (m === 'redirect' || m === 'direct') return 'direct';
  if (m === 'relay' || m === 'proxy') return 'proxy';
  if (m === 'auto') return 'auto';
  return 'inherit';
}

export function formatRuntimeTransport(mode: string | undefined | null): string {
  switch ((mode || 'proxy').toLowerCase()) {
    case 'cdn_redirect':
      return i18n.t('transport.runtimeCDN');
    case 'direct':
      return i18n.t('transport.runtimeDirect');
    default:
      return i18n.t('transport.runtimeProxy');
  }
}

export function formatBytes(bytes: number | undefined | null): string {
  const n = Number(bytes ?? 0);
  if (!Number.isFinite(n) || n <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  const exp = Math.min(Math.floor(Math.log(n) / Math.log(1024)), units.length - 1);
  const val = n / Math.pow(1024, exp);
  return `${val >= 100 || exp === 0 ? val.toFixed(0) : val >= 10 ? val.toFixed(1) : val.toFixed(2)} ${units[exp]}`;
}

export function formatBps(bps: number | undefined | null): string {
  const n = Number(bps ?? 0);
  if (!Number.isFinite(n) || n <= 0) return '0 bps';
  const units = ['bps', 'Kbps', 'Mbps', 'Gbps'];
  const exp = Math.min(Math.floor(Math.log(n) / Math.log(1000)), units.length - 1);
  const val = n / Math.pow(1000, exp);
  return `${val >= 100 || exp === 0 ? val.toFixed(0) : val >= 10 ? val.toFixed(1) : val.toFixed(2)} ${units[exp]}`;
}

export function formatUptime(seconds: number | undefined | null): string {
  const total = Math.max(0, Math.floor(Number(seconds ?? 0)));
  const d = Math.floor(total / 86400);
  const h = Math.floor((total % 86400) / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  if (d > 0) return i18n.t('time.uptimeDays', { d, h, m });
  if (h > 0) return i18n.t('time.uptimeHours', { h, m });
  if (m > 0) return i18n.t('time.uptimeMinutes', { m, s });
  return i18n.t('time.uptimeSeconds', { s });
}

// Emby ticks: 10,000,000 ticks = 1 second
export function formatTicks(ticks: number | undefined | null): string {
  const n = Number(ticks ?? 0);
  if (!Number.isFinite(n) || n <= 0) return '0:00';
  const totalSeconds = Math.floor(n / 10_000_000);
  const h = Math.floor(totalSeconds / 3600);
  const m = Math.floor((totalSeconds % 3600) / 60);
  const s = totalSeconds % 60;
  const pad = (v: number) => String(v).padStart(2, '0');
  return h > 0 ? `${h}:${pad(m)}:${pad(s)}` : `${m}:${pad(s)}`;
}

export function playbackProgressPct(positionTicks: number, runtimeTicks: number): number {
  if (!runtimeTicks || runtimeTicks <= 0) return 0;
  return Math.max(0, Math.min(100, Math.round((positionTicks / runtimeTicks) * 100)));
}

export function formatRelativeTime(iso: string | null | undefined): string {
  if (!iso) return i18n.t('time.never');
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  const diffSec = Math.floor((Date.now() - ts) / 1000);
  if (diffSec < 5) return i18n.t('time.justNow');
  if (diffSec < 60) return i18n.t('time.secondsAgo', { n: diffSec });
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return i18n.t('time.minutesAgo', { n: diffMin });
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return i18n.t('time.hoursAgo', { n: diffHr });
  const diffDay = Math.floor(diffHr / 24);
  if (diffDay < 30) return i18n.t('time.daysAgo', { n: diffDay });
  return new Date(ts).toLocaleDateString(i18n.locale === 'zh-CN' ? 'zh-CN' : 'en-US');
}

export function formatDateTime(iso: string | null | undefined): string {
  if (!iso) return '—';
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  return new Date(ts).toLocaleString(i18n.locale === 'zh-CN' ? 'zh-CN' : 'en-US', {
    month: 'short',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false
  });
}

export function parseUpstreamCIDRs(upstream: Upstream | null | undefined): string[] {
  if (!upstream) return [];
  if (Array.isArray(upstream.allow_private_cidrs)) {
    return upstream.allow_private_cidrs.filter((v) => typeof v === 'string' && v.trim() !== '');
  }
  if (upstream.allow_private_cidrs_json) {
    try {
      const parsed = JSON.parse(upstream.allow_private_cidrs_json);
      if (Array.isArray(parsed)) {
        return parsed.filter((v): v is string => typeof v === 'string' && v.trim() !== '');
      }
    } catch {
      return [];
    }
  }
  return [];
}

export function parseMultilineList(raw: string): string[] {
  return raw
    .split(/[\n,]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

export interface ClientIdentityFields {
  client: string;
  device: string;
  version: string;
  device_id: string;
}

export function parseClientIdentityJSON(raw: string | undefined | null): ClientIdentityFields {
  const empty: ClientIdentityFields = { client: '', device: '', version: '', device_id: '' };
  const trimmed = (raw ?? '').trim();
  if (!trimmed || trimmed === '{}' || trimmed === 'null') return empty;
  try {
    const parsed = JSON.parse(trimmed) as Record<string, unknown>;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return empty;
    return {
      client: typeof parsed.client === 'string' ? parsed.client : '',
      device: typeof parsed.device === 'string' ? parsed.device : '',
      version: typeof parsed.version === 'string' ? parsed.version : '',
      device_id: typeof parsed.device_id === 'string' ? parsed.device_id : ''
    };
  } catch {
    return empty;
  }
}

export function serializeClientIdentityJSON(fields: ClientIdentityFields): string {
  const out: Record<string, string> = {};
  const client = fields.client.trim();
  const device = fields.device.trim();
  const version = fields.version.trim();
  const deviceId = fields.device_id.trim();
  if (client) out.client = client;
  if (device) out.device = device;
  if (version) out.version = version;
  if (deviceId) out.device_id = deviceId;
  return Object.keys(out).length > 0 ? JSON.stringify(out) : '{}';
}

export function formatCustomHeadersText(raw: string | undefined | null): string {
  const trimmed = (raw ?? '').trim();
  if (!trimmed || trimmed === '{}' || trimmed === 'null') return '';
  try {
    const parsed = JSON.parse(trimmed) as Record<string, unknown>;
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return '';
    return Object.entries(parsed)
      .filter(([k, v]) => k.trim() !== '' && typeof v === 'string')
      .map(([k, v]) => `${k.trim()}: ${v}`)
      .join('\n');
  } catch {
    return '';
  }
}

const HTTP_HEADER_NAME_RE = /^[!#$%&'*+\-.^_`|~0-9A-Za-z]+$/;

export function parseCustomHeadersText(
  raw: string
): { ok: true; json: string } | { ok: false; errorLine: string } {
  const headers: Record<string, string> = {};
  const lines = raw.split(/\r?\n/);
  for (const line of lines) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const colonIdx = trimmed.indexOf(':');
    if (colonIdx <= 0) {
      return { ok: false, errorLine: trimmed };
    }
    const name = trimmed.slice(0, colonIdx).trim();
    const value = trimmed.slice(colonIdx + 1).trim();
    if (!name || !HTTP_HEADER_NAME_RE.test(name)) {
      return { ok: false, errorLine: trimmed };
    }
    headers[name] = value;
  }
  return {
    ok: true,
    json: Object.keys(headers).length > 0 ? JSON.stringify(headers) : '{}'
  };
}

export function normalizeSession(raw: SessionView): SessionView {
  if (raw && raw.session && typeof raw.session === 'object') {
    return {
      ...raw.session,
      http_connections: raw.http_connections ?? raw.active_http_connections ?? raw.session.http_connections,
      active_http_connections:
        raw.active_http_connections ?? raw.http_connections ?? raw.session.active_http_connections
    };
  }
  return raw;
}

export function sessionHttpConnections(s: SessionView): number {
  return s.http_connections ?? s.active_http_connections ?? 0;
}

export function formatAuthMode(mode: string | undefined): string {
  switch (mode) {
    case 'personal':
      return i18n.t('authMode.personal');
    case 'user_binding':
      return i18n.t('authMode.user_binding');
    case 'authorized_shared':
      return i18n.t('authMode.authorized_shared');
    default:
      return mode || '—';
  }
}

export function formatIPForwardStatus(status: string | undefined): string {
  switch (status) {
    case 'verified':
      return i18n.t('status.verified');
    case 'unverified':
      return i18n.t('status.unverified');
    case 'rejected':
      return i18n.t('status.rejected');
    case 'not_applicable':
      return i18n.t('status.not_applicable');
    default:
      return status || i18n.t('status.not_applicable');
  }
}

export function formatQuotaScope(scope: string | undefined): string {
  if (scope === 'local_tracked' || !scope) return i18n.t('status.local_tracked');
  return scope
    .split('_')
    .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
    .join(' ');
}

export function formatCategory(category: string | undefined): string {
  switch (category) {
    case 'all':
      return i18n.t('logs.cat.all');
    case 'system':
      return i18n.t('logs.cat.system');
    case 'upstream_api':
      return i18n.t('logs.cat.upstream_api');
    case 'auth':
      return i18n.t('logs.cat.auth');
    case 'playback':
      return i18n.t('logs.cat.playback');
    case 'routing':
      return i18n.t('logs.cat.routing');
    case 'network_error':
      return i18n.t('logs.cat.network_error');
    case 'quota_error':
      return i18n.t('logs.cat.quota_error');
    default:
      return category || '—';
  }
}

export function tryPrettyJSON(raw: string | undefined | null): string {
  if (!raw || raw === '{}') return '';
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}

export type DirectRedirectKind =
  | 'supported'
  | 'conditional'
  | 'failed'
  | 'unknown'
  | 'blocked'
  | 'origin';

export function directRedirectKind(up: {
  direct_redirect_status?: string | null;
  direct_cdn_detected?: boolean;
}): DirectRedirectKind {
  switch ((up.direct_redirect_status || 'unknown').toLowerCase()) {
    case 'supported':
      return 'supported';
    case 'conditional':
      return 'conditional';
    case 'failed':
      return 'failed';
    case 'unsupported':
      return up.direct_cdn_detected ? 'blocked' : 'origin';
    default:
      return 'unknown';
  }
}

export function directRedirectBadgeStatus(kind: DirectRedirectKind): string {
  switch (kind) {
    case 'blocked':
      return 'redirect_blocked';
    case 'origin':
      return 'origin_direct';
    default:
      return kind;
  }
}

import { api, getStoredToken } from './api';
import { i18n } from './i18n/index.svelte';
import type {
  AccountAuthorizedUpstream,
  Device,
  DeviceCategory,
  MediaWatchItem,
  NormalizedAuthorizedUpstream,
  WatchHistoryItemView,
  WatchMediaSort,
  WatchTimelineBucket
} from './types';

export function buildWatchImagePath(
  mode: 'account' | 'admin',
  itemId: string,
  kind: 'poster' | 'backdrop',
  userId = '',
  maxWidth?: number
): string | null {
  if (!itemId) return null;
  if (mode === 'admin' && !userId) return null;
  const w = maxWidth ?? (kind === 'backdrop' ? 720 : 400);
  const typeParam = kind === 'backdrop' ? '&type=backdrop' : '';
  if (mode === 'admin') {
    return `/api/v1/users/${encodeURIComponent(userId)}/watch-history/${encodeURIComponent(itemId)}/poster?maxWidth=${w}${typeParam}`;
  }
  return `/api/v1/account/watch-history/${encodeURIComponent(itemId)}/poster?maxWidth=${w}${typeParam}`;
}

export function toMediaWatchItem(
  raw: WatchHistoryItemView,
  mode: 'account' | 'admin' = 'account',
  userId = ''
): MediaWatchItem {
  const posterUrl = raw.has_poster
    ? buildWatchImagePath(mode, raw.gateway_item_id, 'poster', userId)
    : null;
  const backdropUrl = raw.has_poster
    ? buildWatchImagePath(mode, raw.gateway_item_id, 'backdrop', userId)
    : null;

  return {
    gatewayItemId: raw.gateway_item_id,
    title: raw.title,
    originalTitle: raw.original_title,
    seriesId: raw.series_id,
    seriesName: raw.series_name,
    seasonNumber: raw.season_number,
    episodeNumber: raw.episode_number,
    year: raw.production_year && raw.production_year > 0 ? raw.production_year : undefined,
    mediaType: raw.item_type || '',
    posterUrl,
    backdropUrl,
    positionTicks: raw.position_ticks ?? 0,
    runtimeTicks: raw.runtime_ticks ?? 0,
    playedPercentage: raw.played_percentage ?? 0,
    played: Boolean(raw.played),
    isFavorite: Boolean(raw.is_favorite),
    playCount: raw.play_count ?? 0,
    hasHistory: Boolean(raw.has_history),
    lastPlayedAt: raw.last_played_at ?? null,
    favoritedAt: raw.favorited_at ?? null,
    upstreamId: raw.last_upstream_id,
    upstreamName: raw.last_upstream_name,
    hasPoster: Boolean(raw.has_poster),
    raw
  };
}

export function isEpisodeItem(item: Pick<MediaWatchItem, 'mediaType'>): boolean {
  return (item.mediaType || '').toLowerCase() === 'episode';
}

export function isSeriesItem(item: Pick<MediaWatchItem, 'mediaType'>): boolean {
  return (item.mediaType || '').toLowerCase() === 'series';
}

export function getMediaEpisodeTag(
  item: Pick<MediaWatchItem, 'mediaType' | 'seasonNumber' | 'episodeNumber'>
): string {
  if (!isEpisodeItem(item)) return '';
  const s = item.seasonNumber ?? 0;
  const e = item.episodeNumber ?? 0;
  if (s <= 0 && e <= 0) return '';
  return `S${String(s).padStart(2, '0')}E${String(e).padStart(2, '0')}`;
}

export function getMediaDisplayTitle(item: MediaWatchItem): string {
  if (isEpisodeItem(item) && item.seriesName) {
    return item.seriesName;
  }
  return item.title || item.gatewayItemId;
}

export function getMediaEpisodeSubtitle(item: MediaWatchItem): string {
  if (!isEpisodeItem(item)) return '';
  const parts: string[] = [];
  const tag = getMediaEpisodeTag(item);
  if (tag) parts.push(tag);
  if (item.title && item.title !== item.seriesName) {
    parts.push(item.title);
  }
  return parts.join(' · ');
}

export function getMediaTypeLabel(mediaType: string | undefined): string {
  const t = (mediaType || '').toLowerCase();
  if (t === 'movie') return i18n.t('watch.typeMovie');
  if (t === 'episode') return i18n.t('watch.typeEpisode');
  if (t === 'series') return i18n.t('watch.typeSeries');
  return mediaType || '';
}

export function getMediaProgressPct(item: Pick<MediaWatchItem, 'played' | 'playedPercentage' | 'positionTicks' | 'runtimeTicks'>): number {
  if (item.played) return 100;
  if (item.playedPercentage > 0) {
    return Math.max(0, Math.min(100, Math.round(item.playedPercentage)));
  }
  if (item.runtimeTicks > 0 && item.positionTicks > 0) {
    return Math.max(0, Math.min(100, Math.round((item.positionTicks / item.runtimeTicks) * 100)));
  }
  return 0;
}

export function getMediaRemainingTicks(
  item: Pick<MediaWatchItem, 'played' | 'positionTicks' | 'runtimeTicks'>
): number {
  if (item.played || item.runtimeTicks <= 0) return 0;
  return Math.max(0, item.runtimeTicks - item.positionTicks);
}

export function formatRemainingTime(remainingTicks: number): string {
  if (!Number.isFinite(remainingTicks) || remainingTicks <= 0) return '';
  const totalMinutes = Math.max(1, Math.round(remainingTicks / 600_000_000));
  const hours = Math.floor(totalMinutes / 60);
  const mins = totalMinutes % 60;
  if (hours > 0 && mins > 0) {
    return i18n.t('ps.remainingHoursMins', { h: hours, m: mins });
  }
  if (hours > 0) {
    return i18n.t('ps.remainingHours', { h: hours });
  }
  return i18n.t('ps.remainingMins', { m: mins });
}

export function getItemSortTimestamp(item: MediaWatchItem, preferFavoriteTime = false): number {
  const iso = preferFavoriteTime
    ? item.favoritedAt || item.lastPlayedAt
    : item.lastPlayedAt || item.favoritedAt;
  if (!iso) return 0;
  const parsed = Date.parse(iso);
  return Number.isNaN(parsed) ? 0 : parsed;
}

export function sortMediaItems(
  items: MediaWatchItem[],
  sort: WatchMediaSort,
  preferFavoriteTime = false
): MediaWatchItem[] {
  const copy = [...items];
  switch (sort) {
    case 'title':
      return copy.sort((a, b) =>
        getMediaDisplayTitle(a).localeCompare(getMediaDisplayTitle(b), i18n.locale === 'zh-CN' ? 'zh-CN' : 'en', {
          sensitivity: 'base'
        })
      );
    case 'year':
      return copy.sort((a, b) => {
        const diff = (b.year ?? 0) - (a.year ?? 0);
        if (diff !== 0) return diff;
        return getItemSortTimestamp(b, preferFavoriteTime) - getItemSortTimestamp(a, preferFavoriteTime);
      });
    case 'progress':
      return copy.sort((a, b) => {
        const diff = getMediaProgressPct(b) - getMediaProgressPct(a);
        if (diff !== 0) return diff;
        return getItemSortTimestamp(b, preferFavoriteTime) - getItemSortTimestamp(a, preferFavoriteTime);
      });
    case 'recent':
    default:
      return copy.sort(
        (a, b) => getItemSortTimestamp(b, preferFavoriteTime) - getItemSortTimestamp(a, preferFavoriteTime)
      );
  }
}

export function resolveTimelineBucket(iso: string | null | undefined, now = new Date()): WatchTimelineBucket {
  if (!iso) return 'earlier';
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return 'earlier';

  const startOfToday = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const startOfYesterday = startOfToday - 86_400_000;
  // Local week boundary (last 7 days inclusive of today)
  const startOfWeek = startOfToday - 6 * 86_400_000;

  if (ts >= startOfToday) return 'today';
  if (ts >= startOfYesterday) return 'yesterday';
  if (ts >= startOfWeek) return 'this_week';
  return 'earlier';
}

export function groupMediaByTimeline(
  items: MediaWatchItem[]
): { bucket: WatchTimelineBucket; items: MediaWatchItem[] }[] {
  const order: WatchTimelineBucket[] = ['today', 'yesterday', 'this_week', 'earlier'];
  const map = new Map<WatchTimelineBucket, MediaWatchItem[]>();
  const now = new Date();

  for (const item of items) {
    const bucket = resolveTimelineBucket(item.lastPlayedAt || item.favoritedAt, now);
    const list = map.get(bucket);
    if (list) list.push(item);
    else map.set(bucket, [item]);
  }

  return order
    .filter((b) => (map.get(b)?.length ?? 0) > 0)
    .map((bucket) => ({ bucket, items: map.get(bucket)! }));
}

export function getTimelineBucketLabel(bucket: WatchTimelineBucket): string {
  switch (bucket) {
    case 'today':
      return i18n.t('ps.groupToday');
    case 'yesterday':
      return i18n.t('ps.groupYesterday');
    case 'this_week':
      return i18n.t('ps.groupThisWeek');
    case 'earlier':
    default:
      return i18n.t('ps.groupEarlier');
  }
}

export function getUserInitials(displayName?: string, username?: string): string {
  const source = (displayName || username || 'R').trim();
  if (!source) return 'R';
  const parts = source.split(/\s+/).filter(Boolean);
  if (parts.length >= 2) {
    const first = Array.from(parts[0])[0] ?? '';
    const second = Array.from(parts[1])[0] ?? '';
    return (first + second).toUpperCase();
  }
  const chars = Array.from(source);
  // Single CJK character or up to 2 Latin characters
  if (/[\u4e00-\u9fff]/.test(chars[0] || '')) {
    return chars[0] || 'R';
  }
  return chars.slice(0, 2).join('').toUpperCase();
}

export function detectDeviceCategory(device: Pick<Device, 'device_name' | 'client_name' | 'user_agent'>): DeviceCategory {
  const hay = `${device.device_name || ''} ${device.client_name || ''} ${device.user_agent || ''}`.toLowerCase();
  if (
    hay.includes('apple tv') ||
    hay.includes('appletv') ||
    hay.includes('tvos') ||
    hay.includes('android tv') ||
    hay.includes('fire tv') ||
    hay.includes('shield') ||
    hay.includes('roku') ||
    hay.includes('webos') ||
    hay.includes('tizen') ||
    hay.includes('kodi') ||
    /\btv\b/.test(hay)
  ) {
    return 'tv';
  }
  if (hay.includes('ipad') || hay.includes('ipados') || hay.includes('tablet') || hay.includes('pad')) {
    return 'tablet';
  }
  if (
    hay.includes('iphone') ||
    hay.includes('ios') ||
    hay.includes('android') ||
    hay.includes('pixel') ||
    hay.includes('phone') ||
    hay.includes('mobile')
  ) {
    return 'mobile';
  }
  if (
    hay.includes('macbook') ||
    hay.includes('macintosh') ||
    hay.includes('macos') ||
    hay.includes('imac') ||
    hay.includes('windows') ||
    hay.includes('linux') ||
    hay.includes('desktop') ||
    hay.includes('mpv')
  ) {
    return 'desktop';
  }
  if (
    hay.includes('chrome') ||
    hay.includes('safari') ||
    hay.includes('firefox') ||
    hay.includes('edge') ||
    hay.includes('browser') ||
    hay.includes('web')
  ) {
    return 'web';
  }
  return 'generic';
}

export function normalizeAuthorizedUpstream(u: AccountAuthorizedUpstream): NormalizedAuthorizedUpstream {
  const upstreamId = u.upstream_id || u.id || u.upstream?.id || '';
  return {
    key: u.id || upstreamId || u.name || Math.random().toString(36),
    upstreamId,
    name: u.name || u.upstream_name || u.upstream?.name || upstreamId || i18n.t('common.upstream'),
    status: u.health_status || u.health?.status || u.status || 'unknown',
    accessMode: u.access_mode || u.permission?.access_mode || '',
    canPlayback: u.can_playback ?? u.permission?.can_playback ?? true,
    enabled: (u.enabled ?? u.permission?.enabled ?? true) && (u.upstream?.enabled ?? true),
    latencyMs: u.latency_ms ?? u.health?.latency_ms ?? 0,
    accountLabel: u.account_label || u.account?.label || ''
  };
}

// ============================================================================
// Authenticated Media Image Blob Cache (per-session, bounded LRU)
// Avoids duplicate downloads when switching grid/list views or navigating tabs.
// ============================================================================

const MAX_IMAGE_CACHE = 240;
let cachedTokenSnapshot: string | null = null;
const imageBlobCache = new Map<string, string | null>();
const inflightImages = new Map<string, Promise<string | null>>();

export function clearMediaImageCache(): void {
  for (const val of imageBlobCache.values()) {
    if (val) {
      try {
        URL.revokeObjectURL(val);
      } catch {
        // Ignore
      }
    }
  }
  imageBlobCache.clear();
  inflightImages.clear();
}

function ensureTokenScope(): void {
  const current = getStoredToken();
  if (current !== cachedTokenSnapshot) {
    clearMediaImageCache();
    cachedTokenSnapshot = current;
  }
}

export async function fetchCachedMediaImage(
  mode: 'account' | 'admin',
  itemId: string,
  kind: 'poster' | 'backdrop',
  userId = '',
  maxWidth?: number
): Promise<string | null> {
  if (!itemId) return null;
  if (mode === 'admin' && !userId) return null;
  ensureTokenScope();

  const w = maxWidth ?? (kind === 'backdrop' ? 720 : 400);
  const key = `${mode}:${userId}:${itemId}:${kind}:${w}`;

  if (imageBlobCache.has(key)) {
    const val = imageBlobCache.get(key) ?? null;
    // Refresh LRU order
    imageBlobCache.delete(key);
    imageBlobCache.set(key, val);
    return val;
  }

  const existing = inflightImages.get(key);
  if (existing) return existing;

  const p = (async () => {
    try {
      const url =
        mode === 'admin'
          ? kind === 'backdrop'
            ? await api.fetchUserWatchBackdrop(userId, itemId, w)
            : await api.fetchUserWatchPoster(userId, itemId, w)
          : kind === 'backdrop'
            ? await api.fetchAccountWatchBackdrop(itemId, w)
            : await api.fetchAccountWatchPoster(itemId, w);

      if (imageBlobCache.size >= MAX_IMAGE_CACHE) {
        const oldestKey = imageBlobCache.keys().next().value;
        if (oldestKey !== undefined) {
          const oldVal = imageBlobCache.get(oldestKey);
          if (oldVal) {
            try {
              URL.revokeObjectURL(oldVal);
            } catch {
              // Ignore
            }
          }
          imageBlobCache.delete(oldestKey);
        }
      }
      imageBlobCache.set(key, url);
      return url;
    } finally {
      inflightImages.delete(key);
    }
  })();

  inflightImages.set(key, p);
  return p;
}

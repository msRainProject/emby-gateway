<script lang="ts">
  import { Film, Loader2, RefreshCw, Server, Tv } from 'lucide-svelte';
  import { api } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import type {
    AggregatedMediaItemView,
    AggregatedSourceStatus,
    AggregatedUpstreamSourceView
  } from '$lib/types';

  let {
    item,
    probing = false,
    onProbe
  }: {
    item: AggregatedMediaItemView;
    probing?: boolean;
    onProbe: (item: AggregatedMediaItemView) => void;
  } = $props();

  let posterUrl = $state<string | null>(null);
  let posterFailed = $state(false);

  $effect(() => {
    const id = item.id;
    const hasPoster = item.has_poster;
    posterFailed = false;

    if (!id || !hasPoster) {
      posterUrl = null;
      return;
    }

    const controller = new AbortController();
    let createdUrl: string | null = null;
    let active = true;

    void api.fetchAggregatedMediaPoster(id, 300, controller.signal).then((url) => {
      if (!active) {
        if (url) URL.revokeObjectURL(url);
        return;
      }
      if (url) {
        createdUrl = url;
        posterUrl = url;
      } else {
        posterUrl = null;
        posterFailed = true;
      }
    });

    return () => {
      active = false;
      controller.abort();
      if (createdUrl) {
        URL.revokeObjectURL(createdUrl);
      }
    };
  });

  function statusLabel(st: AggregatedSourceStatus): string {
    switch (st) {
      case 'auto_primary':
        return i18n.t('libraries.mediaStatusAutoPrimary');
      case 'quota_full':
        return i18n.t('libraries.mediaStatusQuotaFull');
      case 'offline':
        return i18n.t('libraries.mediaStatusOffline');
      case 'unavailable':
        return i18n.t('libraries.mediaStatusUnavailable');
      default:
        return i18n.t('libraries.mediaStatusStandby');
    }
  }

  function statusClass(st: AggregatedSourceStatus): string {
    switch (st) {
      case 'auto_primary':
        return 'text-emerald-600 dark:text-emerald-400 font-medium';
      case 'quota_full':
        return 'text-amber-600 dark:text-amber-400 font-medium';
      case 'offline':
      case 'unavailable':
        return 'text-rose-600 dark:text-rose-400';
      default:
        return 'text-zinc-500 dark:text-zinc-400';
    }
  }

  function matchLabel(method: string): string {
    switch ((method || '').toLowerCase()) {
      case 'tmdb_id':
        return i18n.t('libraries.mediaMatchTmdb');
      case 'imdb_id':
        return i18n.t('libraries.mediaMatchImdb');
      case 'tvdb_id':
        return i18n.t('libraries.mediaMatchTvdb');
      case 'title_year':
        return i18n.t('libraries.mediaMatchTitleYear');
      case 'direct':
        return i18n.t('libraries.mediaMatchDirect');
      default:
        return '';
    }
  }

  function formatBitrate(bps: number): string {
    if (!bps || bps <= 0) return '';
    const mbps = bps / 1_000_000;
    if (mbps >= 1) return `${mbps.toFixed(1)} Mbps`;
    return `${Math.round(bps / 1000)} kbps`;
  }

  function primarySpecLine(src: AggregatedUpstreamSourceView): string {
    if (!src.probed || !src.media_sources || src.media_sources.length === 0) {
      if (item.item_type.toLowerCase() === 'series') {
        return i18n.t('libraries.mediaSeriesSpec');
      }
      if (probing) {
        return i18n.t('libraries.mediaLoadingSpec');
      }
      return i18n.t('libraries.mediaUnprobedSpec');
    }
    const top = src.media_sources[0];
    const parts: string[] = [];
    if (top.quality_label) parts.push(top.quality_label);
    else if (top.container) parts.push(top.container.toUpperCase());
    const br = formatBitrate(top.bitrate);
    if (br) parts.push(br);
    if (src.media_sources.length > 1) {
      parts.push(`+${src.media_sources.length - 1}`);
    }
    return parts.join(' · ') || top.container?.toUpperCase() || '-';
  }

  const subtitleText = $derived.by(() => {
    const parts: string[] = [];
    if (item.original_title && item.original_title !== item.title) {
      parts.push(item.original_title);
    }
    if (item.production_year > 0) {
      parts.push(String(item.production_year));
    }
    return parts.join(' · ');
  });
</script>

<article class="surface-card flex flex-col p-4 transition-colors">
  <!-- Header: Poster + Metadata -->
  <div class="flex gap-3.5 sm:gap-4">
    <div
      class="relative h-[116px] w-[78px] shrink-0 overflow-hidden rounded-xl border border-zinc-200/70 bg-zinc-100 shadow-xs sm:h-[132px] sm:w-[88px] dark:border-white/[0.08] dark:bg-zinc-800/80"
    >
      {#if posterUrl && !posterFailed}
        <img
          src={posterUrl}
          alt={item.title}
          loading="lazy"
          onerror={() => {
            posterFailed = true;
          }}
          class="h-full w-full object-cover"
        />
      {:else}
        <div class="flex h-full w-full items-center justify-center text-zinc-400 dark:text-zinc-500">
          {#if item.item_type.toLowerCase() === 'series'}
            <Tv class="h-6 w-6" strokeWidth={1.6} />
          {:else}
            <Film class="h-6 w-6" strokeWidth={1.6} />
          {/if}
        </div>
      {/if}
    </div>

    <div class="flex min-w-0 flex-1 flex-col justify-between">
      <div>
        <div class="flex items-start justify-between gap-2">
          <div class="min-w-0">
            <h3 class="truncate text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
              {item.title}
            </h3>
            {#if subtitleText}
              <p class="mt-0.5 truncate text-xs text-zinc-500 dark:text-zinc-400">
                {subtitleText}
              </p>
            {/if}
          </div>

          {#if item.item_type.toLowerCase() !== 'series'}
            <button
              type="button"
              class="btn-secondary shrink-0 px-2.5 py-1 text-[11px]"
              disabled={probing}
              onclick={() => onProbe(item)}
              title={item.probed_count > 0 ? i18n.t('libraries.mediaRefreshBtn') : i18n.t('libraries.mediaProbeBtn')}
            >
              {#if probing}
                <Loader2 class="h-3 w-3 animate-spin" />
                <span class="hidden sm:inline">{i18n.t('libraries.mediaProbingBtn')}</span>
              {:else}
                <RefreshCw class="h-3 w-3" />
                <span class="hidden sm:inline">
                  {item.probed_count > 0 ? i18n.t('libraries.mediaRefreshBtn') : i18n.t('libraries.mediaProbeBtn')}
                </span>
              {/if}
            </button>
          {/if}
        </div>

        <p class="mt-2 text-[13px] font-medium text-emerald-600 dark:text-emerald-400">
          {i18n.t('libraries.mediaSourcesCount', { count: item.source_count || item.upstream_count })}
        </p>

        <div class="mt-1.5 flex flex-wrap items-center gap-x-2.5 gap-y-1 text-[11px] text-zinc-500 dark:text-zinc-400">
          {#if item.tmdb_id}
            <span class="tnum font-mono text-zinc-600 dark:text-zinc-300">
              {i18n.t('libraries.mediaTmdbLabel', { id: item.tmdb_id })}
            </span>
          {/if}
          {#if item.imdb_id}
            <span class="tnum font-mono">
              {i18n.t('libraries.mediaImdbLabel', { id: item.imdb_id })}
            </span>
          {/if}
          {#if item.virtual_library_name}
            <span
              class="rounded-md border border-zinc-200/80 bg-zinc-50 px-1.5 py-0.5 text-[10px] font-medium text-zinc-600 dark:border-white/[0.08] dark:bg-white/[0.04] dark:text-zinc-300"
            >
              {item.virtual_library_name}
            </span>
          {/if}
          {#if item.edition_tag}
            <span
              class="rounded-md border border-indigo-200/70 bg-indigo-50/70 px-1.5 py-0.5 text-[10px] font-medium text-indigo-700 dark:border-indigo-400/20 dark:bg-indigo-500/10 dark:text-indigo-300"
            >
              {item.edition_tag}
            </span>
          {/if}
        </div>
      </div>
    </div>
  </div>

  <!-- Divider -->
  <div class="my-3.5 border-t border-zinc-200/70 dark:border-white/[0.07]"></div>

  <!-- Upstream Playback Sources List -->
  <div class="space-y-2.5">
    {#each item.sources as src (src.upstream_id)}
      {@const mLabel = matchLabel(src.match_method)}
      <div
        class="flex items-center justify-between gap-3 rounded-xl px-2 py-1.5 transition-colors hover:bg-zinc-950/[0.03] dark:hover:bg-white/[0.03]"
        title={src.status_reason || item.decision_reason}
      >
        <div class="flex min-w-0 items-start gap-2.5">
          <div
            class="mt-0.5 flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-zinc-200/80 bg-zinc-50 text-zinc-500 dark:border-white/[0.08] dark:bg-white/[0.04] dark:text-zinc-400"
          >
            <Server class="h-3.5 w-3.5" strokeWidth={1.75} />
          </div>

          <div class="min-w-0">
            <div class="flex flex-wrap items-center gap-1.5">
              <span class="truncate text-[13px] font-medium text-zinc-900 dark:text-zinc-100">
                {src.upstream_name}
              </span>
              {#if mLabel}
                <span
                  class="rounded bg-zinc-100 px-1.5 py-0.25 text-[10px] font-medium text-zinc-500 dark:bg-white/[0.06] dark:text-zinc-400"
                >
                  {mLabel}
                </span>
              {/if}
              {#if src.latency_ms > 0}
                <span class="tnum text-[10px] text-zinc-400 dark:text-zinc-500">
                  {src.latency_ms}ms
                </span>
              {/if}
            </div>

            <p
              class="mt-0.5 truncate text-xs {src.probed
                ? 'text-zinc-600 dark:text-zinc-300'
                : 'text-zinc-400 dark:text-zinc-500'}"
            >
              {primarySpecLine(src)}
            </p>
          </div>
        </div>

        <div class="shrink-0 text-right">
          <span class="text-xs {statusClass(src.status)}">
            {statusLabel(src.status)}
          </span>
          {#if src.max_sessions > 0 && (src.status === 'quota_full' || src.active_sessions > 0)}
            <p class="tnum mt-0.5 text-[10px] text-zinc-400 dark:text-zinc-500">
              {src.active_sessions}/{src.max_sessions}
            </p>
          {/if}
        </div>
      </div>
    {/each}
  </div>
</article>

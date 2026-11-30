<script lang="ts">
  import { Check, Film, Heart, Loader2, Trash2, Tv } from 'lucide-svelte';
  import { api } from '$lib/api';
  import { formatDateTime, formatRelativeTime, formatTicks } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { WatchHistoryItemView } from '$lib/types';

  let {
    item,
    mode,
    userId = '',
    busy = false,
    onTogglePlayed,
    onToggleFavorite,
    onDelete
  }: {
    item: WatchHistoryItemView;
    mode: 'admin' | 'account';
    userId?: string;
    busy?: boolean;
    onTogglePlayed: (item: WatchHistoryItemView) => void;
    onToggleFavorite: (item: WatchHistoryItemView) => void;
    onDelete: (item: WatchHistoryItemView) => void;
  } = $props();

  let posterUrl = $state<string | null>(null);
  let posterLoading = $state(false);
  let posterFailed = $state(false);

  $effect(() => {
    const id = item.gateway_item_id;
    const m = mode;
    const uid = userId;
    const hasPoster = item.has_poster;

    posterFailed = false;
    if (!id || !hasPoster || (m === 'admin' && !uid)) {
      posterUrl = null;
      posterLoading = false;
      return;
    }

    const controller = new AbortController();
    let createdUrl: string | null = null;
    let active = true;
    posterLoading = true;

    const fetcher =
      m === 'admin'
        ? api.fetchUserWatchPoster(uid, id, 320, controller.signal)
        : api.fetchAccountWatchPoster(id, 320, controller.signal);

    void fetcher.then((url) => {
      if (!active) {
        if (url) URL.revokeObjectURL(url);
        return;
      }
      posterLoading = false;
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

  const isEpisode = $derived((item.item_type || '').toLowerCase() === 'episode');
  const isSeries = $derived((item.item_type || '').toLowerCase() === 'series');

  const episodeCode = $derived.by(() => {
    if (!isEpisode) return '';
    const s = item.season_number ?? 0;
    const e = item.episode_number ?? 0;
    if (s <= 0 && e <= 0) return '';
    const sStr = String(s).padStart(2, '0');
    const eStr = String(e).padStart(2, '0');
    return `S${sStr}E${eStr}`;
  });

  const primaryTitle = $derived.by(() => {
    if (isEpisode && item.series_name) {
      return item.series_name;
    }
    return item.title || item.gateway_item_id;
  });

  const secondaryLine = $derived.by(() => {
    if (isEpisode) {
      const parts: string[] = [];
      if (episodeCode) parts.push(episodeCode);
      if (item.title && item.title !== item.series_name) parts.push(item.title);
      return parts.join(' · ');
    }
    const parts: string[] = [];
    if (item.production_year && item.production_year > 0) parts.push(String(item.production_year));
    if (item.original_title && item.original_title !== item.title) parts.push(item.original_title);
    return parts.join(' · ');
  });

  const progressPct = $derived.by(() => {
    if (item.played) return 100;
    const p = Math.round(item.played_percentage || 0);
    return Math.max(0, Math.min(100, p));
  });

  const typeLabel = $derived.by(() => {
    const t = (item.item_type || '').toLowerCase();
    if (t === 'movie') return i18n.t('watch.typeMovie');
    if (t === 'episode') return i18n.t('watch.typeEpisode');
    if (t === 'series') return i18n.t('watch.typeSeries');
    return item.item_type || '';
  });

  const timestampIso = $derived(item.last_played_at || item.favorited_at || null);
</script>

<article
  class="group relative flex gap-3.5 rounded-2xl border border-zinc-200/75 bg-white/85 p-3 transition-all hover:border-zinc-300/90 hover:shadow-xs dark:border-white/[0.08] dark:bg-zinc-900/55 dark:hover:border-white/[0.14]"
>
  <!-- 2:3 Cover Poster -->
  <div
    class="relative h-[108px] w-[72px] shrink-0 overflow-hidden rounded-xl border border-zinc-200/80 bg-zinc-100 shadow-xs dark:border-white/[0.08] dark:bg-zinc-800/80"
  >
    {#if posterUrl && !posterFailed}
      <img
        src={posterUrl}
        alt={primaryTitle}
        loading="lazy"
        onerror={() => {
          posterFailed = true;
        }}
        class="h-full w-full object-cover transition-transform duration-300 group-hover:scale-[1.03]"
      />
    {:else if posterLoading}
      <div class="h-full w-full animate-pulse bg-zinc-200/70 dark:bg-zinc-800"></div>
    {:else}
      <div
        class="flex h-full w-full flex-col items-center justify-center gap-1 text-zinc-400 dark:text-zinc-500"
      >
        {#if isEpisode || isSeries}
          <Tv class="h-5 w-5" />
        {:else}
          <Film class="h-5 w-5" />
        {/if}
      </div>
    {/if}

    <!-- Subtle top-right favorite indicator on poster -->
    {#if item.is_favorite}
      <span
        class="absolute top-1.5 right-1.5 flex h-5 w-5 items-center justify-center rounded-full bg-black/55 text-rose-400 backdrop-blur-xs"
        title={i18n.t('watch.tabFavorites')}
      >
        <Heart class="h-3 w-3 fill-current" />
      </span>
    {/if}

    <!-- Subtle top-left played checkmark on poster -->
    {#if item.played}
      <span
        class="absolute top-1.5 left-1.5 flex h-5 w-5 items-center justify-center rounded-full bg-emerald-500/90 text-white shadow-xs"
        title={i18n.t('watch.badgePlayed')}
      >
        <Check class="h-3 w-3" strokeWidth={2.75} />
      </span>
    {/if}

    <!-- Bottom progress bar overlay -->
    {#if item.played || item.position_ticks > 0}
      <div class="absolute inset-x-0 bottom-0 h-1 bg-black/45">
        <div
          class="h-full transition-all {item.played ? 'bg-emerald-400' : 'bg-sky-400'}"
          style="width: {progressPct}%"
        ></div>
      </div>
    {/if}
  </div>

  <!-- Info & Actions -->
  <div class="flex min-w-0 flex-1 flex-col justify-between">
    <div class="min-w-0">
      <div class="flex items-start justify-between gap-2">
        <div class="min-w-0">
          <h3 class="truncate text-sm font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {primaryTitle}
          </h3>
          {#if secondaryLine}
            <p class="mt-0.5 truncate text-xs text-zinc-500 dark:text-zinc-400">
              {secondaryLine}
            </p>
          {/if}
        </div>

        {#if typeLabel}
          <span
            class="shrink-0 rounded-md border border-zinc-200/80 bg-zinc-50 px-1.5 py-0.5 text-[10px] font-medium text-zinc-600 dark:border-white/[0.08] dark:bg-zinc-800/80 dark:text-zinc-300"
          >
            {typeLabel}
          </span>
        {/if}
      </div>

      <!-- Progress / Status row -->
      <div class="tnum mt-2 flex flex-wrap items-center gap-x-2 gap-y-1 text-[11px]">
        {#if item.played}
          <span
            class="inline-flex items-center gap-1 rounded-full bg-emerald-500/12 px-2 py-0.5 font-medium text-emerald-700 dark:bg-emerald-500/18 dark:text-emerald-300"
          >
            <Check class="h-3 w-3" />
            <span>{i18n.t('watch.badgePlayed')}</span>
            {#if item.play_count > 1}
              <span>· {i18n.t('watch.playCount', { count: item.play_count })}</span>
            {/if}
          </span>
        {:else if item.position_ticks > 0}
          <span class="font-mono font-medium text-zinc-800 dark:text-zinc-200">
            {formatTicks(item.position_ticks)}{#if item.runtime_ticks > 0} / {formatTicks(item.runtime_ticks)}{/if}
          </span>
          {#if item.runtime_ticks > 0}
            <span class="text-sky-600 dark:text-sky-400">({progressPct}%)</span>
          {/if}
        {/if}

        {#if item.last_upstream_name}
          <span class="text-zinc-500 dark:text-zinc-400">
            {i18n.t('watch.sourceLabel', { name: item.last_upstream_name })}
          </span>
        {/if}
      </div>
    </div>

    <!-- Footer: Timestamp + Quick Actions -->
    <div class="mt-2.5 flex items-center justify-between gap-2 border-t border-zinc-200/60 pt-2 dark:border-white/[0.06]">
      <span
        class="tnum truncate text-[11px] text-zinc-500 dark:text-zinc-400"
        title={timestampIso ? formatDateTime(timestampIso) : ''}
      >
        {#if item.last_played_at}
          {i18n.t('watch.watchedAt', { time: formatRelativeTime(item.last_played_at) })}
        {:else if item.favorited_at}
          {i18n.t('watch.favoritedAt', { time: formatRelativeTime(item.favorited_at) })}
        {/if}
      </span>

      <div class="flex shrink-0 items-center gap-1">
        <button
          type="button"
          class="inline-flex h-7 w-7 items-center justify-center rounded-lg border transition-colors {item.is_favorite
            ? 'border-rose-500/30 bg-rose-500/10 text-rose-600 hover:bg-rose-500/15 dark:text-rose-400'
            : 'border-zinc-200/80 bg-zinc-50/80 text-zinc-500 hover:text-zinc-900 dark:border-white/[0.08] dark:bg-zinc-800/60 dark:text-zinc-400 dark:hover:text-zinc-100'}"
          disabled={busy}
          title={item.is_favorite ? i18n.t('watch.actionUnfavorite') : i18n.t('watch.actionFavorite')}
          aria-label={item.is_favorite ? i18n.t('watch.actionUnfavorite') : i18n.t('watch.actionFavorite')}
          onclick={() => onToggleFavorite(item)}
        >
          {#if busy}
            <Loader2 class="h-3.5 w-3.5 animate-spin" />
          {:else}
            <Heart class="h-3.5 w-3.5 {item.is_favorite ? 'fill-current' : ''}" />
          {/if}
        </button>

        <button
          type="button"
          class="inline-flex h-7 w-7 items-center justify-center rounded-lg border transition-colors {item.played
            ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-600 hover:bg-emerald-500/15 dark:text-emerald-400'
            : 'border-zinc-200/80 bg-zinc-50/80 text-zinc-500 hover:text-zinc-900 dark:border-white/[0.08] dark:bg-zinc-800/60 dark:text-zinc-400 dark:hover:text-zinc-100'}"
          disabled={busy}
          title={item.played ? i18n.t('watch.actionMarkUnplayed') : i18n.t('watch.actionMarkPlayed')}
          aria-label={item.played ? i18n.t('watch.actionMarkUnplayed') : i18n.t('watch.actionMarkPlayed')}
          onclick={() => onTogglePlayed(item)}
        >
          <Check class="h-3.5 w-3.5" />
        </button>

        {#if item.has_history}
          <button
            type="button"
            class="inline-flex h-7 w-7 items-center justify-center rounded-lg border border-zinc-200/80 bg-zinc-50/80 text-zinc-500 transition-colors hover:border-rose-500/30 hover:bg-rose-500/10 hover:text-rose-600 dark:border-white/[0.08] dark:bg-zinc-800/60 dark:text-zinc-400 dark:hover:text-rose-400"
            disabled={busy}
            title={i18n.t('watch.actionDelete')}
            aria-label={i18n.t('watch.actionDelete')}
            onclick={() => onDelete(item)}
          >
            <Trash2 class="h-3.5 w-3.5" />
          </button>
        {/if}
      </div>
    </div>
  </div>
</article>

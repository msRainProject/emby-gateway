<script lang="ts">
  import { untrack } from 'svelte';
  import { Check, Film, Heart, Loader2, MoreHorizontal, Trash2, Tv } from 'lucide-svelte';
  import { formatDateTime, formatRelativeTime, formatTicks } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import {
    fetchCachedMediaImage,
    getMediaDisplayTitle,
    getMediaEpisodeTag,
    getMediaProgressPct,
    getMediaTypeLabel,
    isEpisodeItem,
    isSeriesItem
  } from '$lib/media';
  import type { MediaWatchItem } from '$lib/types';

  let {
    items,
    mode,
    userId = '',
    busyItemId = null,
    preferFavoriteTime = false,
    hideDelete = false,
    onTogglePlayed,
    onToggleFavorite,
    onRequestDelete
  }: {
    items: MediaWatchItem[];
    mode: 'account' | 'admin';
    userId?: string;
    busyItemId?: string | null;
    preferFavoriteTime?: boolean;
    hideDelete?: boolean;
    onTogglePlayed: (item: MediaWatchItem) => void;
    onToggleFavorite: (item: MediaWatchItem) => void;
    onRequestDelete?: (item: MediaWatchItem) => void;
  } = $props();

  let posterUrls = $state<Record<string, string | null>>({});
  let posterLoading = $state<Record<string, boolean>>({});
  let posterFailed = $state<Record<string, boolean>>({});
  let openMenuId = $state<string | null>(null);

  const initiatedKeys = new Set<string>();
  let destroyed = false;

  $effect(() => {
    return () => {
      destroyed = true;
    };
  });

  $effect(() => {
    const m = mode;
    const uid = userId;
    const list = items;

    untrack(() => {
      for (const item of list) {
        if (!item.hasPoster || !item.gatewayItemId || (m === 'admin' && !uid)) continue;
        const cacheKey = `${m}:${uid}:${item.gatewayItemId}`;
        if (initiatedKeys.has(cacheKey)) continue;
        initiatedKeys.add(cacheKey);
        posterLoading[cacheKey] = true;

        void fetchCachedMediaImage(m, item.gatewayItemId, 'poster', uid, 400).then((url) => {
          if (destroyed) return;
          posterLoading[cacheKey] = false;
          if (url) {
            posterUrls[cacheKey] = url;
          } else {
            posterFailed[cacheKey] = true;
          }
        });
      }
    });
  });

  $effect(() => {
    if (!openMenuId || typeof document === 'undefined') return;
    const currentId = openMenuId;

    const handlePointerDown = (event: PointerEvent) => {
      const target = event.target as HTMLElement | null;
      if (!target) return;
      const menuHost = target.closest('[data-list-menu-id]');
      if (!menuHost || menuHost.getAttribute('data-list-menu-id') !== currentId) {
        openMenuId = null;
      }
    };

    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        openMenuId = null;
      }
    };

    document.addEventListener('pointerdown', handlePointerDown);
    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('pointerdown', handlePointerDown);
      document.removeEventListener('keydown', handleKeyDown);
    };
  });

  function rowCacheKey(item: MediaWatchItem): string {
    return `${mode}:${userId}:${item.gatewayItemId}`;
  }

  function rowMetaParts(item: MediaWatchItem): string[] {
    const parts: string[] = [];
    const episode = isEpisodeItem(item);
    if (episode && item.title && item.title !== item.seriesName) {
      parts.push(item.title);
    }
    if (item.year && item.year > 0) {
      parts.push(String(item.year));
    }
    const typeLabel = getMediaTypeLabel(item.mediaType);
    if (typeLabel) {
      parts.push(typeLabel);
    }
    return parts;
  }

  function rowTimestamp(item: MediaWatchItem): string | null {
    return preferFavoriteTime
      ? item.favoritedAt || item.lastPlayedAt
      : item.lastPlayedAt || item.favoritedAt;
  }

  function handleMenuFavorite(item: MediaWatchItem) {
    openMenuId = null;
    onToggleFavorite(item);
  }

  function handleMenuPlayed(item: MediaWatchItem) {
    openMenuId = null;
    onTogglePlayed(item);
  }

  function handleMenuDelete(item: MediaWatchItem) {
    openMenuId = null;
    onRequestDelete?.(item);
  }
</script>

<div class="ps-surface divide-y divide-[var(--ps-border)]">
  {#each items as item (item.gatewayItemId)}
    {@const key = rowCacheKey(item)}
    {@const poster = posterUrls[key]}
    {@const loadingPoster = Boolean(posterLoading[key])}
    {@const failedPoster = Boolean(posterFailed[key])}
    {@const displayTitle = getMediaDisplayTitle(item)}
    {@const episodeTag = getMediaEpisodeTag(item)}
    {@const metaParts = rowMetaParts(item)}
    {@const progressPct = getMediaProgressPct(item)}
    {@const displayIso = rowTimestamp(item)}
    {@const busy = busyItemId === item.gatewayItemId}
    {@const canDelete = !hideDelete && item.hasHistory && Boolean(onRequestDelete)}
    {@const menuOpen = openMenuId === item.gatewayItemId}
    {@const isTv = isEpisodeItem(item) || isSeriesItem(item)}

    <div
      class="group relative flex items-center gap-3.5 px-3.5 py-2.5 transition-colors first:rounded-t-[12px] last:rounded-b-[12px] hover:bg-[var(--ps-surface-subtle)]/55 sm:px-4 {menuOpen
        ? 'z-30'
        : ''}"
    >
      <!-- Mini 2:3 Poster -->
      <div
        class="relative aspect-[2/3] w-11 shrink-0 overflow-hidden rounded-[6px] bg-[var(--ps-surface-subtle)] ring-1 ring-inset ring-black/[0.06] dark:ring-white/[0.08]"
      >
        {#if poster && !failedPoster}
          <img
            src={poster}
            alt={displayTitle}
            loading="lazy"
            decoding="async"
            onerror={() => {
              posterFailed[key] = true;
            }}
            class="h-full w-full object-cover"
          />
        {:else if loadingPoster}
          <div class="ps-skeleton h-full w-full"></div>
        {:else}
          <div
            class="flex h-full w-full items-center justify-center text-[var(--ps-text-tertiary)]"
          >
            {#if isTv}
              <Tv class="h-4 w-4" strokeWidth={1.75} />
            {:else}
              <Film class="h-4 w-4" strokeWidth={1.75} />
            {/if}
          </div>
        {/if}

        {#if !item.played && item.positionTicks > 0}
          <div class="pointer-events-none absolute inset-x-0 bottom-0 h-[2.5px] bg-black/45">
            <div
              class="h-full bg-white/95"
              style="width: {Math.max(progressPct > 0 ? progressPct : 4, 4)}%"
            ></div>
          </div>
        {/if}
      </div>

      <!-- Title, Episode Tag, Year/Type & Muted Upstream -->
      <div class="min-w-0 flex-1">
        <div class="flex items-center gap-2">
          <h3
            class="truncate text-[13.5px] font-medium tracking-[-0.01em] text-[var(--ps-text-primary)]"
            title={displayTitle}
          >
            {displayTitle}
          </h3>
          {#if episodeTag}
            <span
              class="shrink-0 rounded bg-[var(--ps-surface-subtle)] px-1.5 py-0.5 font-mono text-[10.5px] font-medium text-[var(--ps-text-secondary)]"
            >
              {episodeTag}
            </span>
          {/if}
          {#if item.isFavorite}
            <Heart
              class="h-3 w-3 shrink-0 fill-rose-500 text-rose-500 sm:hidden"
              aria-hidden="true"
            />
          {/if}
        </div>

        <div
          class="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[12px] text-[var(--ps-text-secondary)]"
        >
          {#if metaParts.length > 0}
            <span class="truncate">{metaParts.join(' · ')}</span>
          {/if}
          {#if item.upstreamName}
            <span class="truncate text-[11.5px] text-[var(--ps-text-tertiary)]">
              {i18n.t('ps.sourceMuted', { name: item.upstreamName })}
            </span>
          {/if}
        </div>

        <!-- Mobile inline progress + relative time -->
        <div
          class="tnum mt-1 flex items-center gap-2.5 text-[11px] text-[var(--ps-text-secondary)] md:hidden"
        >
          {#if item.played}
            <span class="inline-flex items-center gap-1 font-medium text-emerald-600 dark:text-emerald-400">
              <Check class="h-3 w-3" strokeWidth={2.5} />
              <span>
                {i18n.t('watch.badgePlayed')}{#if item.playCount > 1}{' '}×{item.playCount}{/if}
              </span>
            </span>
          {:else if item.positionTicks > 0}
            <span class="font-mono">
              {formatTicks(item.positionTicks)}{#if item.runtimeTicks > 0} / {formatTicks(item.runtimeTicks)}{/if}
            </span>
            {#if item.runtimeTicks > 0 || item.playedPercentage > 0}
              <span class="text-[var(--ps-text-tertiary)]">{progressPct}%</span>
            {/if}
          {/if}
          {#if displayIso}
            <time
              class="text-[var(--ps-text-tertiary)] sm:hidden"
              datetime={displayIso}
              title={formatDateTime(displayIso)}
            >
              {formatRelativeTime(displayIso)}
            </time>
          {/if}
        </div>
      </div>

      <!-- Desktop Progress / Played Column -->
      <div class="hidden w-36 shrink-0 flex-col items-end gap-1 md:flex">
        {#if item.played}
          <span
            class="tnum inline-flex items-center gap-1 text-[12px] font-medium text-emerald-600 dark:text-emerald-400"
          >
            <Check class="h-3.5 w-3.5" strokeWidth={2.5} />
            <span>
              {i18n.t('watch.badgePlayed')}{#if item.playCount > 1}{' '}×{item.playCount}{/if}
            </span>
          </span>
        {:else if item.positionTicks > 0}
          <div class="h-[3px] w-24 overflow-hidden rounded-full bg-[var(--ps-surface-hover)]">
            <div
              class="h-full rounded-full bg-[var(--ps-text-primary)] transition-[width] duration-300"
              style="width: {Math.max(progressPct > 0 ? progressPct : 4, 4)}%"
            ></div>
          </div>
          <span class="tnum font-mono text-[11px] text-[var(--ps-text-secondary)]">
            {formatTicks(item.positionTicks)}{#if item.runtimeTicks > 0} / {formatTicks(item.runtimeTicks)}{/if}
          </span>
        {:else}
          <span class="text-[12px] text-[var(--ps-text-tertiary)]">—</span>
        {/if}
      </div>

      <!-- Relative Timestamp Column -->
      <div class="tnum hidden w-24 shrink-0 text-right text-[12px] text-[var(--ps-text-tertiary)] sm:block">
        {#if displayIso}
          <time datetime={displayIso} title={formatDateTime(displayIso)}>
            {formatRelativeTime(displayIso)}
          </time>
        {:else}
          <span>—</span>
        {/if}
      </div>

      <!-- Actions: Desktop inline buttons + Mobile popover menu -->
      <div class="flex shrink-0 items-center gap-1">
        <!-- Desktop Inline Actions -->
        <div class="hidden items-center gap-1 sm:flex">
          <button
            type="button"
            disabled={busy}
            onclick={() => onToggleFavorite(item)}
            aria-label={item.isFavorite
              ? i18n.t('watch.actionUnfavorite')
              : i18n.t('watch.actionFavorite')}
            title={item.isFavorite
              ? i18n.t('watch.actionUnfavorite')
              : i18n.t('watch.actionFavorite')}
            class="ps-focus flex h-8 w-8 cursor-pointer items-center justify-center rounded-lg transition-colors disabled:cursor-not-allowed disabled:opacity-50 {item.isFavorite
              ? 'bg-rose-500/10 text-rose-600 hover:bg-rose-500/15 dark:text-rose-400'
              : 'text-[var(--ps-text-tertiary)] hover:bg-[var(--ps-surface-hover)] hover:text-[var(--ps-text-primary)]'}"
          >
            {#if busy}
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
            {:else}
              <Heart class="h-3.5 w-3.5 {item.isFavorite ? 'fill-current' : ''}" />
            {/if}
          </button>

          <button
            type="button"
            disabled={busy}
            onclick={() => onTogglePlayed(item)}
            aria-label={item.played
              ? i18n.t('watch.actionMarkUnplayed')
              : i18n.t('watch.actionMarkPlayed')}
            title={item.played
              ? i18n.t('watch.actionMarkUnplayed')
              : i18n.t('watch.actionMarkPlayed')}
            class="ps-focus flex h-8 w-8 cursor-pointer items-center justify-center rounded-lg transition-colors disabled:cursor-not-allowed disabled:opacity-50 {item.played
              ? 'bg-emerald-500/10 text-emerald-600 hover:bg-emerald-500/15 dark:text-emerald-400'
              : 'text-[var(--ps-text-tertiary)] hover:bg-[var(--ps-surface-hover)] hover:text-[var(--ps-text-primary)]'}"
          >
            <Check class="h-3.5 w-3.5" />
          </button>

          {#if canDelete}
            <button
              type="button"
              disabled={busy}
              onclick={() => onRequestDelete?.(item)}
              aria-label={i18n.t('watch.actionDelete')}
              title={i18n.t('watch.actionDelete')}
              class="ps-focus flex h-8 w-8 cursor-pointer items-center justify-center rounded-lg text-[var(--ps-text-tertiary)] transition-colors hover:bg-rose-500/10 hover:text-rose-600 disabled:cursor-not-allowed disabled:opacity-50 dark:hover:text-rose-400"
            >
              <Trash2 class="h-3.5 w-3.5" />
            </button>
          {/if}
        </div>

        <!-- Mobile Touch Action Menu -->
        <div class="relative sm:hidden" data-list-menu-id={item.gatewayItemId}>
          <button
            type="button"
            disabled={busy}
            aria-haspopup="menu"
            aria-expanded={menuOpen}
            aria-label={i18n.t('ps.moreActions')}
            onclick={() => (openMenuId = menuOpen ? null : item.gatewayItemId)}
            class="ps-focus flex h-8 w-8 cursor-pointer items-center justify-center rounded-lg text-[var(--ps-text-secondary)] transition-colors hover:bg-[var(--ps-surface-hover)] hover:text-[var(--ps-text-primary)] disabled:opacity-50"
          >
            {#if busy}
              <Loader2 class="h-4 w-4 animate-spin" />
            {:else}
              <MoreHorizontal class="h-4 w-4" />
            {/if}
          </button>

          {#if menuOpen}
            <div
              role="menu"
              class="ps-glass-menu absolute top-9 right-0 z-30 min-w-[168px] rounded-xl p-1"
            >
              <button
                type="button"
                role="menuitem"
                disabled={busy}
                onclick={() => handleMenuFavorite(item)}
                class="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-[var(--ps-text-primary)] transition-colors hover:bg-[var(--ps-surface-subtle)]"
              >
                <Heart
                  class="h-3.5 w-3.5 shrink-0 {item.isFavorite
                    ? 'fill-rose-500 text-rose-500'
                    : 'text-[var(--ps-text-secondary)]'}"
                />
                <span class="truncate">
                  {item.isFavorite
                    ? i18n.t('watch.actionUnfavorite')
                    : i18n.t('watch.actionFavorite')}
                </span>
              </button>

              <button
                type="button"
                role="menuitem"
                disabled={busy}
                onclick={() => handleMenuPlayed(item)}
                class="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-[var(--ps-text-primary)] transition-colors hover:bg-[var(--ps-surface-subtle)]"
              >
                <Check
                  class="h-3.5 w-3.5 shrink-0 {item.played
                    ? 'text-emerald-500'
                    : 'text-[var(--ps-text-secondary)]'}"
                />
                <span class="truncate">
                  {item.played
                    ? i18n.t('watch.actionMarkUnplayed')
                    : i18n.t('watch.actionMarkPlayed')}
                </span>
              </button>

              {#if canDelete}
                <div class="my-1 h-px bg-[var(--ps-border)]"></div>
                <button
                  type="button"
                  role="menuitem"
                  disabled={busy}
                  onclick={() => handleMenuDelete(item)}
                  class="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-rose-600 transition-colors hover:bg-rose-500/10 dark:text-rose-400"
                >
                  <Trash2 class="h-3.5 w-3.5 shrink-0" />
                  <span class="truncate">{i18n.t('watch.actionDelete')}</span>
                </button>
              {/if}
            </div>
          {/if}
        </div>
      </div>
    </div>
  {/each}
</div>

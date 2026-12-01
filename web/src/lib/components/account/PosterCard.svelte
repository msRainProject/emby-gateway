<script lang="ts">
  import { Check, Film, Heart, Loader2, MoreHorizontal, Trash2, Tv } from 'lucide-svelte';
  import { formatDateTime, formatRelativeTime, formatTicks } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import {
    fetchCachedMediaImage,
    getMediaDisplayTitle,
    getMediaEpisodeSubtitle,
    getMediaProgressPct,
    getMediaTypeLabel,
    isEpisodeItem,
    isSeriesItem
  } from '$lib/media';
  import type { MediaWatchItem } from '$lib/types';

  let {
    item,
    mode,
    userId = '',
    busy = false,
    preferFavoriteTime = false,
    hideDelete = false,
    onTogglePlayed,
    onToggleFavorite,
    onRequestDelete
  }: {
    item: MediaWatchItem;
    mode: 'account' | 'admin';
    userId?: string;
    busy?: boolean;
    preferFavoriteTime?: boolean;
    hideDelete?: boolean;
    onTogglePlayed: (item: MediaWatchItem) => void;
    onToggleFavorite: (item: MediaWatchItem) => void;
    onRequestDelete?: (item: MediaWatchItem) => void;
  } = $props();

  let posterUrl = $state<string | null>(null);
  let posterLoading = $state(false);
  let posterFailed = $state(false);
  let menuOpen = $state(false);
  let menuWrapEl = $state<HTMLDivElement | null>(null);
  let triggerEl = $state<HTMLButtonElement | null>(null);

  $effect(() => {
    const id = item.gatewayItemId;
    const m = mode;
    const uid = userId;
    const hasPoster = item.hasPoster;

    posterFailed = false;
    if (!id || !hasPoster || (m === 'admin' && !uid)) {
      posterUrl = null;
      posterLoading = false;
      return;
    }

    let active = true;
    posterLoading = true;

    void fetchCachedMediaImage(m, id, 'poster', uid, 400).then((url) => {
      if (!active) return;
      posterLoading = false;
      if (url) {
        posterUrl = url;
      } else {
        posterUrl = null;
        posterFailed = true;
      }
    });

    return () => {
      active = false;
    };
  });

  $effect(() => {
    if (!menuOpen || typeof document === 'undefined') return;

    const handlePointerDown = (event: PointerEvent) => {
      const target = event.target as Node | null;
      if (menuWrapEl && target && !menuWrapEl.contains(target)) {
        menuOpen = false;
      }
    };

    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.preventDefault();
        menuOpen = false;
        triggerEl?.focus();
      }
    };

    document.addEventListener('pointerdown', handlePointerDown);
    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('pointerdown', handlePointerDown);
      document.removeEventListener('keydown', handleKeyDown);
    };
  });

  const isEpisode = $derived(isEpisodeItem(item));
  const isSeries = $derived(isSeriesItem(item));
  const displayTitle = $derived(getMediaDisplayTitle(item));
  const titleInitial = $derived.by(() => {
    const first = Array.from(displayTitle.trim())[0] ?? '';
    return first ? first.toUpperCase() : '';
  });
  const typeLabel = $derived(getMediaTypeLabel(item.mediaType));
  const episodeSubtitle = $derived(getMediaEpisodeSubtitle(item));

  const metaLine = $derived.by(() => {
    if (isEpisode && episodeSubtitle) {
      return episodeSubtitle;
    }
    const parts: string[] = [];
    if (item.year && item.year > 0) parts.push(String(item.year));
    if (typeLabel) parts.push(typeLabel);
    return parts.join(' · ');
  });

  const progressPct = $derived(getMediaProgressPct(item));
  const showProgressBar = $derived(!item.played && item.positionTicks > 0);
  const progressBarWidth = $derived(
    showProgressBar ? Math.max(progressPct > 0 ? progressPct : 4, 4) : 0
  );

  const statusText = $derived.by(() => {
    if (item.played) {
      const base = i18n.t('watch.badgePlayed');
      return item.playCount > 1 ? `${base} ×${item.playCount}` : base;
    }
    if (item.positionTicks > 0) {
      if (item.runtimeTicks > 0 || item.playedPercentage > 0) {
        return `${progressPct}%`;
      }
      return formatTicks(item.positionTicks);
    }
    if (preferFavoriteTime && !metaLine && typeLabel) {
      return typeLabel;
    }
    return '';
  });

  const displayIso = $derived(
    preferFavoriteTime
      ? item.favoritedAt || item.lastPlayedAt
      : item.lastPlayedAt || item.favoritedAt
  );

  const canDelete = $derived(!hideDelete && item.hasHistory && Boolean(onRequestDelete));

  function handleFavoriteClick() {
    menuOpen = false;
    onToggleFavorite(item);
  }

  function handlePlayedClick() {
    menuOpen = false;
    onTogglePlayed(item);
  }

  function handleDeleteClick() {
    menuOpen = false;
    onRequestDelete?.(item);
  }
</script>

<article class="group relative flex flex-col {menuOpen ? 'z-30' : ''}">
  <!-- Poster Container (outer relative keeps popover unclipped while inner frame clips artwork) -->
  <div class="relative">
    <div
      class="ps-poster-frame relative aspect-[2/3] w-full overflow-hidden rounded-[12px] bg-[var(--ps-surface-subtle)]"
    >
      {#if posterUrl && !posterFailed}
        <img
          src={posterUrl}
          alt={displayTitle}
          loading="lazy"
          decoding="async"
          onerror={() => {
            posterFailed = true;
          }}
          class="h-full w-full object-cover transition-transform duration-300 ease-out group-hover:scale-[1.025]"
        />
      {:else if posterLoading}
        <div class="ps-skeleton h-full w-full"></div>
      {:else}
        <div
          class="flex h-full w-full flex-col items-center justify-center px-4 text-center select-none"
        >
          {#if titleInitial}
            <span
              class="text-[34px] leading-none font-semibold tracking-tight text-[var(--ps-text-tertiary)]/55"
              aria-hidden="true"
            >
              {titleInitial}
            </span>
          {/if}
          <div class="mt-2.5 flex items-center justify-center text-[var(--ps-text-tertiary)]">
            {#if isEpisode || isSeries}
              <Tv class="h-4 w-4" strokeWidth={1.75} />
            {:else}
              <Film class="h-4 w-4" strokeWidth={1.75} />
            {/if}
          </div>
          <span class="mt-1.5 text-[10.5px] font-medium text-[var(--ps-text-tertiary)]">
            {i18n.t('ps.noArtwork')}
          </span>
        </div>
      {/if}

      <!-- Subtle inner ring for poster edge definition -->
      <div
        class="pointer-events-none absolute inset-0 rounded-[12px] ring-1 ring-inset ring-black/[0.06] dark:ring-white/[0.08]"
      ></div>

      <!-- Restrained top-left status markers -->
      {#if item.played || item.isFavorite}
        <div class="pointer-events-none absolute top-2 left-2 flex items-center gap-1">
          {#if item.played}
            <span
              class="flex h-5 w-5 items-center justify-center rounded-full bg-black/55 text-emerald-400 backdrop-blur-md"
              title={i18n.t('watch.badgePlayed')}
            >
              <Check class="h-3 w-3" strokeWidth={2.75} />
            </span>
          {/if}
          {#if item.isFavorite}
            <span
              class="flex h-5 w-5 items-center justify-center rounded-full bg-black/55 text-rose-400 backdrop-blur-md"
              title={i18n.t('watch.tabFavorites')}
            >
              <Heart class="h-2.5 w-2.5 fill-current" />
            </span>
          {/if}
        </div>
      {/if}

      <!-- Minimal bottom playback progress bar -->
      {#if showProgressBar}
        <div class="pointer-events-none absolute inset-x-0 bottom-0 h-[3px] bg-black/45">
          <div
            class="h-full bg-white/95 transition-[width] duration-300"
            style="width: {progressBarWidth}%"
          ></div>
        </div>
      {/if}
    </div>

    <!-- Action Menu Trigger & Liquid Glass Popover (mobile always visible, desktop hover/focus) -->
    <div bind:this={menuWrapEl} class="absolute top-2 right-2 z-20">
      <button
        bind:this={triggerEl}
        type="button"
        disabled={busy}
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        aria-label={i18n.t('ps.moreActions')}
        title={i18n.t('ps.moreActions')}
        onclick={() => (menuOpen = !menuOpen)}
        class="ps-focus flex h-7 w-7 cursor-pointer items-center justify-center rounded-full bg-black/50 text-white backdrop-blur-md transition-opacity duration-150 hover:bg-black/68 disabled:cursor-not-allowed disabled:opacity-60 [@media(hover:none)]:opacity-100 {menuOpen ||
        busy
          ? 'opacity-100'
          : 'opacity-100 sm:opacity-0 sm:group-hover:opacity-100 sm:group-focus-within:opacity-100 sm:focus-visible:opacity-100'}"
      >
        {#if busy}
          <Loader2 class="h-3.5 w-3.5 animate-spin" />
        {:else}
          <MoreHorizontal class="h-4 w-4" />
        {/if}
      </button>

      {#if menuOpen}
        <div
          role="menu"
          class="ps-glass-menu absolute top-8.5 right-0 z-30 min-w-[168px] rounded-xl p-1"
        >
          <button
            type="button"
            role="menuitem"
            disabled={busy}
            onclick={handleFavoriteClick}
            class="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-[var(--ps-text-primary)] transition-colors hover:bg-[var(--ps-surface-subtle)] disabled:opacity-50"
          >
            <Heart
              class="h-3.5 w-3.5 shrink-0 {item.isFavorite
                ? 'fill-rose-500 text-rose-500'
                : 'text-[var(--ps-text-secondary)]'}"
            />
            <span class="truncate">
              {item.isFavorite ? i18n.t('watch.actionUnfavorite') : i18n.t('watch.actionFavorite')}
            </span>
          </button>

          <button
            type="button"
            role="menuitem"
            disabled={busy}
            onclick={handlePlayedClick}
            class="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-[var(--ps-text-primary)] transition-colors hover:bg-[var(--ps-surface-subtle)] disabled:opacity-50"
          >
            <Check
              class="h-3.5 w-3.5 shrink-0 {item.played
                ? 'text-emerald-500'
                : 'text-[var(--ps-text-secondary)]'}"
            />
            <span class="truncate">
              {item.played ? i18n.t('watch.actionMarkUnplayed') : i18n.t('watch.actionMarkPlayed')}
            </span>
          </button>

          {#if canDelete}
            <div class="my-1 h-px bg-[var(--ps-border)]"></div>
            <button
              type="button"
              role="menuitem"
              disabled={busy}
              onclick={handleDeleteClick}
              class="flex w-full cursor-pointer items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-rose-600 transition-colors hover:bg-rose-500/10 disabled:opacity-50 dark:text-rose-400"
            >
              <Trash2 class="h-3.5 w-3.5 shrink-0" />
              <span class="truncate">{i18n.t('watch.actionDelete')}</span>
            </button>
          {/if}
        </div>
      {/if}
    </div>
  </div>

  <!-- Clean Typography Below Poster (Zero Card Box) -->
  <h3
    class="mt-2.5 line-clamp-2 text-[13.5px] leading-[1.35] font-medium tracking-[-0.01em] text-[var(--ps-text-primary)]"
    title={displayTitle}
  >
    {displayTitle}
  </h3>

  {#if metaLine}
    <p class="mt-1 truncate text-[12px] text-[var(--ps-text-secondary)]" title={metaLine}>
      {metaLine}
    </p>
  {/if}

  {#if statusText || displayIso}
    <div
      class="tnum mt-1 flex items-center justify-between gap-2 text-[11.5px] text-[var(--ps-text-secondary)]"
    >
      <span
        class="min-w-0 truncate {item.played
          ? 'font-medium text-emerald-600 dark:text-emerald-400'
          : ''}"
      >
        {statusText}
      </span>
      {#if displayIso}
        <time
          class="shrink-0 text-[var(--ps-text-tertiary)]"
          datetime={displayIso}
          title={formatDateTime(displayIso)}
        >
          {formatRelativeTime(displayIso)}
        </time>
      {/if}
    </div>
  {/if}

  {#if item.upstreamName}
    <p
      class="mt-0.5 truncate text-[11px] text-[var(--ps-text-tertiary)]"
      title={item.upstreamName}
    >
      {i18n.t('ps.sourceMuted', { name: item.upstreamName })}
    </p>
  {/if}
</article>

<script lang="ts">
  import { Check, Film, Heart, Loader2, MoreHorizontal, Trash2, Tv } from 'lucide-svelte';
  import { formatTicks } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import {
    fetchCachedMediaImage,
    formatRemainingTime,
    getMediaDisplayTitle,
    getMediaEpisodeSubtitle,
    getMediaProgressPct,
    getMediaRemainingTicks,
    isEpisodeItem,
    isSeriesItem
  } from '$lib/media';
  import type { MediaWatchItem } from '$lib/types';

  let {
    item,
    busy = false,
    onTogglePlayed,
    onToggleFavorite,
    onRequestDelete
  }: {
    item: MediaWatchItem;
    busy?: boolean;
    onTogglePlayed: (item: MediaWatchItem) => void;
    onToggleFavorite: (item: MediaWatchItem) => void;
    onRequestDelete: (item: MediaWatchItem) => void;
  } = $props();

  let imageSrc = $state<string | null>(null);
  let imageKind = $state<'backdrop' | 'poster' | 'none'>('none');
  let imageLoading = $state(true);
  let menuOpen = $state(false);
  let menuContainerEl = $state<HTMLDivElement | null>(null);

  $effect(() => {
    const id = item.gatewayItemId;
    const hasPoster = item.hasPoster;
    let active = true;

    imageSrc = null;
    imageKind = 'none';

    if (!id) {
      imageLoading = false;
      return;
    }

    imageLoading = true;

    void (async () => {
      const backdrop = await fetchCachedMediaImage('account', id, 'backdrop', '', 720);
      if (!active) return;

      if (backdrop) {
        imageSrc = backdrop;
        imageKind = 'backdrop';
        imageLoading = false;
        return;
      }

      if (hasPoster) {
        const poster = await fetchCachedMediaImage('account', id, 'poster', '', 480);
        if (!active) return;

        if (poster) {
          imageSrc = poster;
          imageKind = 'poster';
          imageLoading = false;
          return;
        }
      }

      if (active) {
        imageSrc = null;
        imageKind = 'none';
        imageLoading = false;
      }
    })();

    return () => {
      active = false;
    };
  });

  async function handleImageError() {
    const failedId = item.gatewayItemId;
    if (imageKind === 'backdrop' && item.hasPoster) {
      const poster = await fetchCachedMediaImage('account', failedId, 'poster', '', 480);
      if (item.gatewayItemId !== failedId) return;
      if (poster) {
        imageSrc = poster;
        imageKind = 'poster';
        return;
      }
    }
    if (item.gatewayItemId !== failedId) return;
    imageSrc = null;
    imageKind = 'none';
  }

  function handleWindowClick(event: MouseEvent) {
    if (!menuOpen) return;
    if (menuContainerEl && !menuContainerEl.contains(event.target as Node)) {
      menuOpen = false;
    }
  }

  function handleWindowKeydown(event: KeyboardEvent) {
    if (menuOpen && event.key === 'Escape') {
      menuOpen = false;
    }
  }

  function triggerFavorite() {
    menuOpen = false;
    onToggleFavorite(item);
  }

  function triggerPlayed() {
    menuOpen = false;
    onTogglePlayed(item);
  }

  function triggerDelete() {
    menuOpen = false;
    onRequestDelete(item);
  }

  const displayTitle = $derived(getMediaDisplayTitle(item));
  const isEpisode = $derived(isEpisodeItem(item));
  const isSeries = $derived(isSeriesItem(item));
  const progressPct = $derived(getMediaProgressPct(item));
  const remainingTicks = $derived(getMediaRemainingTicks(item));

  const subtitleText = $derived.by(() => {
    if (isEpisode) {
      return getMediaEpisodeSubtitle(item);
    }
    return item.year ? String(item.year) : '';
  });

  const timeLabel = $derived.by(() => {
    const remaining = formatRemainingTime(remainingTicks);
    if (remaining) return remaining;
    if (progressPct > 0) return i18n.t('ps.progressPct', { pct: progressPct });
    if (item.positionTicks > 0) return formatTicks(item.positionTicks);
    return '';
  });

  const hasArtwork = $derived(imageSrc !== null && imageKind !== 'none');
</script>

<svelte:window onclick={handleWindowClick} onkeydown={handleWindowKeydown} />

<article class="group flex flex-col">
  <!-- 16:9 Widescreen Media Frame -->
  <div class="relative">
    <div
      class="ps-poster-frame relative aspect-video w-full overflow-hidden rounded-[var(--ps-radius-md)] bg-[var(--ps-surface-subtle)]"
    >
      {#if imageLoading}
        <div class="ps-skeleton h-full w-full" aria-hidden="true"></div>
      {:else if imageSrc && imageKind === 'backdrop'}
        <img
          src={imageSrc}
          alt={displayTitle}
          loading="lazy"
          onerror={handleImageError}
          class="h-full w-full object-cover transition-transform duration-500 ease-out group-hover:scale-[1.025]"
        />
        <div
          class="pointer-events-none absolute inset-x-0 bottom-0 h-14 bg-gradient-to-t from-black/65 via-black/20 to-transparent"
          aria-hidden="true"
        ></div>
      {:else if imageSrc && imageKind === 'poster'}
        <!-- Blurred ambient backdrop from the real poster so 2:3 art sits naturally in 16:9 -->
        <img
          src={imageSrc}
          alt=""
          aria-hidden="true"
          class="pointer-events-none absolute inset-0 h-full w-full scale-110 object-cover opacity-45 blur-xl saturate-125"
        />
        <div
          class="pointer-events-none absolute inset-0 bg-black/35 dark:bg-black/45"
          aria-hidden="true"
        ></div>
        <div class="relative z-10 flex h-full w-full items-center justify-center">
          <img
            src={imageSrc}
            alt={displayTitle}
            loading="lazy"
            onerror={handleImageError}
            class="aspect-[2/3] h-[88%] rounded-md object-cover shadow-lg ring-1 ring-white/15 transition-transform duration-500 ease-out group-hover:scale-[1.03]"
          />
        </div>
        <div
          class="pointer-events-none absolute inset-x-0 bottom-0 z-10 h-10 bg-gradient-to-t from-black/55 to-transparent"
          aria-hidden="true"
        ></div>
      {:else}
        <div
          class="flex h-full w-full flex-col items-center justify-center gap-1.5 text-[var(--ps-text-tertiary)]"
        >
          {#if isEpisode || isSeries}
            <Tv class="h-6 w-6 stroke-[1.6]" />
          {:else}
            <Film class="h-6 w-6 stroke-[1.6]" />
          {/if}
          <span class="text-[11px] font-medium">{i18n.t('ps.noArtwork')}</span>
        </div>
      {/if}

      <!-- Subtle favorite indicator -->
      {#if item.isFavorite}
        <span
          class="pointer-events-none absolute top-2.5 left-2.5 z-20 flex h-6 w-6 items-center justify-center rounded-full bg-black/45 text-rose-400 backdrop-blur-md"
          title={i18n.t('watch.tabFavorites')}
        >
          <Heart class="h-3 w-3 fill-current" />
        </span>
      {/if}

      <!-- Thin bottom playback progress track -->
      {#if progressPct > 0 || item.positionTicks > 0}
        <div
          class="pointer-events-none absolute inset-x-3 bottom-2.5 z-20 h-[3px] overflow-hidden rounded-full {hasArtwork
            ? 'bg-white/25'
            : 'bg-black/12 dark:bg-white/20'}"
          role="progressbar"
          aria-valuenow={progressPct}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-label={i18n.t('ps.progressPct', { pct: progressPct })}
        >
          <div
            class="h-full rounded-full transition-all duration-300 {hasArtwork
              ? 'bg-white/95'
              : 'bg-[var(--ps-text-primary)]/80'}"
            style="width: {Math.max(progressPct, item.positionTicks > 0 ? 3 : 0)}%"
          ></div>
        </div>
      {/if}

      <!-- Subtle hairline inset edge -->
      <div
        class="pointer-events-none absolute inset-0 z-20 rounded-[var(--ps-radius-md)] ring-1 ring-inset ring-black/[0.06] dark:ring-white/[0.08]"
        aria-hidden="true"
      ></div>
    </div>

    <!-- Top-right action menu trigger & glass popover (outside overflow-hidden so menu never clips) -->
    <div bind:this={menuContainerEl} class="absolute top-2.5 right-2.5 z-30">
      <button
        type="button"
        disabled={busy}
        aria-haspopup="menu"
        aria-expanded={menuOpen}
        aria-label={i18n.t('ps.moreActions')}
        title={i18n.t('ps.moreActions')}
        onclick={(event) => {
          event.stopPropagation();
          menuOpen = !menuOpen;
        }}
        class="ps-focus flex h-7 w-7 items-center justify-center rounded-full bg-black/50 text-white/95 backdrop-blur-md transition-all duration-150 hover:bg-black/70 disabled:cursor-not-allowed disabled:opacity-60 {menuOpen ||
        busy
          ? 'opacity-100'
          : 'opacity-100 sm:opacity-0 sm:group-hover:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100'}"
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
          class="ps-glass-menu absolute top-9 right-0 z-40 min-w-[184px] rounded-xl p-1 text-[13px]"
        >
          <button
            type="button"
            role="menuitem"
            disabled={busy}
            onclick={triggerFavorite}
            class="flex w-full items-center gap-2.5 rounded-lg px-2.5 py-2 text-left font-medium text-[var(--ps-text-primary)] transition-colors hover:bg-black/[0.05] disabled:opacity-50 dark:hover:bg-white/[0.08]"
          >
            <Heart
              class="h-3.5 w-3.5 shrink-0 {item.isFavorite
                ? 'fill-current text-rose-500 dark:text-rose-400'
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
            onclick={triggerPlayed}
            class="flex w-full items-center gap-2.5 rounded-lg px-2.5 py-2 text-left font-medium text-[var(--ps-text-primary)] transition-colors hover:bg-black/[0.05] disabled:opacity-50 dark:hover:bg-white/[0.08]"
          >
            <Check class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-secondary)]" />
            <span class="truncate">
              {item.played ? i18n.t('watch.actionMarkUnplayed') : i18n.t('watch.actionMarkPlayed')}
            </span>
          </button>

          {#if item.hasHistory}
            <div class="my-1 h-px bg-[var(--ps-border)]" role="separator"></div>
            <button
              type="button"
              role="menuitem"
              disabled={busy}
              onclick={triggerDelete}
              class="flex w-full items-center gap-2.5 rounded-lg px-2.5 py-2 text-left font-medium text-rose-600 transition-colors hover:bg-rose-500/10 disabled:opacity-50 dark:text-rose-400 dark:hover:bg-rose-500/15"
            >
              <Trash2 class="h-3.5 w-3.5 shrink-0" />
              <span class="truncate">{i18n.t('watch.actionDelete')}</span>
            </button>
          {/if}
        </div>
      {/if}
    </div>
  </div>

  <!-- Minimalist Metadata Below Artwork -->
  <div class="mt-2.5 min-w-0 px-0.5">
    <h3
      class="truncate text-[14px] leading-snug font-medium text-[var(--ps-text-primary)]"
      title={displayTitle}
    >
      {displayTitle}
    </h3>

    {#if subtitleText || timeLabel}
      <div
        class="mt-0.5 flex items-center justify-between gap-2 text-[12px] leading-snug text-[var(--ps-text-secondary)]"
      >
        {#if subtitleText}
          <span class="min-w-0 truncate" title={subtitleText}>{subtitleText}</span>
        {/if}
        {#if timeLabel}
          <span
            class="tnum shrink-0 {subtitleText
              ? 'text-[var(--ps-text-tertiary)]'
              : 'text-[var(--ps-text-secondary)]'}"
          >
            {timeLabel}
          </span>
        {/if}
      </div>
    {/if}
  </div>
</article>

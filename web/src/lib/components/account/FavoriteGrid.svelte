<script lang="ts">
  import { untrack } from 'svelte';
  import { ChevronDown, LayoutGrid, List, Loader2, RefreshCw, Search, X } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import AccountHeader from './AccountHeader.svelte';
  import MediaSkeleton from './MediaSkeleton.svelte';
  import WatchHistoryGrid from './WatchHistoryGrid.svelte';
  import WatchHistoryList from './WatchHistoryList.svelte';
  import { api } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { sortMediaItems, toMediaWatchItem } from '$lib/media';
  import { accountStore } from '$lib/stores/account.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    MediaWatchItem,
    UserStateSummary,
    WatchHistoryItemView,
    WatchMediaSort,
    WatchViewMode
  } from '$lib/types';

  const PAGE_SIZE = 48;
  const VIEW_STORAGE_KEY = 'relay_watch_view';

  function readStoredViewMode(): WatchViewMode {
    if (typeof window === 'undefined') return 'grid';
    try {
      const stored = window.localStorage.getItem(VIEW_STORAGE_KEY);
      return stored === 'list' ? 'list' : 'grid';
    } catch {
      return 'grid';
    }
  }

  let searchQuery = $state('');
  let appliedQuery = $state('');
  let sort = $state<WatchMediaSort>('recent');
  let viewMode = $state<WatchViewMode>(readStoredViewMode());

  let loading = $state(true);
  let loadingMore = $state(false);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let rawItems = $state<WatchHistoryItemView[]>([]);
  let total = $state(0);
  let summary = $state<UserStateSummary>({
    history_count: 0,
    played_count: 0,
    resume_count: 0,
    favorites_count: 0,
    last_played_at: null
  });
  let busyItemId = $state<string | null>(null);

  const mediaItems = $derived(rawItems.map((raw) => toMediaWatchItem(raw, 'account')));
  const sortedItems = $derived(sortMediaItems(mediaItems, sort, true));

  const sortOptions = $derived<{ value: WatchMediaSort; label: string }[]>([
    { value: 'recent', label: i18n.t('ps.sortRecentFav') },
    { value: 'title', label: i18n.t('ps.sortTitle') },
    { value: 'year', label: i18n.t('ps.sortYear') }
  ]);

  let searchTimer: ReturnType<typeof setTimeout> | null = null;
  let requestSeq = 0;
  let hasItemsLoaded = false;

  $effect(() => {
    return () => {
      if (searchTimer) clearTimeout(searchTimer);
    };
  });

  async function fetchFavorites(opts: {
    reqQuery?: string;
    append?: boolean;
    silent?: boolean;
  } = {}) {
    const reqQuery = opts.reqQuery ?? appliedQuery;
    const append = opts.append ?? false;
    const silent = opts.silent ?? false;

    const seq = ++requestSeq;
    const offset = append ? rawItems.length : 0;

    if (append) {
      loadingMore = true;
    } else if (silent) {
      refreshing = true;
    } else {
      loading = true;
      rawItems = [];
      hasItemsLoaded = false;
    }
    errorMsg = null;

    try {
      const res = await api.getAccountWatchHistory({
        tab: 'favorites',
        limit: PAGE_SIZE,
        offset,
        q: reqQuery.trim() || undefined
      });

      if (seq !== requestSeq) return;

      summary = res.summary;
      accountStore.updateWatchSummary(res.summary);
      total = res.total;

      if (append) {
        const seen = new Set(rawItems.map((x) => x.gateway_item_id));
        const next = [...rawItems];
        for (const it of res.items ?? []) {
          if (!seen.has(it.gateway_item_id)) {
            next.push(it);
          }
        }
        rawItems = next;
      } else {
        rawItems = res.items ?? [];
      }
      hasItemsLoaded = rawItems.length > 0;
    } catch (err) {
      if (seq !== requestSeq) return;
      errorMsg = err instanceof Error ? err.message : i18n.t('watch.errorFallback');
    } finally {
      if (seq === requestSeq) {
        loading = false;
        loadingMore = false;
        refreshing = false;
      }
    }
  }

  $effect(() => {
    const currentQuery = appliedQuery;
    untrack(() => {
      void fetchFavorites({
        reqQuery: currentQuery,
        append: false,
        silent: hasItemsLoaded
      });
    });
  });

  function handleSearchInput(value: string) {
    searchQuery = value;
    if (searchTimer) clearTimeout(searchTimer);
    if (value.trim() === '') {
      appliedQuery = '';
      return;
    }
    searchTimer = setTimeout(() => {
      appliedQuery = value.trim();
    }, 220);
  }

  function handleClearSearch() {
    if (searchTimer) clearTimeout(searchTimer);
    searchQuery = '';
    appliedQuery = '';
  }

  function handleViewModeChange(next: WatchViewMode) {
    viewMode = next;
    if (typeof window !== 'undefined') {
      try {
        window.localStorage.setItem(VIEW_STORAGE_KEY, next);
      } catch {
        // Ignore storage errors in restricted environments
      }
    }
  }

  async function handleToggleFavorite(item: MediaWatchItem) {
    busyItemId = item.gatewayItemId;
    const nextFav = !item.isFavorite;
    try {
      await api.setAccountWatchFavorite(item.gatewayItemId, nextFav);
      toast.success(
        nextFav ? i18n.t('watch.toastFavorited') : i18n.t('watch.toastUnfavorited')
      );
      await fetchFavorites({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

  async function handleTogglePlayed(item: MediaWatchItem) {
    busyItemId = item.gatewayItemId;
    const nextPlayed = !item.played;
    try {
      await api.setAccountWatchPlayed(item.gatewayItemId, nextPlayed);
      toast.success(nextPlayed ? i18n.t('watch.toastPlayed') : i18n.t('watch.toastUnplayed'));
      await fetchFavorites({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }
</script>

<div class="space-y-6">
  <AccountHeader
    title={i18n.t('ps.favoritesTitle')}
    subtitle={i18n.t('ps.favoritesCount', { count: summary.favorites_count })}
  />

  <!-- Clean Single-Row Favorites Toolbar -->
  <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
    <!-- Search Input -->
    <div class="relative min-w-0 flex-1 sm:max-w-xs">
      <Search
        class="pointer-events-none absolute top-1/2 left-3 h-3.5 w-3.5 -translate-y-1/2 text-[var(--ps-text-tertiary)]"
      />
      <input
        type="text"
        value={searchQuery}
        placeholder={i18n.t('watch.searchPlaceholder')}
        aria-label={i18n.t('watch.searchPlaceholder')}
        oninput={(e) => handleSearchInput((e.currentTarget as HTMLInputElement).value)}
        class="ps-input h-9 pl-8.5 text-[13px] {searchQuery ? 'pr-8' : 'pr-3'}"
      />
      {#if searchQuery}
        <button
          type="button"
          onclick={handleClearSearch}
          aria-label={i18n.t('ps.clearSearch')}
          title={i18n.t('ps.clearSearch')}
          class="ps-focus absolute top-1/2 right-1.5 flex h-6 w-6 -translate-y-1/2 cursor-pointer items-center justify-center rounded-md text-[var(--ps-text-tertiary)] transition-colors hover:bg-[var(--ps-surface-subtle)] hover:text-[var(--ps-text-primary)]"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      {/if}
    </div>

    <!-- Right Controls: Sort, View Toggle, Refresh -->
    <div class="flex items-center gap-2">
      <div class="relative shrink-0">
        <select
          value={sort}
          aria-label={i18n.t('ps.sortLabel')}
          onchange={(e) => (sort = (e.currentTarget as HTMLSelectElement).value as WatchMediaSort)}
          class="ps-focus h-9 cursor-pointer appearance-none rounded-[10px] border border-[var(--ps-border)] bg-[var(--ps-surface)] pr-8 pl-3 text-[12.5px] font-medium text-[var(--ps-text-primary)] transition-colors hover:border-[var(--ps-border-strong)]"
        >
          {#each sortOptions as opt (opt.value)}
            <option
              value={opt.value}
              class="bg-[var(--ps-surface)] text-[var(--ps-text-primary)]"
            >
              {opt.label}
            </option>
          {/each}
        </select>
        <ChevronDown
          class="pointer-events-none absolute top-1/2 right-2.5 h-3.5 w-3.5 -translate-y-1/2 text-[var(--ps-text-tertiary)]"
        />
      </div>

      <div
        class="ps-glass-floating inline-flex h-9 shrink-0 items-center gap-0.5 rounded-[10px] p-1"
        role="group"
        aria-label={i18n.t('ps.viewGrid')}
      >
        <button
          type="button"
          aria-pressed={viewMode === 'grid'}
          aria-label={i18n.t('ps.viewGrid')}
          title={i18n.t('ps.viewGrid')}
          onclick={() => handleViewModeChange('grid')}
          class="ps-focus flex h-7 w-7 cursor-pointer items-center justify-center rounded-[7px] transition-all {viewMode ===
          'grid'
            ? 'bg-white text-[var(--ps-text-primary)] shadow-xs dark:bg-white/[0.12]'
            : 'text-[var(--ps-text-secondary)] hover:text-[var(--ps-text-primary)]'}"
        >
          <LayoutGrid class="h-3.5 w-3.5" />
        </button>
        <button
          type="button"
          aria-pressed={viewMode === 'list'}
          aria-label={i18n.t('ps.viewList')}
          title={i18n.t('ps.viewList')}
          onclick={() => handleViewModeChange('list')}
          class="ps-focus flex h-7 w-7 cursor-pointer items-center justify-center rounded-[7px] transition-all {viewMode ===
          'list'
            ? 'bg-white text-[var(--ps-text-primary)] shadow-xs dark:bg-white/[0.12]'
            : 'text-[var(--ps-text-secondary)] hover:text-[var(--ps-text-primary)]'}"
        >
          <List class="h-3.5 w-3.5" />
        </button>
      </div>

      <button
        type="button"
        disabled={refreshing}
        onclick={() => fetchFavorites({ append: false, silent: hasItemsLoaded })}
        aria-label={i18n.t('common.refresh')}
        title={i18n.t('common.refresh')}
        class="ps-btn-secondary ps-focus h-9 w-9 shrink-0 !p-0"
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
      </button>
    </div>
  </div>

  <!-- Body -->
  {#if loading && rawItems.length === 0}
    <MediaSkeleton variant={viewMode === 'list' ? 'list' : 'poster-grid'} count={12} />
  {:else if errorMsg && rawItems.length === 0}
    <StatePanel
      state="error"
      title={i18n.t('watch.errorTitle')}
      description={errorMsg}
      onRetry={() => fetchFavorites({ append: false, silent: false })}
    />
  {:else if sortedItems.length === 0 && searchQuery.trim() !== ''}
    <StatePanel
      state="empty"
      title={i18n.t('ps.noSearchResultsTitle')}
      description={i18n.t('ps.noSearchResultsDesc')}
    >
      {#snippet action()}
        <button type="button" class="ps-btn-secondary" onclick={handleClearSearch}>
          {i18n.t('ps.clearSearch')}
        </button>
      {/snippet}
    </StatePanel>
  {:else if sortedItems.length === 0}
    <StatePanel
      state="empty"
      title={i18n.t('ps.favoritesEmptyTitle')}
      description={i18n.t('ps.favoritesEmptyDesc')}
    />
  {:else}
    {#if viewMode === 'list'}
      <WatchHistoryList
        items={sortedItems}
        mode="account"
        {busyItemId}
        preferFavoriteTime={true}
        hideDelete={true}
        onTogglePlayed={handleTogglePlayed}
        onToggleFavorite={handleToggleFavorite}
      />
    {:else}
      <WatchHistoryGrid
        items={sortedItems}
        mode="account"
        {busyItemId}
        preferFavoriteTime={true}
        hideDelete={true}
        onTogglePlayed={handleTogglePlayed}
        onToggleFavorite={handleToggleFavorite}
      />
    {/if}

    {#if rawItems.length < total}
      <div class="flex justify-center pt-2">
        <button
          type="button"
          class="ps-btn-secondary tnum px-5"
          disabled={loadingMore}
          onclick={() => fetchFavorites({ append: true, silent: true })}
        >
          {#if loadingMore}
            <Loader2 class="h-3.5 w-3.5 animate-spin" />
          {/if}
          <span>{i18n.t('watch.loadMore', { shown: rawItems.length, total })}</span>
        </button>
      </div>
    {/if}
  {/if}
</div>

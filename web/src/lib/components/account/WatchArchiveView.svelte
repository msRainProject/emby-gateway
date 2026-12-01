<script lang="ts">
  import { untrack } from 'svelte';
  import { page } from '$app/stores';
  import { Loader2 } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import AccountHeader from './AccountHeader.svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import MediaSkeleton from './MediaSkeleton.svelte';
  import WatchHistoryTimeline from './WatchHistoryTimeline.svelte';
  import WatchHistoryToolbar from './WatchHistoryToolbar.svelte';
  import { api } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { getMediaDisplayTitle, sortMediaItems, toMediaWatchItem } from '$lib/media';
  import { accountStore } from '$lib/stores/account.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    MediaWatchItem,
    UserStateSummary,
    WatchHistoryItemView,
    WatchHistoryTab,
    WatchMediaSort,
    WatchViewMode
  } from '$lib/types';

  let {
    mode,
    userId = '',
    includeFavoritesTab = false,
    initialTab = 'history',
    compactLayout = false,
    showHeader = false,
    onSummaryChange
  }: {
    mode: 'account' | 'admin';
    userId?: string;
    includeFavoritesTab?: boolean;
    initialTab?: WatchHistoryTab;
    compactLayout?: boolean;
    showHeader?: boolean;
    onSummaryChange?: (summary: UserStateSummary) => void;
  } = $props();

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

  let selectedTab = $state<WatchHistoryTab | null>(null);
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
  let deleteTarget = $state<MediaWatchItem | null>(null);
  let deleting = $state(false);

  const urlTab = $derived.by<WatchHistoryTab | null>(() => {
    if (mode !== 'account' || !showHeader) return null;
    const raw = ($page.url.searchParams.get('tab') ?? '').toLowerCase();
    if (raw === 'history' || raw === 'resume' || raw === 'played') {
      return raw;
    }
    if (raw === 'favorites' && includeFavoritesTab) {
      return raw;
    }
    return null;
  });

  const resolvedInitialTab = $derived<WatchHistoryTab>(
    initialTab !== 'history' ? initialTab : (urlTab ?? initialTab)
  );

  const activeTab = $derived.by<WatchHistoryTab>(() => {
    const candidate = selectedTab ?? resolvedInitialTab;
    if (!includeFavoritesTab && candidate === 'favorites') {
      return 'history';
    }
    return candidate;
  });

  const tabs = $derived.by<{ key: WatchHistoryTab; label: string; count: number }[]>(() => {
    const list: { key: WatchHistoryTab; label: string; count: number }[] = [
      { key: 'history', label: i18n.t('watch.tabHistory'), count: summary.history_count },
      { key: 'resume', label: i18n.t('watch.tabResume'), count: summary.resume_count }
    ];
    if (includeFavoritesTab) {
      list.push({
        key: 'favorites',
        label: i18n.t('watch.tabFavorites'),
        count: summary.favorites_count
      });
    }
    list.push({ key: 'played', label: i18n.t('watch.tabPlayed'), count: summary.played_count });
    return list;
  });

  const preferFavoriteTime = $derived(activeTab === 'favorites');
  const effectiveSort = $derived<WatchMediaSort>(
    activeTab === 'favorites' && sort === 'progress' ? 'recent' : sort
  );
  const mediaItems = $derived(rawItems.map((raw) => toMediaWatchItem(raw, mode, userId)));
  const sortedItems = $derived(sortMediaItems(mediaItems, effectiveSort, preferFavoriteTime));
  const groupByTime = $derived(effectiveSort === 'recent');

  const emptyCopy = $derived.by(() => {
    switch (activeTab) {
      case 'resume':
        return {
          title: i18n.t('watch.emptyResumeTitle'),
          desc: i18n.t('watch.emptyResumeDesc')
        };
      case 'favorites':
        return {
          title: i18n.t('watch.emptyFavoritesTitle'),
          desc: i18n.t('watch.emptyFavoritesDesc')
        };
      case 'played':
        return {
          title: i18n.t('watch.emptyPlayedTitle'),
          desc: i18n.t('watch.emptyPlayedDesc')
        };
      default:
        return {
          title: i18n.t('watch.emptyHistoryTitle'),
          desc: i18n.t('watch.emptyHistoryDesc')
        };
    }
  });

  let prevResolvedInitialTab: WatchHistoryTab | undefined;
  let prevUserId: string | undefined;
  let searchTimer: ReturnType<typeof setTimeout> | null = null;
  let requestSeq = 0;
  let hasItemsLoaded = false;
  let lastFetchedKey = '';
  let lastEmittedSummaryKey = '';
  let lastScope = {
    mode: '' as string,
    userId: '',
    tab: '' as string,
    query: ''
  };

  function summaryFingerprint(s: UserStateSummary): string {
    return `${s.history_count}|${s.played_count}|${s.resume_count}|${s.favorites_count}|${s.last_played_at ?? ''}`;
  }

  $effect(() => {
    return () => {
      if (searchTimer) clearTimeout(searchTimer);
    };
  });

  $effect(() => {
    const nextInit = resolvedInitialTab;
    if (prevResolvedInitialTab !== undefined && prevResolvedInitialTab !== nextInit) {
      selectedTab = null;
    }
    prevResolvedInitialTab = nextInit;
  });

  $effect(() => {
    const uid = userId;
    if (prevUserId !== undefined && prevUserId !== uid) {
      selectedTab = null;
      searchQuery = '';
      appliedQuery = '';
      rawItems = [];
      total = 0;
      hasItemsLoaded = false;
      lastFetchedKey = '';
      lastEmittedSummaryKey = '';
    }
    prevUserId = uid;
  });

  async function fetchList(opts: {
    reqMode?: 'account' | 'admin';
    reqUserId?: string;
    reqTab?: WatchHistoryTab;
    reqQuery?: string;
    append?: boolean;
    silent?: boolean;
  } = {}) {
    const reqMode = opts.reqMode ?? mode;
    const reqUserId = opts.reqUserId ?? userId;
    const reqTab = opts.reqTab ?? activeTab;
    const reqQuery = opts.reqQuery ?? appliedQuery;
    const append = opts.append ?? false;
    const silent = opts.silent ?? false;

    if (reqMode === 'admin' && !reqUserId) {
      rawItems = [];
      total = 0;
      loading = false;
      return;
    }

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
      const params = {
        tab: reqTab,
        limit: PAGE_SIZE,
        offset,
        q: reqQuery.trim() || undefined
      };
      const res =
        reqMode === 'admin'
          ? await api.getUserWatchHistory(reqUserId, params)
          : await api.getAccountWatchHistory(params);

      if (seq !== requestSeq) return;

      summary = res.summary;
      const sumKey = summaryFingerprint(res.summary);
      if (sumKey !== lastEmittedSummaryKey) {
        lastEmittedSummaryKey = sumKey;
        onSummaryChange?.(res.summary);
      }
      if (reqMode === 'account') {
        accountStore.updateWatchSummary(res.summary);
      }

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
    const currentMode = mode;
    const currentUserId = userId;
    const currentTab = activeTab;
    const currentQuery = appliedQuery;

    const scopeKey = `${currentMode}\0${currentUserId}\0${currentTab}\0${currentQuery}`;
    if (scopeKey === lastFetchedKey) return;

    const isSearchOnlyChange =
      lastScope.mode === currentMode &&
      lastScope.userId === currentUserId &&
      lastScope.tab === currentTab &&
      lastScope.query !== currentQuery;

    lastFetchedKey = scopeKey;
    lastScope = {
      mode: currentMode,
      userId: currentUserId,
      tab: currentTab,
      query: currentQuery
    };

    untrack(() => {
      void fetchList({
        reqMode: currentMode,
        reqUserId: currentUserId,
        reqTab: currentTab,
        reqQuery: currentQuery,
        append: false,
        silent: isSearchOnlyChange && hasItemsLoaded
      });
    });
  });

  function handleTabChange(nextTab: WatchHistoryTab) {
    selectedTab = nextTab;
  }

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

  async function handleTogglePlayed(item: MediaWatchItem) {
    busyItemId = item.gatewayItemId;
    const nextPlayed = !item.played;
    try {
      if (mode === 'admin') {
        await api.setUserWatchPlayed(userId, item.gatewayItemId, nextPlayed);
      } else {
        await api.setAccountWatchPlayed(item.gatewayItemId, nextPlayed);
      }
      toast.success(nextPlayed ? i18n.t('watch.toastPlayed') : i18n.t('watch.toastUnplayed'));
      await fetchList({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

  async function handleToggleFavorite(item: MediaWatchItem) {
    busyItemId = item.gatewayItemId;
    const nextFav = !item.isFavorite;
    try {
      if (mode === 'admin') {
        await api.setUserWatchFavorite(userId, item.gatewayItemId, nextFav);
      } else {
        await api.setAccountWatchFavorite(item.gatewayItemId, nextFav);
      }
      toast.success(
        nextFav ? i18n.t('watch.toastFavorited') : i18n.t('watch.toastUnfavorited')
      );
      await fetchList({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

  function handleRequestDelete(item: MediaWatchItem) {
    deleteTarget = item;
  }

  function handleCancelDelete() {
    if (deleting) return;
    deleteTarget = null;
  }

  async function handleConfirmDelete() {
    if (!deleteTarget) return;
    const target = deleteTarget;
    deleting = true;
    busyItemId = target.gatewayItemId;
    try {
      if (mode === 'admin') {
        await api.deleteUserWatchHistory(userId, target.gatewayItemId);
      } else {
        await api.deleteAccountWatchHistory(target.gatewayItemId);
      }
      toast.success(i18n.t('watch.toastDeleted'));
      deleteTarget = null;
      await fetchList({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      deleting = false;
      busyItemId = null;
    }
  }
</script>

<div class={compactLayout ? 'space-y-5' : 'space-y-6'}>
  {#if showHeader}
    <AccountHeader
      title={i18n.t('ps.historyTitle')}
      subtitle={i18n.t('ps.historyStatsSummary', {
        history: summary.history_count,
        resume: summary.resume_count,
        played: summary.played_count
      })}
    />
  {/if}

  <WatchHistoryToolbar
    {tabs}
    {activeTab}
    onTabChange={handleTabChange}
    {searchQuery}
    onSearchInput={handleSearchInput}
    sort={effectiveSort}
    onSortChange={(next) => (sort = next)}
    {viewMode}
    onViewModeChange={handleViewModeChange}
    refreshing={refreshing}
    onRefresh={() => fetchList({ append: false, silent: hasItemsLoaded })}
    showProgressSort={!preferFavoriteTime}
    preferFavoriteSortLabel={preferFavoriteTime}
    compact={compactLayout}
  />

  {#if loading && rawItems.length === 0}
    <MediaSkeleton
      variant={viewMode === 'list' ? 'list' : 'poster-grid'}
      count={compactLayout ? 8 : 12}
      compact={compactLayout}
    />
  {:else if errorMsg && rawItems.length === 0}
    <StatePanel
      state="error"
      compact={compactLayout}
      title={i18n.t('watch.errorTitle')}
      description={errorMsg}
      onRetry={() => fetchList({ append: false, silent: false })}
    />
  {:else if sortedItems.length === 0 && searchQuery.trim() !== ''}
    <StatePanel
      state="empty"
      compact={compactLayout}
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
      compact={compactLayout}
      title={emptyCopy.title}
      description={emptyCopy.desc}
    />
  {:else}
    <WatchHistoryTimeline
      items={sortedItems}
      {viewMode}
      {groupByTime}
      {mode}
      {userId}
      {busyItemId}
      {preferFavoriteTime}
      hideDelete={false}
      compact={compactLayout}
      onTogglePlayed={handleTogglePlayed}
      onToggleFavorite={handleToggleFavorite}
      onRequestDelete={handleRequestDelete}
    />

    {#if rawItems.length < total}
      <div class="flex justify-center pt-2">
        <button
          type="button"
          class="ps-btn-secondary tnum px-5"
          disabled={loadingMore}
          onclick={() => fetchList({ append: true, silent: true })}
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

<ConfirmDialog
  open={deleteTarget !== null}
  title={i18n.t('ps.confirmDeleteTitle')}
  description={deleteTarget
    ? i18n.t('ps.confirmDeleteDesc', { title: getMediaDisplayTitle(deleteTarget) })
    : ''}
  confirmLabel={i18n.t('ps.confirmDeleteAction')}
  cancelLabel={i18n.t('common.cancel')}
  destructive={true}
  busy={deleting}
  onConfirm={handleConfirmDelete}
  onCancel={handleCancelDelete}
/>

<script lang="ts">
  import { RefreshCw, Search } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import WatchHistoryCard from '$lib/components/WatchHistoryCard.svelte';
  import { api } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    UserStateSummary,
    WatchHistoryItemView,
    WatchHistoryTab
  } from '$lib/types';

  let {
    mode,
    userId = '',
    onSummaryChange
  }: {
    mode: 'admin' | 'account';
    userId?: string;
    onSummaryChange?: (summary: UserStateSummary) => void;
  } = $props();

  const PAGE_SIZE = 36;

  let activeTab = $state<WatchHistoryTab>('history');
  let searchQuery = $state('');
  let loading = $state(true);
  let loadingMore = $state(false);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let items = $state<WatchHistoryItemView[]>([]);
  let total = $state(0);
  let summary = $state<UserStateSummary>({
    history_count: 0,
    played_count: 0,
    resume_count: 0,
    favorites_count: 0,
    last_played_at: null
  });
  let busyItemId = $state<string | null>(null);

  const tabs = $derived<
    { key: WatchHistoryTab; label: string; count: number }[]
  >([
    { key: 'history', label: i18n.t('watch.tabHistory'), count: summary.history_count },
    { key: 'resume', label: i18n.t('watch.tabResume'), count: summary.resume_count },
    { key: 'favorites', label: i18n.t('watch.tabFavorites'), count: summary.favorites_count },
    { key: 'played', label: i18n.t('watch.tabPlayed'), count: summary.played_count }
  ]);

  let searchTimer: ReturnType<typeof setTimeout> | null = null;

  async function fetchList(opts: { append?: boolean; silent?: boolean } = {}) {
    if (mode === 'admin' && !userId) return;
    const append = opts.append ?? false;
    const offset = append ? items.length : 0;

    if (append) {
      loadingMore = true;
    } else if (opts.silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;

    try {
      const params = {
        tab: activeTab,
        limit: PAGE_SIZE,
        offset,
        q: searchQuery.trim() || undefined
      };
      const res =
        mode === 'admin'
          ? await api.getUserWatchHistory(userId, params)
          : await api.getAccountWatchHistory(params);

      summary = res.summary;
      onSummaryChange?.(res.summary);
      total = res.total;
      if (append) {
        const seen = new Set(items.map((x) => x.gateway_item_id));
        const next = [...items];
        for (const it of res.items ?? []) {
          if (!seen.has(it.gateway_item_id)) {
            next.push(it);
          }
        }
        items = next;
      } else {
        items = res.items ?? [];
      }
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('watch.errorFallback');
    } finally {
      loading = false;
      loadingMore = false;
      refreshing = false;
    }
  }

  $effect(() => {
    // Re-fetch when userId, mode, or activeTab changes.
    void userId;
    void mode;
    void activeTab;
    void fetchList({ append: false, silent: false });
  });

  function handleSearchInput(val: string) {
    searchQuery = val;
    if (searchTimer) clearTimeout(searchTimer);
    searchTimer = setTimeout(() => {
      void fetchList({ append: false, silent: true });
    }, 220);
  }

  async function handleTogglePlayed(item: WatchHistoryItemView) {
    busyItemId = item.gateway_item_id;
    const nextPlayed = !item.played;
    try {
      if (mode === 'admin') {
        await api.setUserWatchPlayed(userId, item.gateway_item_id, nextPlayed);
      } else {
        await api.setAccountWatchPlayed(item.gateway_item_id, nextPlayed);
      }
      toast.success(nextPlayed ? i18n.t('watch.toastPlayed') : i18n.t('watch.toastUnplayed'));
      await fetchList({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

  async function handleToggleFavorite(item: WatchHistoryItemView) {
    busyItemId = item.gateway_item_id;
    const nextFav = !item.is_favorite;
    try {
      if (mode === 'admin') {
        await api.setUserWatchFavorite(userId, item.gateway_item_id, nextFav);
      } else {
        await api.setAccountWatchFavorite(item.gateway_item_id, nextFav);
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

  async function handleDelete(item: WatchHistoryItemView) {
    busyItemId = item.gateway_item_id;
    try {
      if (mode === 'admin') {
        await api.deleteUserWatchHistory(userId, item.gateway_item_id);
      } else {
        await api.deleteAccountWatchHistory(item.gateway_item_id);
      }
      toast.success(i18n.t('watch.toastDeleted'));
      await fetchList({ append: false, silent: true });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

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
</script>

<div class="space-y-4">
  <!-- Segmented Tabs + Search + Refresh -->
  <div class="flex flex-wrap items-center justify-between gap-2.5">
    <div
      class="inline-flex flex-wrap items-center gap-1 rounded-xl border border-zinc-200/80 bg-zinc-100/80 p-1 dark:border-white/[0.08] dark:bg-zinc-900/70"
      role="tablist"
    >
      {#each tabs as tab (tab.key)}
        {@const active = activeTab === tab.key}
        <button
          type="button"
          role="tab"
          aria-selected={active}
          onclick={() => (activeTab = tab.key)}
          class="tnum inline-flex items-center gap-1.5 rounded-lg px-2.5 py-1.5 text-xs font-medium transition-all {active
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100'}"
        >
          <span>{tab.label}</span>
          <span
            class="rounded-md px-1.5 py-0.25 font-mono text-[10px] {active
              ? 'bg-zinc-100 text-zinc-700 dark:bg-zinc-700 dark:text-zinc-200'
              : 'bg-zinc-200/70 text-zinc-500 dark:bg-zinc-800/80 dark:text-zinc-400'}"
          >
            {tab.count}
          </span>
        </button>
      {/each}
    </div>

    <div class="flex flex-1 items-center justify-end gap-2 sm:flex-initial">
      <div class="relative w-full sm:w-52">
        <Search
          class="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-zinc-400"
        />
        <input
          type="search"
          class="input-field h-8 w-full pl-8 text-xs"
          placeholder={i18n.t('watch.searchPlaceholder')}
          value={searchQuery}
          oninput={(e) => handleSearchInput((e.currentTarget as HTMLInputElement).value)}
        />
      </div>

      <button
        type="button"
        class="btn-secondary h-8 shrink-0 px-2.5 text-xs"
        disabled={loading || refreshing}
        onclick={() => fetchList({ append: false, silent: true })}
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
        <span class="hidden sm:inline">{i18n.t('common.refresh')}</span>
      </button>
    </div>
  </div>

  <!-- Body -->
  {#if loading && items.length === 0}
    <StatePanel
      state="loading"
      compact
      title={i18n.t('watch.loadingTitle')}
      description={i18n.t('watch.loadingDesc')}
    />
  {:else if errorMsg && items.length === 0}
    <StatePanel
      state="error"
      compact
      title={i18n.t('watch.errorTitle')}
      description={errorMsg}
      onRetry={() => fetchList({ append: false, silent: false })}
    />
  {:else if items.length === 0}
    <StatePanel state="empty" compact title={emptyCopy.title} description={emptyCopy.desc} />
  {:else}
    <div class="grid grid-cols-1 gap-3 md:grid-cols-2">
      {#each items as item (`${activeTab}:${item.gateway_item_id}`)}
        <WatchHistoryCard
          {item}
          {mode}
          {userId}
          busy={busyItemId === item.gateway_item_id}
          onTogglePlayed={handleTogglePlayed}
          onToggleFavorite={handleToggleFavorite}
          onDelete={handleDelete}
        />
      {/each}
    </div>

    {#if items.length < total}
      <div class="flex justify-center pt-1">
        <button
          type="button"
          class="btn-secondary px-4 py-1.5 text-xs"
          disabled={loadingMore}
          onclick={() => fetchList({ append: true, silent: true })}
        >
          {i18n.t('watch.loadMore', { shown: items.length, total })}
        </button>
      </div>
    {/if}
  {/if}
</div>

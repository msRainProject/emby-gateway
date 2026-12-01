<script lang="ts">
  import { ChevronDown, LayoutGrid, List, RefreshCw, Search, X } from 'lucide-svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { WatchHistoryTab, WatchMediaSort, WatchViewMode } from '$lib/types';

  let {
    tabs,
    activeTab,
    onTabChange,
    searchQuery,
    onSearchInput,
    sort,
    onSortChange,
    viewMode,
    onViewModeChange,
    refreshing = false,
    onRefresh,
    showProgressSort = true,
    preferFavoriteSortLabel = false,
    compact = false
  }: {
    tabs: { key: WatchHistoryTab; label: string; count: number }[];
    activeTab: WatchHistoryTab;
    onTabChange: (tab: WatchHistoryTab) => void;
    searchQuery: string;
    onSearchInput: (value: string) => void;
    sort: WatchMediaSort;
    onSortChange: (sort: WatchMediaSort) => void;
    viewMode: WatchViewMode;
    onViewModeChange: (mode: WatchViewMode) => void;
    refreshing?: boolean;
    onRefresh: () => void;
    showProgressSort?: boolean;
    preferFavoriteSortLabel?: boolean;
    compact?: boolean;
  } = $props();

  const sortOptions = $derived.by<{ value: WatchMediaSort; label: string }[]>(() => {
    const opts: { value: WatchMediaSort; label: string }[] = [
      {
        value: 'recent',
        label: preferFavoriteSortLabel ? i18n.t('ps.sortRecentFav') : i18n.t('ps.sortRecent')
      },
      { value: 'title', label: i18n.t('ps.sortTitle') },
      { value: 'year', label: i18n.t('ps.sortYear') }
    ];
    if (showProgressSort) {
      opts.push({ value: 'progress', label: i18n.t('ps.sortProgress') });
    }
    return opts;
  });
</script>

<div
  class="flex flex-col gap-3 {compact ? '' : 'lg:flex-row lg:items-center lg:justify-between'}"
>
  <!-- Segmented Tabs (Liquid Glass pill container) -->
  {#if tabs.length > 0}
    <div
      class="ps-glass-floating ps-no-scrollbar inline-flex max-w-full shrink-0 items-center gap-0.5 self-start overflow-x-auto rounded-xl p-1"
      role="tablist"
    >
      {#each tabs as tab (tab.key)}
        {@const active = activeTab === tab.key}
        <button
          type="button"
          role="tab"
          aria-selected={active}
          onclick={() => onTabChange(tab.key)}
          class="ps-focus tnum inline-flex shrink-0 cursor-pointer items-center gap-1.5 rounded-[9px] px-3 py-1.5 text-[12.5px] font-medium whitespace-nowrap transition-all {active
            ? 'bg-white text-[var(--ps-text-primary)] shadow-xs dark:bg-white/[0.12] dark:text-[var(--ps-text-primary)]'
            : 'text-[var(--ps-text-secondary)] hover:text-[var(--ps-text-primary)]'}"
        >
          <span>{tab.label}</span>
          <span
            class="rounded-md px-1.5 py-0.5 font-mono text-[10.5px] leading-none {active
              ? 'bg-[var(--ps-surface-subtle)] text-[var(--ps-text-primary)] dark:bg-white/[0.12]'
              : 'bg-black/[0.04] text-[var(--ps-text-tertiary)] dark:bg-white/[0.06]'}"
          >
            {tab.count}
          </span>
        </button>
      {/each}
    </div>
  {/if}

  <!-- Right Controls: Search, Sort, View Toggle, Refresh -->
  <div class="flex flex-wrap items-center gap-2 sm:flex-nowrap {compact ? 'w-full' : ''}">
    <!-- Search Input -->
    <div
      class="relative min-w-0 flex-1 {compact
        ? 'sm:flex-1'
        : 'sm:w-56 sm:flex-initial lg:w-60'}"
    >
      <Search
        class="pointer-events-none absolute top-1/2 left-3 h-3.5 w-3.5 -translate-y-1/2 text-[var(--ps-text-tertiary)]"
      />
      <input
        type="text"
        value={searchQuery}
        placeholder={i18n.t('watch.searchPlaceholder')}
        aria-label={i18n.t('watch.searchPlaceholder')}
        oninput={(e) => onSearchInput((e.currentTarget as HTMLInputElement).value)}
        class="ps-input h-9 pl-8.5 text-[13px] {searchQuery ? 'pr-8' : 'pr-3'}"
      />
      {#if searchQuery}
        <button
          type="button"
          onclick={() => onSearchInput('')}
          aria-label={i18n.t('ps.clearSearch')}
          title={i18n.t('ps.clearSearch')}
          class="ps-focus absolute top-1/2 right-1.5 flex h-6 w-6 -translate-y-1/2 cursor-pointer items-center justify-center rounded-md text-[var(--ps-text-tertiary)] transition-colors hover:bg-[var(--ps-surface-subtle)] hover:text-[var(--ps-text-primary)]"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      {/if}
    </div>

    <!-- Sort Selector -->
    <div class="relative shrink-0">
      <select
        value={sort}
        aria-label={i18n.t('ps.sortLabel')}
        onchange={(e) => onSortChange((e.currentTarget as HTMLSelectElement).value as WatchMediaSort)}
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

    <!-- Grid / List View Switcher (Liquid Glass pill) -->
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
        onclick={() => onViewModeChange('grid')}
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
        onclick={() => onViewModeChange('list')}
        class="ps-focus flex h-7 w-7 cursor-pointer items-center justify-center rounded-[7px] transition-all {viewMode ===
        'list'
          ? 'bg-white text-[var(--ps-text-primary)] shadow-xs dark:bg-white/[0.12]'
          : 'text-[var(--ps-text-secondary)] hover:text-[var(--ps-text-primary)]'}"
      >
        <List class="h-3.5 w-3.5" />
      </button>
    </div>

    <!-- Refresh Button -->
    <button
      type="button"
      disabled={refreshing}
      onclick={onRefresh}
      aria-label={i18n.t('common.refresh')}
      title={i18n.t('common.refresh')}
      class="ps-btn-secondary ps-focus h-9 w-9 shrink-0 !p-0"
    >
      <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
    </button>
  </div>
</div>

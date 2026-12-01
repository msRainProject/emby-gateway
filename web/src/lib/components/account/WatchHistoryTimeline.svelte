<script lang="ts">
  import WatchHistoryGrid from './WatchHistoryGrid.svelte';
  import WatchHistoryList from './WatchHistoryList.svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import { getTimelineBucketLabel, groupMediaByTimeline } from '$lib/media';
  import type { MediaWatchItem, WatchViewMode } from '$lib/types';

  let {
    items,
    viewMode,
    groupByTime = true,
    mode,
    userId = '',
    busyItemId = null,
    preferFavoriteTime = false,
    hideDelete = false,
    compact = false,
    onTogglePlayed,
    onToggleFavorite,
    onRequestDelete
  }: {
    items: MediaWatchItem[];
    viewMode: WatchViewMode;
    groupByTime?: boolean;
    mode: 'account' | 'admin';
    userId?: string;
    busyItemId?: string | null;
    preferFavoriteTime?: boolean;
    hideDelete?: boolean;
    compact?: boolean;
    onTogglePlayed: (item: MediaWatchItem) => void;
    onToggleFavorite: (item: MediaWatchItem) => void;
    onRequestDelete?: (item: MediaWatchItem) => void;
  } = $props();

  const timelineGroups = $derived(groupByTime ? groupMediaByTimeline(items) : []);
</script>

{#if groupByTime}
  <div class={compact ? 'space-y-6' : 'space-y-9'}>
    {#each timelineGroups as group (group.bucket)}
      <section>
        <div class="mb-4 flex items-center gap-2.5">
          <h2 class="text-[13px] font-semibold tracking-[-0.01em] text-[var(--ps-text-primary)]">
            {getTimelineBucketLabel(group.bucket)}
          </h2>
          <span class="tnum text-[12px] text-[var(--ps-text-tertiary)]">
            {i18n.t('ps.groupCount', { count: group.items.length })}
          </span>
          <div class="h-px flex-1 bg-[var(--ps-border)]"></div>
        </div>

        {#if viewMode === 'list'}
          <WatchHistoryList
            items={group.items}
            {mode}
            {userId}
            {busyItemId}
            {preferFavoriteTime}
            {hideDelete}
            {onTogglePlayed}
            {onToggleFavorite}
            {onRequestDelete}
          />
        {:else}
          <WatchHistoryGrid
            items={group.items}
            {mode}
            {userId}
            {busyItemId}
            {preferFavoriteTime}
            {hideDelete}
            {compact}
            {onTogglePlayed}
            {onToggleFavorite}
            {onRequestDelete}
          />
        {/if}
      </section>
    {/each}
  </div>
{:else if viewMode === 'list'}
  <WatchHistoryList
    {items}
    {mode}
    {userId}
    {busyItemId}
    {preferFavoriteTime}
    {hideDelete}
    {onTogglePlayed}
    {onToggleFavorite}
    {onRequestDelete}
  />
{:else}
  <WatchHistoryGrid
    {items}
    {mode}
    {userId}
    {busyItemId}
    {preferFavoriteTime}
    {hideDelete}
    {compact}
    {onTogglePlayed}
    {onToggleFavorite}
    {onRequestDelete}
  />
{/if}

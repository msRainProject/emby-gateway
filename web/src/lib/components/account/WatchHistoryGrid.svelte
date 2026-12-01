<script lang="ts">
  import PosterCard from './PosterCard.svelte';
  import type { MediaWatchItem } from '$lib/types';

  let {
    items,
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
</script>

<div
  class={compact
    ? 'grid grid-cols-2 gap-x-4 gap-y-6 sm:grid-cols-3 lg:grid-cols-4'
    : 'grid grid-cols-2 gap-x-4 gap-y-7 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-4 xl:grid-cols-5 2xl:grid-cols-6'}
>
  {#each items as item (item.gatewayItemId)}
    <PosterCard
      {item}
      {mode}
      {userId}
      busy={busyItemId === item.gatewayItemId}
      {preferFavoriteTime}
      {hideDelete}
      {onTogglePlayed}
      {onToggleFavorite}
      {onRequestDelete}
    />
  {/each}
</div>

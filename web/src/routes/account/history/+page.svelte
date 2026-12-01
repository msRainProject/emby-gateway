<script lang="ts">
  import { page } from '$app/stores';
  import WatchArchiveView from '$lib/components/account/WatchArchiveView.svelte';
  import type { WatchHistoryTab } from '$lib/types';

  const initialTab = $derived.by((): WatchHistoryTab => {
    const raw = ($page.url.searchParams.get('tab') ?? '').toLowerCase();
    if (raw === 'resume' || raw === 'played' || raw === 'history') {
      return raw;
    }
    return 'history';
  });
</script>

<WatchArchiveView
  mode="account"
  includeFavoritesTab={false}
  showHeader={true}
  {initialTab}
/>

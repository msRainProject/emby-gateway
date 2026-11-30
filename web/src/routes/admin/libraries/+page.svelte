<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  onMount(() => {
    void goto('/admin/upstreams', { replaceState: true });
  });
</script>

<div class="surface-card">
  <StatePanel state="loading" title={i18n.t('boot.redirecting')} />
</div>

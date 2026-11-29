<script lang="ts">
  import { goto } from '$app/navigation';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  $effect(() => {
    if (!auth.initialized || auth.bootError) return;
    if (auth.setupRequired) {
      void goto('/admin/setup', { replaceState: true });
    } else if (!auth.isAuthenticated) {
      void goto('/admin/login', { replaceState: true });
    } else if (auth.isAdmin) {
      void goto('/admin', { replaceState: true });
    } else {
      void goto('/account', { replaceState: true });
    }
  });
</script>

<div class="flex min-h-screen items-center justify-center p-4">
  <div class="surface-card w-full max-w-md">
    {#if auth.bootError}
      <StatePanel
        state="error"
        title={i18n.t('boot.connectError')}
        description={auth.bootError}
        onRetry={() => auth.bootstrap(true)}
      />
    {:else}
      <StatePanel
        state="loading"
        title={i18n.t('boot.connectingTitle')}
        description={i18n.t('boot.connectingDesc')}
      />
    {/if}
  </div>
</div>

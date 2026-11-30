<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/stores';
  import type { Snippet } from 'svelte';
  import AdminShell from '$lib/components/AdminShell.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  let { children }: { children: Snippet } = $props();

  const pathname = $derived($page.url.pathname);
  const isPublicAdminPage = $derived(
    pathname === '/admin/login' ||
      pathname === '/admin/login/' ||
      pathname === '/admin/setup' ||
      pathname === '/admin/setup/' ||
      pathname === '/admin/oidc/callback' ||
      pathname === '/admin/oidc/callback/'
  );
  const isSetupPage = $derived(pathname === '/admin/setup' || pathname === '/admin/setup/');
  const isLoginPage = $derived(pathname === '/admin/login' || pathname === '/admin/login/');
  const isOIDCCallbackPage = $derived(
    pathname === '/admin/oidc/callback' || pathname === '/admin/oidc/callback/'
  );

  $effect(() => {
    if (!auth.initialized || auth.bootError) return;

    if (auth.setupRequired) {
      if (!isSetupPage) {
        void goto('/admin/setup', { replaceState: true });
      }
      return;
    }

    if (isSetupPage) {
      if (auth.isAuthenticated) {
        void goto(auth.isAdmin ? '/admin' : '/account', { replaceState: true });
      } else {
        void goto('/admin/login', { replaceState: true });
      }
      return;
    }

    if (isOIDCCallbackPage) {
      return;
    }

    if (isLoginPage) {
      if (auth.isAuthenticated) {
        void goto(auth.isAdmin ? '/admin' : '/account', { replaceState: true });
      }
      return;
    }

    if (!auth.isAuthenticated) {
      void goto('/admin/login', { replaceState: true });
      return;
    }

    if (!auth.isAdmin) {
      void goto('/account', { replaceState: true });
    }
  });
</script>

{#if !auth.initialized}
  <div class="flex min-h-screen items-center justify-center p-4">
    <div class="surface-card w-full max-w-md">
      <StatePanel
        state="loading"
        title={i18n.t('boot.loadingTitle')}
        description={i18n.t('boot.loadingDesc')}
      />
    </div>
  </div>
{:else if auth.bootError}
  <div class="flex min-h-screen items-center justify-center p-4">
    <div class="surface-card w-full max-w-md">
      <StatePanel
        state="error"
        title={i18n.t('boot.unreachable')}
        description={auth.bootError}
        onRetry={() => auth.bootstrap(true)}
      />
    </div>
  </div>
{:else if isPublicAdminPage}
  {@render children()}
{:else if auth.isAuthenticated && auth.isAdmin}
  <AdminShell>
    {@render children()}
  </AdminShell>
{:else}
  <div class="flex min-h-screen items-center justify-center p-4">
    <div class="surface-card w-full max-w-md">
      <StatePanel state="loading" title={i18n.t('boot.redirecting')} />
    </div>
  </div>
{/if}

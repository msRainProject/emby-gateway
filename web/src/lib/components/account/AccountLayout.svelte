<script lang="ts">
  import { goto } from '$app/navigation';
  import { page } from '$app/stores';
  import { LogOut, SlidersHorizontal } from 'lucide-svelte';
  import { onMount } from 'svelte';
  import type { Snippet } from 'svelte';
  import LanguageSwitcher from '../LanguageSwitcher.svelte';
  import StatePanel from '../StatePanel.svelte';
  import ThemeSwitcher from '../ThemeSwitcher.svelte';
  import AccountNavigation from './AccountNavigation.svelte';
  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';
  import { accountStore } from '$lib/stores/account.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  let { children }: { children: Snippet } = $props();

  let oidcCallbackInFlight = false;

  const pathname = $derived($page.url.pathname);

  const routeTitles: { href: string; exact: boolean; titleKey: MessageKey }[] = [
    { href: '/account', exact: true, titleKey: 'ps.navOverview' },
    { href: '/account/history', exact: false, titleKey: 'ps.navHistory' },
    { href: '/account/favorites', exact: false, titleKey: 'ps.navFavorites' },
    { href: '/account/devices', exact: false, titleKey: 'ps.navDevices' },
    { href: '/account/security', exact: false, titleKey: 'ps.navSecurity' }
  ];

  const currentTitle = $derived.by(() => {
    const match = routeTitles.find((route) =>
      route.exact
        ? pathname === route.href || pathname === `${route.href}/`
        : pathname === route.href || pathname.startsWith(`${route.href}/`)
    );
    return match ? i18n.t(match.titleKey) : auth.serverName || 'Relay';
  });

  onMount(() => {
    void auth.bootstrap();
  });

  // Auth & setup route guard
  $effect(() => {
    if (!auth.initialized || auth.bootError) return;

    if (auth.setupRequired) {
      void goto('/admin/setup', { replaceState: true });
      return;
    }

    if (!auth.isAuthenticated) {
      void goto('/admin/login', { replaceState: true });
    }
  });

  // Load Personal Space account summary once authenticated
  $effect(() => {
    if (!auth.initialized || auth.bootError || !auth.isAuthenticated || !auth.user) return;
    void accountStore.ensureLoaded(auth.user.id);
  });

  // Handle OIDC account bind callback once authenticated and summary is loaded
  $effect(() => {
    void $page.url.href;

    if (
      typeof window === 'undefined' ||
      oidcCallbackInFlight ||
      !auth.initialized ||
      auth.bootError ||
      !auth.isAuthenticated ||
      !auth.user ||
      !accountStore.summary
    ) {
      return;
    }

    const hasBindCode = window.location.hash.includes('oidc_bind_code=');
    const hasOidcError = window.location.search.includes('oidc_error=');
    if (!hasBindCode && !hasOidcError) return;

    oidcCallbackInFlight = true;
    void (async () => {
      try {
        const result = await accountStore.processOIDCBindCallback();
        if (result !== 'none') {
          const currentPath = window.location.pathname;
          if (currentPath !== '/account/security' && currentPath !== '/account/security/') {
            await goto('/account/security', { replaceState: true });
          }
        }
      } finally {
        oidcCallbackInFlight = false;
      }
    })();
  });
</script>

{#if !auth.initialized}
  <div class="ps-shell flex min-h-screen items-center justify-center p-4">
    <div class="ps-surface w-full max-w-md">
      <StatePanel
        state="loading"
        title={i18n.t('boot.loadingTitle')}
        description={i18n.t('boot.loadingDesc')}
      />
    </div>
  </div>
{:else if auth.bootError}
  <div class="ps-shell flex min-h-screen items-center justify-center p-4">
    <div class="ps-surface w-full max-w-md">
      <StatePanel
        state="error"
        title={i18n.t('boot.unreachable')}
        description={auth.bootError}
        onRetry={() => void auth.bootstrap(true)}
      />
    </div>
  </div>
{:else if auth.isAuthenticated}
  <div class="ps-shell min-h-screen">
    <!-- Desktop compact left sidebar -->
    <AccountNavigation {pathname} variant="sidebar" />

    <!-- Main workspace column -->
    <div class="flex min-h-screen flex-col lg:pl-[228px]">
      <!-- Mobile sticky Liquid Glass top header -->
      <header
        class="ps-glass-bar sticky top-0 z-20 flex h-14 items-center justify-between gap-2 px-4 lg:hidden"
      >
        <div class="flex min-w-0 items-center gap-2.5">
          <a
            href="/account"
            aria-label={auth.serverName || 'Relay'}
            class="ps-focus flex h-7 w-7 shrink-0 items-center justify-center rounded-[8px] bg-[var(--ps-accent)] text-xs font-semibold tracking-tight text-[var(--ps-accent-fg)]"
          >
            R
          </a>
          <span
            class="truncate text-[14px] font-semibold tracking-[-0.015em] text-[var(--ps-text-primary)]"
          >
            {currentTitle}
          </span>
        </div>

        <div class="flex shrink-0 items-center gap-1.5">
          {#if auth.isAdmin}
            <a
              href="/admin"
              title={i18n.t('nav.adminConsole')}
              aria-label={i18n.t('nav.adminConsole')}
              class="ps-btn-ghost ps-focus h-8 w-8 p-0"
            >
              <SlidersHorizontal class="h-4 w-4" />
            </a>
          {/if}
          <LanguageSwitcher />
          <ThemeSwitcher />
          <button
            type="button"
            onclick={() => void auth.logout()}
            title={i18n.t('nav.signOut')}
            aria-label={i18n.t('nav.signOut')}
            class="ps-btn-ghost ps-focus h-8 w-8 p-0"
          >
            <LogOut class="h-4 w-4" />
          </button>
        </div>
      </header>

      <!-- Spacious Personal Space main content -->
      <main
        class="mx-auto w-full max-w-[1240px] flex-1 px-5 pt-6 pb-24 sm:px-8 lg:px-10 lg:pt-9 lg:pb-12"
      >
        {@render children()}
      </main>
    </div>

    <!-- Mobile floating Liquid Glass bottom nav -->
    <AccountNavigation {pathname} variant="mobile-bar" />
  </div>
{:else}
  <div class="ps-shell flex min-h-screen items-center justify-center p-4">
    <div class="ps-surface w-full max-w-md">
      <StatePanel state="loading" title={i18n.t('boot.redirecting')} />
    </div>
  </div>
{/if}

<script lang="ts">
  import {
    ArrowUpRight,
    Clock,
    Heart,
    LayoutGrid,
    LogOut,
    MonitorSmartphone,
    ShieldCheck,
    SlidersHorizontal
  } from 'lucide-svelte';
  import LanguageSwitcher from '../LanguageSwitcher.svelte';
  import ThemeSwitcher from '../ThemeSwitcher.svelte';
  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';
  import { getUserInitials } from '$lib/media';
  import { accountStore } from '$lib/stores/account.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  let {
    pathname,
    variant
  }: {
    pathname: string;
    variant: 'sidebar' | 'mobile-bar';
  } = $props();

  const navItems: {
    href: string;
    labelKey: MessageKey;
    shortKey: MessageKey;
    icon: typeof LayoutGrid;
    exact: boolean;
  }[] = [
    {
      href: '/account',
      labelKey: 'ps.navOverview',
      shortKey: 'ps.navOverviewShort',
      icon: LayoutGrid,
      exact: true
    },
    {
      href: '/account/history',
      labelKey: 'ps.navHistory',
      shortKey: 'ps.navHistoryShort',
      icon: Clock,
      exact: false
    },
    {
      href: '/account/favorites',
      labelKey: 'ps.navFavorites',
      shortKey: 'ps.navFavoritesShort',
      icon: Heart,
      exact: false
    },
    {
      href: '/account/devices',
      labelKey: 'ps.navDevices',
      shortKey: 'ps.navDevicesShort',
      icon: MonitorSmartphone,
      exact: false
    },
    {
      href: '/account/security',
      labelKey: 'ps.navSecurity',
      shortKey: 'ps.navSecurityShort',
      icon: ShieldCheck,
      exact: false
    }
  ];

  function isActive(href: string, exact: boolean, currentPath: string): boolean {
    if (exact) return currentPath === href || currentPath === `${href}/`;
    return currentPath === href || currentPath.startsWith(`${href}/`);
  }

  const displayName = $derived(
    accountStore.summary?.user?.display_name ||
      auth.user?.display_name ||
      auth.user?.username ||
      i18n.t('common.account')
  );
  const username = $derived(accountStore.summary?.user?.username || auth.user?.username || '');
  const initials = $derived(getUserInitials(displayName, username));
  const activeSessionsCount = $derived(accountStore.summary?.active_sessions?.length ?? 0);
</script>

{#if variant === 'sidebar'}
  <aside
    class="hidden border-r border-[var(--ps-border)] bg-[var(--ps-bg)] lg:fixed lg:inset-y-0 lg:left-0 lg:z-30 lg:flex lg:w-[228px] lg:flex-col"
  >
    <!-- Brand -->
    <div class="px-3.5 pt-4 pb-3">
      <a
        href="/account"
        class="ps-focus flex items-center gap-2.5 rounded-[10px] px-2 py-1.5 transition-colors hover:bg-[var(--ps-surface-subtle)]"
      >
        <div
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-[8px] bg-[var(--ps-accent)] text-xs font-semibold tracking-tight text-[var(--ps-accent-fg)]"
        >
          R
        </div>
        <div class="min-w-0 flex-1">
          <p
            class="truncate text-[13.5px] leading-tight font-semibold tracking-[-0.015em] text-[var(--ps-text-primary)]"
          >
            {auth.serverName || 'Relay'}
          </p>
          <p class="mt-0.5 truncate text-[11px] leading-tight text-[var(--ps-text-tertiary)]">
            {i18n.t('ps.spaceLabel')}
          </p>
        </div>
      </a>
    </div>

    <!-- Primary navigation -->
    <nav
      class="ps-no-scrollbar flex-1 space-y-1 overflow-y-auto px-3 py-2"
      aria-label={i18n.t('nav.primaryAria')}
    >
      {#each navItems as item (item.href)}
        {@const active = isActive(item.href, item.exact, pathname)}
        {@const Icon = item.icon}
        <a
          href={item.href}
          aria-current={active ? 'page' : undefined}
          class="ps-focus group flex h-9 items-center gap-2.5 rounded-[10px] border px-3 text-[13px] font-medium transition-all duration-150 {active
            ? 'border-[var(--ps-border)] bg-[var(--ps-surface)] text-[var(--ps-text-primary)] shadow-[0_1px_2px_rgba(0,0,0,0.05)] dark:shadow-[0_1px_3px_rgba(0,0,0,0.35)]'
            : 'border-transparent text-[var(--ps-text-secondary)] hover:bg-[var(--ps-surface-subtle)] hover:text-[var(--ps-text-primary)]'}"
        >
          <Icon
            class="h-4 w-4 shrink-0 transition-colors {active
              ? 'text-[var(--ps-text-primary)]'
              : 'text-[var(--ps-text-tertiary)] group-hover:text-[var(--ps-text-primary)]'}"
            strokeWidth={active ? 2 : 1.75}
          />
          <span class="min-w-0 flex-1 truncate">{i18n.t(item.labelKey)}</span>
          {#if item.href === '/account/devices' && activeSessionsCount > 0}
            <span
              class="h-1.5 w-1.5 shrink-0 rounded-full bg-emerald-500"
              title={i18n.t('ps.activeNow')}
            ></span>
          {/if}
        </a>
      {/each}
    </nav>

    <!-- Bottom utility area -->
    <div class="mt-auto space-y-2 border-t border-[var(--ps-border)] px-3 py-3">
      {#if auth.isAdmin}
        <a
          href="/admin"
          class="ps-focus flex h-8 items-center justify-between gap-2 rounded-[9px] px-2.5 text-[12px] font-medium text-[var(--ps-text-secondary)] transition-colors hover:bg-[var(--ps-surface-subtle)] hover:text-[var(--ps-text-primary)]"
        >
          <span class="flex min-w-0 items-center gap-2">
            <SlidersHorizontal class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
            <span class="truncate">{i18n.t('nav.adminConsole')}</span>
          </span>
          <ArrowUpRight class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
        </a>
      {/if}

      <!-- Compact user row -->
      <div class="flex items-center gap-2.5 rounded-[10px] px-2 py-1.5">
        <div
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-full border border-[var(--ps-border)] bg-[var(--ps-surface-subtle)] text-[11px] font-semibold tracking-tight text-[var(--ps-text-primary)]"
          aria-hidden="true"
        >
          {initials}
        </div>
        <div class="min-w-0 flex-1">
          <p class="truncate text-[12.5px] leading-tight font-medium text-[var(--ps-text-primary)]">
            {displayName}
          </p>
          {#if username}
            <p class="mt-0.5 truncate text-[11px] leading-tight text-[var(--ps-text-tertiary)]">
              @{username}
            </p>
          {/if}
        </div>
        <button
          type="button"
          onclick={() => void auth.logout()}
          title={i18n.t('nav.signOut')}
          aria-label={i18n.t('nav.signOut')}
          class="ps-btn-ghost ps-focus h-7 w-7 shrink-0 p-0"
        >
          <LogOut class="h-3.5 w-3.5" />
        </button>
      </div>

      <!-- Language & Theme controls -->
      <div class="flex items-center justify-between px-2 pt-0.5">
        <LanguageSwitcher />
        <ThemeSwitcher />
      </div>
    </div>
  </aside>
{:else}
  <!-- Mobile floating Liquid Glass bottom pill navigation -->
  <nav
    aria-label={i18n.t('nav.mobileAria')}
    class="ps-glass-floating fixed inset-x-3 bottom-3 z-30 rounded-2xl p-1 lg:hidden"
    style="margin-bottom: env(safe-area-inset-bottom, 0px);"
  >
    <div class="grid grid-cols-5 items-center gap-0.5">
      {#each navItems as item (item.href)}
        {@const active = isActive(item.href, item.exact, pathname)}
        {@const Icon = item.icon}
        <a
          href={item.href}
          aria-current={active ? 'page' : undefined}
          class="ps-focus relative flex min-h-[44px] flex-col items-center justify-center gap-0.5 rounded-[12px] px-1 py-1 text-[10px] font-medium transition-all duration-150 {active
            ? 'bg-[var(--ps-surface)] text-[var(--ps-text-primary)] shadow-[0_1px_4px_rgba(24,25,27,0.09)] ring-1 ring-black/[0.05] dark:bg-white/[0.12] dark:text-[var(--ps-text-primary)] dark:shadow-none dark:ring-white/[0.08]'
            : 'text-[var(--ps-text-secondary)] hover:text-[var(--ps-text-primary)]'}"
        >
          <span class="relative">
            <Icon class="h-[18px] w-[18px] shrink-0" strokeWidth={active ? 2.1 : 1.7} />
            {#if item.href === '/account/devices' && activeSessionsCount > 0}
              <span
                class="absolute -top-0.5 -right-1 h-1.5 w-1.5 rounded-full bg-emerald-500"
                aria-hidden="true"
              ></span>
            {/if}
          </span>
          <span class="max-w-full truncate leading-none">{i18n.t(item.shortKey)}</span>
        </a>
      {/each}
    </div>
  </nav>
{/if}

<script lang="ts">
  import { page } from '$app/stores';
  import {
    Activity,
    LayoutDashboard,
    Library,
    LogOut,
    ScrollText,
    Server,
    Settings,
    UserRound,
    Users
  } from 'lucide-svelte';
  import type { Snippet } from 'svelte';
  import LanguageSwitcher from './LanguageSwitcher.svelte';
  import ThemeSwitcher from './ThemeSwitcher.svelte';
  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  let { children }: { children: Snippet } = $props();

  const navItems: {
    href: string;
    labelKey: MessageKey;
    shortKey: MessageKey;
    icon: typeof LayoutDashboard;
    exact: boolean;
  }[] = [
    { href: '/admin', labelKey: 'nav.overview', shortKey: 'nav.overviewShort', icon: LayoutDashboard, exact: true },
    { href: '/admin/upstreams', labelKey: 'nav.upstreams', shortKey: 'nav.upstreamsShort', icon: Server, exact: false },
    { href: '/admin/libraries', labelKey: 'nav.libraries', shortKey: 'nav.librariesShort', icon: Library, exact: false },
    { href: '/admin/users', labelKey: 'nav.users', shortKey: 'nav.usersShort', icon: Users, exact: false },
    { href: '/admin/sessions', labelKey: 'nav.sessions', shortKey: 'nav.sessionsShort', icon: Activity, exact: false },
    { href: '/admin/logs', labelKey: 'nav.logs', shortKey: 'nav.logsShort', icon: ScrollText, exact: false },
    { href: '/admin/settings', labelKey: 'nav.settings', shortKey: 'nav.settingsShort', icon: Settings, exact: false }
  ];

  function isActive(href: string, exact: boolean, pathname: string): boolean {
    if (exact) return pathname === href || pathname === `${href}/`;
    return pathname === href || pathname.startsWith(`${href}/`);
  }

  const currentTitle = $derived.by(() => {
    const pathname = $page.url.pathname;
    const match = navItems.find((n) => isActive(n.href, n.exact, pathname));
    return match ? i18n.t(match.labelKey) : 'Relay';
  });
</script>

<div class="flex min-h-screen bg-[#f6f7f9] text-zinc-950 dark:bg-[#09090b] dark:text-zinc-50">
  <!-- Desktop floating Liquid Glass left sidebar -->
  <aside class="hidden lg:fixed lg:inset-y-0 lg:left-0 lg:z-30 lg:flex lg:w-60 lg:flex-col lg:p-3">
    <div class="glass-surface flex h-full flex-col rounded-2xl px-3 py-3.5">
      <!-- Brand -->
      <a
        href="/admin"
        class="flex items-center gap-2.5 rounded-xl px-2 py-1.5 transition-colors hover:bg-zinc-950/[0.04] dark:hover:bg-white/[0.05]"
      >
        <div
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg bg-zinc-950 text-xs font-semibold tracking-tight text-zinc-50 dark:bg-zinc-100 dark:text-zinc-950"
        >
          R
        </div>
        <div class="min-w-0 flex-1">
          <p class="truncate text-sm font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {auth.serverName || 'Relay'}
          </p>
          <p class="tnum truncate text-[11px] text-zinc-500 dark:text-zinc-400">
            {auth.version ? `v${auth.version}` : i18n.t('app.brandSubtitle')}
          </p>
        </div>
      </a>

      <!-- Navigation -->
      <nav class="mt-4 flex-1 space-y-0.5" aria-label={i18n.t('nav.primaryAria')}>
        {#each navItems as item (item.href)}
          {@const active = isActive(item.href, item.exact, $page.url.pathname)}
          {@const Icon = item.icon}
          <a
            href={item.href}
            aria-current={active ? 'page' : undefined}
            class="flex items-center gap-2.5 rounded-xl px-2.5 py-2 text-[13px] font-medium transition-all duration-150 {active
              ? 'bg-zinc-950 text-zinc-50 shadow-xs dark:bg-zinc-100 dark:text-zinc-950'
              : 'text-zinc-600 hover:bg-zinc-950/[0.05] hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-white/[0.06] dark:hover:text-zinc-100'}"
          >
            <Icon class="h-4 w-4 shrink-0" strokeWidth={active ? 2 : 1.75} />
            <span>{i18n.t(item.labelKey)}</span>
          </a>
        {/each}
      </nav>

      <!-- Footer user card -->
      <div class="mt-3 space-y-2 border-t border-zinc-200/70 pt-3 dark:border-white/[0.08]">
        <a
          href="/account"
          class="flex items-center gap-2 rounded-xl px-2.5 py-1.5 text-xs font-medium text-zinc-600 transition-colors hover:bg-zinc-950/[0.05] hover:text-zinc-950 dark:text-zinc-400 dark:hover:bg-white/[0.06] dark:hover:text-zinc-100"
        >
          <UserRound class="h-3.5 w-3.5" />
          <span>{i18n.t('nav.accountPortal')}</span>
        </a>

        <div class="flex items-center justify-between gap-2 rounded-xl px-2 py-1.5">
          <div class="min-w-0">
            <p class="truncate text-xs font-medium text-zinc-900 dark:text-zinc-100">
              {auth.user?.display_name || auth.user?.username || i18n.t('nav.adminFallback')}
            </p>
            <p class="truncate text-[11px] text-zinc-500 dark:text-zinc-400">
              @{auth.user?.username ?? ''}
            </p>
          </div>
          <button
            type="button"
            onclick={() => auth.logout()}
            title={i18n.t('nav.signOut')}
            aria-label={i18n.t('nav.signOut')}
            class="btn-ghost p-1.5"
          >
            <LogOut class="h-3.5 w-3.5" />
          </button>
        </div>
      </div>
    </div>
  </aside>

  <!-- Main workspace column -->
  <div class="flex min-h-screen flex-1 flex-col lg:pl-60">
    <!-- Sticky Liquid Glass top toolbar -->
    <header class="glass-bar sticky top-0 z-20 flex h-14 items-center justify-between gap-2 px-4 lg:px-6">
      <div class="flex min-w-0 items-center gap-2.5">
        <a
          href="/admin"
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg bg-zinc-950 text-xs font-semibold text-zinc-50 lg:hidden dark:bg-zinc-100 dark:text-zinc-950"
        >
          R
        </a>
        <div class="min-w-0">
          <h1 class="truncate text-sm font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {currentTitle}
          </h1>
        </div>
      </div>

      <div class="flex shrink-0 items-center gap-1.5 sm:gap-2">
        <LanguageSwitcher />
        <ThemeSwitcher compact />
        <a
          href="/account"
          title={i18n.t('nav.accountPortal')}
          aria-label={i18n.t('nav.accountPortal')}
          class="btn-ghost p-1.5 lg:hidden"
        >
          <UserRound class="h-4 w-4" />
        </a>
        <button
          type="button"
          onclick={() => auth.logout()}
          title={i18n.t('nav.signOut')}
          aria-label={i18n.t('nav.signOut')}
          class="btn-ghost p-1.5 lg:hidden"
        >
          <LogOut class="h-4 w-4" />
        </button>
      </div>
    </header>

    <!-- Page content -->
    <main class="mx-auto w-full max-w-[1360px] flex-1 px-4 pt-5 pb-24 lg:px-6 lg:pb-8">
      {@render children()}
    </main>
  </div>

  <!-- Mobile floating Liquid Glass bottom navigation bar -->
  <nav
    aria-label={i18n.t('nav.mobileAria')}
    class="fixed inset-x-3 bottom-3 z-30 lg:hidden"
    style="padding-bottom: env(safe-area-inset-bottom, 0px);"
  >
    <div class="glass-surface grid grid-cols-7 items-center rounded-2xl p-1">
      {#each navItems as item (item.href)}
        {@const active = isActive(item.href, item.exact, $page.url.pathname)}
        {@const Icon = item.icon}
        <a
          href={item.href}
          aria-current={active ? 'page' : undefined}
          class="flex flex-col items-center justify-center gap-0.5 rounded-xl py-1.5 text-[10px] font-medium transition-colors {active
            ? 'bg-zinc-950 text-zinc-50 dark:bg-zinc-100 dark:text-zinc-950'
            : 'text-zinc-600 dark:text-zinc-400'}"
        >
          <Icon class="h-4 w-4" strokeWidth={active ? 2 : 1.75} />
          <span class="truncate">{i18n.t(item.shortKey)}</span>
        </a>
      {/each}
    </div>
  </nav>
</div>

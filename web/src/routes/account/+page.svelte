<script lang="ts">
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import {
    Activity,
    ArrowLeft,
    LogOut,
    RefreshCw,
    Server,
    Smartphone,
    StopCircle,
    Tv
  } from 'lucide-svelte';
  import CopyButton from '$lib/components/CopyButton.svelte';
  import LanguageSwitcher from '$lib/components/LanguageSwitcher.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import ThemeSwitcher from '$lib/components/ThemeSwitcher.svelte';
  import { api } from '$lib/api';
  import {
    formatAuthMode,
    formatBytes,
    formatDateTime,
    formatQuotaScope,
    formatRelativeTime,
    formatTicks,
    normalizeSession,
    playbackProgressPct
  } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type { AccountAuthorizedUpstream, AccountSummaryResponse, SessionView } from '$lib/types';

  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let summary = $state<AccountSummaryResponse | null>(null);
  let terminatingId = $state<string | null>(null);

  $effect(() => {
    if (!auth.initialized || auth.bootError) return;
    if (auth.setupRequired) {
      void goto('/admin/setup', { replaceState: true });
    } else if (!auth.isAuthenticated) {
      void goto('/admin/login', { replaceState: true });
    }
  });

  async function loadSummary(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;
    try {
      summary = await api.getAccountSummary();
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('account.errorFallback');
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  onMount(() => {
    void (async () => {
      await auth.bootstrap();
      if (auth.isAuthenticated) {
        await loadSummary(false);
      }
    })();
  });

  async function handleTerminate(sess: SessionView) {
    terminatingId = sess.id;
    try {
      await api.terminateAccountSession(sess.id);
      toast.success(i18n.t('account.toastSessionTerminated'));
      await loadSummary(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('sessions.errTerminate'));
    } finally {
      terminatingId = null;
    }
  }

  function normalizeUpstreamCard(u: AccountAuthorizedUpstream) {
    return {
      key: u.id || u.upstream_id || u.upstream?.id || u.name || Math.random().toString(36),
      name: u.name || u.upstream_name || u.upstream?.name || u.upstream_id || i18n.t('common.upstream'),
      status: u.health_status || u.health?.status || u.status || 'unknown',
      accessMode: u.access_mode || u.permission?.access_mode || '',
      canPlayback: u.can_playback ?? u.permission?.can_playback ?? true,
      enabled: (u.enabled ?? u.permission?.enabled ?? true) && (u.upstream?.enabled ?? true),
      latencyMs: u.latency_ms ?? u.health?.latency_ms ?? 0,
      accountLabel: u.account_label || u.account?.label || ''
    };
  }

  const endpointUrl = $derived.by(() => {
    const raw = summary?.emby_endpoint || summary?.public_url || auth.embyEndpoint || auth.publicUrl;
    if (raw) return raw.replace(/\/+$/, '');
    if (typeof window !== 'undefined') return window.location.origin;
    return '';
  });

  const activeSessions = $derived(
    (summary?.active_sessions ?? []).map((s) => normalizeSession(s))
  );
  const authorizedUpstreams = $derived(
    (summary?.authorized_upstreams ?? []).map((u) => normalizeUpstreamCard(u))
  );
  const devices = $derived(summary?.devices ?? []);
</script>

<div class="min-h-screen bg-[#f6f7f9] text-zinc-950 dark:bg-[#09090b] dark:text-zinc-50">
  <!-- Floating Liquid Glass Header -->
  <header class="glass-bar sticky top-0 z-20">
    <div class="mx-auto flex h-14 max-w-5xl items-center justify-between gap-2 px-4 sm:px-6">
      <div class="flex min-w-0 items-center gap-2.5">
        <div
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg bg-zinc-950 text-xs font-semibold text-zinc-50 dark:bg-zinc-100 dark:text-zinc-950"
        >
          R
        </div>
        <div class="min-w-0">
          <p class="truncate text-sm font-semibold tracking-tight">
            {auth.serverName || 'Relay'}
          </p>
          <p class="truncate text-[11px] text-zinc-500 dark:text-zinc-400">
            {i18n.t('account.portalSubtitle')}
          </p>
        </div>
      </div>

      <div class="flex shrink-0 items-center gap-1.5 sm:gap-2">
        {#if auth.isAdmin}
          <a href="/admin" class="btn-secondary px-2.5 py-1.5 text-xs">
            <ArrowLeft class="h-3.5 w-3.5" />
            <span class="hidden sm:inline">{i18n.t('nav.adminConsole')}</span>
          </a>
        {/if}
        <LanguageSwitcher />
        <ThemeSwitcher compact />
        <button
          type="button"
          class="btn-ghost p-1.5"
          title={i18n.t('nav.signOut')}
          aria-label={i18n.t('nav.signOut')}
          onclick={() => auth.logout()}
        >
          <LogOut class="h-4 w-4" />
        </button>
      </div>
    </div>
  </header>

  <main class="mx-auto max-w-5xl space-y-5 px-4 py-6 sm:px-6">
    {#if auth.bootError}
      <div class="surface-card">
        <StatePanel
          state="error"
          title={i18n.t('boot.connectError')}
          description={auth.bootError}
          onRetry={async () => {
            await auth.bootstrap(true);
            if (auth.isAuthenticated) await loadSummary(false);
          }}
        />
      </div>
    {:else if !auth.initialized || (loading && !summary)}
      <div class="surface-card">
        <StatePanel
          state="loading"
          title={i18n.t('account.loadingTitle')}
          description={i18n.t('account.loadingDesc')}
        />
      </div>
    {:else if errorMsg && !summary}
      <div class="surface-card">
        <StatePanel
          state="error"
          title={i18n.t('account.errorTitle')}
          description={errorMsg}
          onRetry={() => loadSummary(false)}
        />
      </div>
    {:else if summary}
      <!-- Welcome + Refresh -->
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {summary.user.display_name || summary.user.username}
          </h1>
          <p class="tnum mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('account.quotasLine', {
              username: summary.user.username,
              sessions: summary.user.max_concurrent_sessions,
              devices: summary.user.max_devices,
              scope: formatQuotaScope('local_tracked')
            })}
          </p>
        </div>

        <button
          type="button"
          class="btn-secondary"
          disabled={refreshing}
          onclick={() => loadSummary(true)}
        >
          <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
          <span>{i18n.t('common.refresh')}</span>
        </button>
      </div>

      <!-- Emby Endpoint Card -->
      <section class="surface-card p-5">
        <div class="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
          <Tv class="h-3.5 w-3.5" />
          <span>{i18n.t('account.endpointTitle')}</span>
        </div>

        <div class="mt-3 flex flex-wrap items-center gap-2 rounded-xl border border-zinc-200/80 bg-zinc-50 px-3.5 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/60">
          <code class="min-w-0 flex-1 truncate font-mono text-xs text-zinc-900 sm:text-sm dark:text-zinc-100">
            {endpointUrl || i18n.t('account.notConfigured')}
          </code>
          {#if endpointUrl}
            <CopyButton text={endpointUrl} label={i18n.t('account.copyUrl')} />
          {/if}
        </div>

        <p class="mt-2.5 text-xs leading-relaxed text-zinc-500 dark:text-zinc-400">
          {i18n.t('account.endpointHelpPrefix')} <strong>Infuse</strong>, <strong>SenPlayer</strong>, <strong>VidHub</strong>, <strong>Fileball</strong>{i18n.t('account.endpointHelpMid')}<code class="font-mono text-zinc-700 dark:text-zinc-300">{summary.user.username}</code>{i18n.t('account.endpointHelpSuffix')}
        </p>
      </section>

      <!-- Authorized Upstreams -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <Server class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('account.authorizedUpstreams', { count: authorizedUpstreams.length })}
            </h2>
          </div>
        </div>

        {#if authorizedUpstreams.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('account.noUpstreamsTitle')}
            description={i18n.t('account.noUpstreamsDesc')}
          />
        {:else}
          <div class="grid grid-cols-1 gap-px bg-zinc-200/70 sm:grid-cols-2 dark:bg-zinc-800">
            {#each authorizedUpstreams as up (up.key)}
              <div class="flex items-start justify-between gap-3 bg-white p-4 dark:bg-[#111114]">
                <div class="min-w-0">
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                      {up.name}
                    </span>
                    <StatusBadge status={up.enabled ? up.status : 'disabled'} />
                  </div>
                  <p class="mt-1 text-xs text-zinc-500 dark:text-zinc-400">
                    {#if up.accessMode}
                      {formatAuthMode(up.accessMode)} ·
                    {/if}
                    {i18n.t('account.playbackLabel', {
                      status: up.canPlayback ? i18n.t('common.allowed') : i18n.t('common.readOnly')
                    })}
                    {#if up.accountLabel}
                      · {up.accountLabel}
                    {/if}
                  </p>
                </div>
                {#if up.latencyMs > 0}
                  <span class="tnum shrink-0 font-mono text-xs text-zinc-500 dark:text-zinc-400">
                    {up.latencyMs} ms
                  </span>
                {/if}
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- Active Playback Sessions -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <Activity class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('account.activeSessions', { count: activeSessions.length })}
            </h2>
          </div>
        </div>

        {#if activeSessions.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('account.noActiveSessionsTitle')}
            description={i18n.t('account.noActiveSessionsDesc')}
          />
        {:else}
          <div class="divide-y divide-zinc-200/70 dark:divide-zinc-800">
            {#each activeSessions as sess (sess.id)}
              {@const pct = playbackProgressPct(sess.position_ticks, sess.runtime_ticks)}
              <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5">
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <p class="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                      {sess.item_title || sess.virtual_item_id}
                    </p>
                    <StatusBadge status={sess.state} />
                  </div>
                  <p class="tnum mt-1 text-xs text-zinc-500 dark:text-zinc-400">
                    {sess.client_name || i18n.t('common.embyClient')} ({sess.device_name || sess.device_id}) · {sess.upstream_name || sess.upstream_id} · {formatBytes(sess.bytes_sent)}
                  </p>
                  <div class="tnum mt-2 flex items-center gap-2">
                    <div class="h-1.5 w-28 overflow-hidden rounded-full bg-zinc-200 dark:bg-zinc-800">
                      <div
                        class="h-full rounded-full bg-zinc-900 dark:bg-zinc-100"
                        style="width: {pct}%"
                      ></div>
                    </div>
                    <span class="font-mono text-[11px] text-zinc-600 dark:text-zinc-400">
                      {formatTicks(sess.position_ticks)} / {formatTicks(sess.runtime_ticks)}
                    </span>
                  </div>
                </div>

                <button
                  type="button"
                  class="btn-danger"
                  disabled={terminatingId === sess.id}
                  onclick={() => handleTerminate(sess)}
                >
                  <StopCircle class="h-3.5 w-3.5" />
                  <span>
                    {terminatingId === sess.id
                      ? i18n.t('sessions.stopping')
                      : i18n.t('sessions.terminate')}
                  </span>
                </button>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- Registered Devices -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <Smartphone class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('account.yourDevices', { count: devices.length })}
            </h2>
          </div>
        </div>

        {#if devices.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('account.noDevicesTitle')}
            description={i18n.t('account.noDevicesDesc')}
          />
        {:else}
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
                <tr>
                  <th class="px-4 py-2.5">{i18n.t('account.colDevice')}</th>
                  <th class="px-4 py-2.5">{i18n.t('account.colClient')}</th>
                  <th class="px-4 py-2.5">{i18n.t('account.colLastSeen')}</th>
                  <th class="px-4 py-2.5">{i18n.t('account.colStatus')}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
                {#each devices as dev (dev.id)}
                  <tr class="hover:bg-zinc-50/70 dark:hover:bg-zinc-900/40">
                    <td class="px-4 py-2.5 font-medium text-zinc-900 dark:text-zinc-100">
                      {dev.device_name || i18n.t('common.unnamedDevice')}
                    </td>
                    <td class="px-4 py-2.5 text-zinc-600 dark:text-zinc-400">
                      {dev.client_name}{dev.client_version ? ` v${dev.client_version}` : ''}
                    </td>
                    <td class="tnum px-4 py-2.5 text-zinc-500 dark:text-zinc-400" title={formatDateTime(dev.last_seen_at)}>
                      {formatRelativeTime(dev.last_seen_at)}
                    </td>
                    <td class="px-4 py-2.5">
                      <StatusBadge
                        status={dev.is_blocked ? 'blocked' : 'allowed'}
                        label={dev.is_blocked ? i18n.t('status.blocked') : i18n.t('status.allowed')}
                      />
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </section>
    {/if}
  </main>
</div>

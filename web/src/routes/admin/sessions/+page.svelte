<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import {
    Activity,
    Ban,
    CheckCircle2,
    ChevronDown,
    ChevronRight,
    RefreshCw,
    Smartphone,
    StopCircle
  } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import { api } from '$lib/api';
  import {
    formatBps,
    formatBytes,
    formatDateTime,
    formatIPForwardStatus,
    formatQuotaScope,
    formatRelativeTime,
    formatRuntimeTransport,
    formatTicks,
    normalizeSession,
    playbackProgressPct,
    sessionHttpConnections
  } from '$lib/format';

  import { i18n } from '$lib/i18n/index.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type { DeviceListItem, SessionView } from '$lib/types';

  let tab = $state<'sessions' | 'devices'>('sessions');

  // Sessions state
  let activeOnly = $state(true);
  let loadingSessions = $state(true);
  let sessionsError = $state<string | null>(null);
  let sessions = $state<SessionView[]>([]);
  let quotaScope = $state('local_tracked');
  let expandedSessionId = $state<string | null>(null);
  let terminatingId = $state<string | null>(null);

  // Devices state
  let loadingDevices = $state(false);
  let devicesError = $state<string | null>(null);
  let devices = $state<DeviceListItem[]>([]);
  let devicesLoaded = $state(false);
  let blockingDeviceId = $state<string | null>(null);

  let refreshing = $state(false);
  let pollTimer: ReturnType<typeof setInterval> | null = null;

  async function loadSessions(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loadingSessions = true;
    }
    sessionsError = null;
    try {
      const res = await api.listSessions(activeOnly);
      sessions = (res.items ?? []).map((s) => normalizeSession(s));
      quotaScope = res.quota_scope || 'local_tracked';
    } catch (err) {
      sessionsError = err instanceof Error ? err.message : i18n.t('sessions.errorFallback');
    } finally {
      loadingSessions = false;
      refreshing = false;
    }
  }

  async function loadDevices(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loadingDevices = true;
    }
    devicesError = null;
    try {
      const res = await api.listDevices();
      devices = res.items ?? [];
      devicesLoaded = true;
    } catch (err) {
      devicesError = err instanceof Error ? err.message : i18n.t('sessions.devicesErrorFallback');
    } finally {
      loadingDevices = false;
      refreshing = false;
    }
  }

  function switchTab(next: 'sessions' | 'devices') {
    tab = next;
    if (next === 'devices' && !devicesLoaded) {
      void loadDevices(false);
    }
  }

  function toggleActiveFilter(nextActiveOnly: boolean) {
    activeOnly = nextActiveOnly;
    void loadSessions(false);
  }

  async function handleTerminate(sess: SessionView) {
    terminatingId = sess.id;
    try {
      await api.terminateSession(sess.id);
      toast.success(i18n.t('sessions.toastTerminated', { title: sess.item_title || sess.id }));
      await loadSessions(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('sessions.errTerminate'));
    } finally {
      terminatingId = null;
    }
  }

  async function handleToggleBlock(item: DeviceListItem) {
    blockingDeviceId = item.device.id;
    const nextBlocked = !item.device.is_blocked;
    const deviceLabel = item.device.device_name || item.device.client_name;
    try {
      await api.setDeviceBlocked(item.device.id, nextBlocked);
      toast.success(
        nextBlocked
          ? i18n.t('sessions.toastBlocked', { name: deviceLabel })
          : i18n.t('sessions.toastUnblocked', { name: deviceLabel })
      );
      await loadDevices(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('sessions.errBlock'));
    } finally {
      blockingDeviceId = null;
    }
  }

  onMount(() => {
    void loadSessions(false);
    pollTimer = setInterval(() => {
      if (document.visibilityState === 'visible' && tab === 'sessions') {
        void loadSessions(true);
      }
    }, 15_000);
  });

  onDestroy(() => {
    if (pollTimer) clearInterval(pollTimer);
  });
</script>

<div class="space-y-5">
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <div class="flex flex-wrap items-center gap-2">
        <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {i18n.t('sessions.title')}
        </h2>
        <span
          class="inline-flex items-center rounded-full border border-zinc-200/80 bg-white px-2 py-0.5 text-[11px] font-medium text-zinc-600 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-400"
        >
          {i18n.t('overview.quotaScope', { scope: formatQuotaScope(quotaScope) })}
        </span>
      </div>
      <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
        {i18n.t('sessions.subtitle')}
      </p>
    </div>

    <div class="flex flex-wrap items-center gap-2">
      <!-- Liquid Glass segmented tab switcher -->
      <div class="glass-pill inline-flex rounded-xl p-1 text-xs font-medium">
        <button
          type="button"
          onclick={() => switchTab('sessions')}
          class="inline-flex cursor-pointer items-center gap-1.5 rounded-lg px-3 py-1 transition-all {tab ===
          'sessions'
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
        >
          <Activity class="h-3.5 w-3.5" />
          <span>{i18n.t('sessions.tabSessions')}</span>
        </button>
        <button
          type="button"
          onclick={() => switchTab('devices')}
          class="inline-flex cursor-pointer items-center gap-1.5 rounded-lg px-3 py-1 transition-all {tab ===
          'devices'
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
        >
          <Smartphone class="h-3.5 w-3.5" />
          <span>{i18n.t('sessions.tabDevices')}</span>
        </button>
      </div>

      <button
        type="button"
        class="btn-secondary"
        disabled={refreshing || loadingSessions || loadingDevices}
        onclick={() => (tab === 'sessions' ? loadSessions(true) : loadDevices(true))}
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
        <span>{i18n.t('common.refresh')}</span>
      </button>
    </div>
  </div>

  {#if tab === 'sessions'}
    <!-- Active / All filter bar -->
    <div class="flex flex-wrap items-center justify-between gap-2">
      <div class="glass-pill inline-flex rounded-lg p-0.5 text-xs font-medium">
        <button
          type="button"
          onclick={() => toggleActiveFilter(true)}
          class="cursor-pointer rounded-md px-2.5 py-1 transition-all {activeOnly
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-500 dark:text-zinc-400'}"
        >
          {i18n.t('sessions.filterActive')}
        </button>
        <button
          type="button"
          onclick={() => toggleActiveFilter(false)}
          class="cursor-pointer rounded-md px-2.5 py-1 transition-all {!activeOnly
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-500 dark:text-zinc-400'}"
        >
          {i18n.t('sessions.filterAll')}
        </button>
      </div>
      <p class="tnum text-xs text-zinc-500 dark:text-zinc-400">
        {sessions.length === 1
          ? i18n.t('sessions.countOne')
          : i18n.t('sessions.countMany', { count: sessions.length })}
      </p>
    </div>

    <div class="surface-card overflow-hidden">
      {#if loadingSessions && sessions.length === 0}
        <StatePanel
          state="loading"
          title={i18n.t('sessions.loadingTitle')}
          description={i18n.t('sessions.loadingDesc')}
        />
      {:else if sessionsError && sessions.length === 0}
        <StatePanel
          state="error"
          title={i18n.t('sessions.errorTitle')}
          description={sessionsError}
          onRetry={() => loadSessions(false)}
        />
      {:else if sessions.length === 0}
        <StatePanel
          state="empty"
          title={activeOnly ? i18n.t('sessions.emptyActive') : i18n.t('sessions.emptyAll')}
          description={i18n.t('sessions.emptyDesc')}
        />
      {:else}
        <div class="divide-y divide-zinc-200/70 dark:divide-zinc-800">
          {#each sessions as sess (sess.id)}
            {@const pct = playbackProgressPct(sess.position_ticks, sess.runtime_ticks)}
            {@const httpConns = sessionHttpConnections(sess)}
            {@const isExpanded = expandedSessionId === sess.id}
            {@const canTerminate =
              sess.state === 'active' || sess.state === 'reserved' || sess.state === 'paused'}

            <div class="p-4 transition-colors hover:bg-zinc-50/60 dark:hover:bg-zinc-900/35">
              <div class="flex flex-wrap items-start justify-between gap-3">
                <div class="flex min-w-0 flex-1 items-start gap-2.5">
                  <button
                    type="button"
                    onclick={() => (expandedSessionId = isExpanded ? null : sess.id)}
                    aria-label={i18n.t('sessions.toggleDetailsAria')}
                    class="btn-ghost mt-0.5 p-1"
                  >
                    {#if isExpanded}
                      <ChevronDown class="h-4 w-4" />
                    {:else}
                      <ChevronRight class="h-4 w-4" />
                    {/if}
                  </button>

                  <div class="min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2">
                      <p class="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                        {sess.item_title || sess.virtual_item_id}
                      </p>
                      <StatusBadge status={sess.state} />
                      <StatusBadge status={sess.transport_mode || 'proxy'} showDot={false} />
                      <StatusBadge
                        status={sess.ip_forward_status || 'not_applicable'}
                        label={i18n.t('sessions.ipBadge', {
                          status: formatIPForwardStatus(sess.ip_forward_status)
                        })}
                      />
                    </div>

                    <div class="tnum mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-zinc-500 dark:text-zinc-400">
                      <span class="font-medium text-zinc-700 dark:text-zinc-300">
                        {sess.username || sess.user_id}
                      </span>
                      <span>·</span>
                      <span>{sess.client_name || i18n.t('common.embyClient')} ({sess.device_name || sess.device_id})</span>
                      <span>·</span>
                      <span>
                        {i18n.t('sessions.upstreamPrefix')}
                        <strong class="font-medium text-zinc-700 dark:text-zinc-300">
                          {sess.upstream_name || sess.upstream_id}
                        </strong>
                      </span>
                      <span>·</span>
                      <span class="font-mono text-[11px]">{sess.play_method}{sess.stream_container ? ` / ${sess.stream_container}` : ''}</span>
                    </div>

                    <!-- Progress & Telemetry row -->
                    <div class="tnum mt-2.5 flex flex-wrap items-center gap-x-5 gap-y-2 text-xs">
                      <div class="flex items-center gap-2">
                        <div class="h-1.5 w-28 overflow-hidden rounded-full bg-zinc-200 dark:bg-zinc-800">
                          <div
                            class="h-full rounded-full bg-zinc-900 dark:bg-zinc-100"
                            style="width: {pct}%"
                          ></div>
                        </div>
                        <span class="font-mono text-[11px] text-zinc-600 dark:text-zinc-300">
                          {formatTicks(sess.position_ticks)} / {formatTicks(sess.runtime_ticks)} ({pct}%)
                        </span>
                      </div>

                      <span class="font-mono text-[11px] text-zinc-600 dark:text-zinc-300">
                        {i18n.t('sessions.httpConnsLabel')} <strong>{httpConns}</strong>
                      </span>
                      <span class="font-mono text-[11px] text-zinc-600 dark:text-zinc-300">
                        {i18n.t('sessions.sentLabel', { size: formatBytes(sess.bytes_sent) })}
                      </span>
                      {#if sess.bitrate > 0}
                        <span class="font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                          {formatBps(sess.bitrate)}
                        </span>
                      {/if}
                      <span class="text-[11px] text-zinc-500 dark:text-zinc-400">
                        {i18n.t('sessions.heartbeat', { time: formatRelativeTime(sess.last_heartbeat_at) })}
                      </span>
                    </div>

                    {#if sess.route_reason}
                      <p class="mt-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                        {i18n.t('sessions.routeReason')}
                        <span class="font-mono text-zinc-700 dark:text-zinc-300">{sess.route_reason}</span>
                      </p>
                    {/if}
                    {#if sess.fallback_reason}
                      <p class="mt-1 text-[11px] text-amber-600 dark:text-amber-400">
                        {i18n.t('sessions.kvFallbackReason')}:
                        <span class="font-mono">{sess.fallback_reason}</span>
                      </p>
                    {/if}
                  </div>
                </div>

                {#if canTerminate}
                  <button
                    type="button"
                    class="btn-danger shrink-0"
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
                {/if}
              </div>

              <!-- Expanded 5-Field IP & Session Binding Details -->
              {#if isExpanded}
                <div class="mt-3.5 ml-8 grid grid-cols-1 gap-px overflow-hidden rounded-xl border border-zinc-200/80 bg-zinc-200/70 sm:grid-cols-2 lg:grid-cols-4 dark:border-zinc-800 dark:bg-zinc-800">
                  {#each [
                    { id: 'transport_mode', label: i18n.t('sessions.kvTransportMode'), value: formatRuntimeTransport(sess.transport_mode) },

                    { id: 'transport_reason', label: i18n.t('sessions.kvTransportReason'), value: sess.transport_reason || '—' },
                    { id: 'fallback_reason', label: i18n.t('sessions.kvFallbackReason'), value: sess.fallback_reason || '—' },
                    { id: 'client_real', label: i18n.t('sessions.kvClientRealIp'), value: sess.client_real_ip },
                    { id: 'relay_in', label: i18n.t('sessions.kvRelayInboundIp'), value: sess.relay_inbound_ip },
                    { id: 'relay_out', label: i18n.t('sessions.kvRelayOutboundIp'), value: sess.relay_outbound_ip },
                    { id: 'fwd', label: i18n.t('sessions.kvForwardedClientIp'), value: sess.forwarded_client_ip },
                    { id: 'psid', label: i18n.t('sessions.kvPlaySessionId'), value: sess.id },
                    { id: 'vms', label: i18n.t('sessions.kvVirtualMediaSource'), value: sess.virtual_media_source_id },
                    { id: 'started', label: i18n.t('sessions.kvStartedAt'), value: formatDateTime(sess.started_at) },
                    { id: 'ipf_status', label: i18n.t('sessions.kvIpForwardStatus'), value: formatIPForwardStatus(sess.ip_forward_status) }
                  ] as kv (kv.id)}
                    <div class="bg-white px-3 py-2 dark:bg-[#111114]">
                      <p class="text-[10px] uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                        {kv.label}
                      </p>
                      <p class="tnum mt-0.5 truncate font-mono text-[11px] text-zinc-800 dark:text-zinc-200" title={kv.value || '—'}>
                        {kv.value || '—'}
                      </p>
                    </div>
                  {/each}
                </div>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </div>
  {:else}
    <!-- Registered Devices Tab -->
    <div class="surface-card overflow-hidden">
      {#if loadingDevices && devices.length === 0}
        <StatePanel
          state="loading"
          title={i18n.t('sessions.devicesLoadingTitle')}
          description={i18n.t('sessions.devicesLoadingDesc')}
        />
      {:else if devicesError && devices.length === 0}
        <StatePanel
          state="error"
          title={i18n.t('sessions.devicesErrorTitle')}
          description={devicesError}
          onRetry={() => loadDevices(false)}
        />
      {:else if devices.length === 0}
        <StatePanel
          state="empty"
          title={i18n.t('sessions.devicesEmptyTitle')}
          description={i18n.t('sessions.devicesEmptyDesc')}
        />
      {:else}
        <div class="overflow-x-auto">
          <table class="w-full text-left text-xs">
            <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
              <tr>
                <th class="px-4 py-2.5">{i18n.t('sessions.colDeviceClient')}</th>
                <th class="px-4 py-2.5">{i18n.t('sessions.colUser')}</th>
                <th class="px-4 py-2.5">{i18n.t('sessions.colLastIpSeen')}</th>
                <th class="px-4 py-2.5">{i18n.t('sessions.colUpstreamAuths')}</th>
                <th class="px-4 py-2.5">{i18n.t('sessions.colStatus')}</th>
                <th class="px-4 py-2.5 text-right">{i18n.t('sessions.colAction')}</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
              {#each devices as item (item.device.id)}
                <tr class="hover:bg-zinc-50/70 dark:hover:bg-zinc-900/40">
                  <td class="px-4 py-3">
                    <p class="font-medium text-zinc-950 dark:text-zinc-50">
                      {item.device.device_name || i18n.t('common.unnamedDevice')}
                    </p>
                    <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
                      {item.device.client_name}{item.device.client_version ? ` v${item.device.client_version}` : ''}
                    </p>
                    <p class="mt-0.5 max-w-[200px] truncate font-mono text-[10px] text-zinc-400 dark:text-zinc-500" title={item.device.client_device_id}>
                      {item.device.client_device_id}
                    </p>
                  </td>
                  <td class="px-4 py-3 text-zinc-700 dark:text-zinc-300">
                    {item.device.username || item.device.user_id}
                  </td>
                  <td class="tnum px-4 py-3">
                    <p class="font-mono text-[11px] text-zinc-800 dark:text-zinc-200">
                      {item.device.last_real_ip || item.device.last_inbound_ip || '—'}
                    </p>
                    <p class="text-[11px] text-zinc-500 dark:text-zinc-400" title={formatDateTime(item.device.last_seen_at)}>
                      {formatRelativeTime(item.device.last_seen_at)}
                    </p>
                  </td>
                  <td class="px-4 py-3">
                    {#if !item.authorizations || item.authorizations.length === 0}
                      <span class="text-[11px] text-zinc-400 dark:text-zinc-500">
                        {i18n.t('sessions.noneYet')}
                      </span>
                    {:else}
                      <div class="space-y-1.5">
                        {#each item.authorizations as authRow (authRow.id)}
                          <div class="flex flex-wrap items-center gap-1.5">
                            <StatusBadge status={authRow.status} />
                            <span class="font-mono text-[11px] text-zinc-600 dark:text-zinc-400">
                              {authRow.upstream_device_name || authRow.upstream_device_id}
                            </span>
                            {#if authRow.last_error}
                              <span class="break-words text-[11px] text-rose-600 dark:text-rose-400">
                                ({authRow.last_error})
                              </span>
                            {/if}
                          </div>
                        {/each}
                      </div>
                    {/if}
                  </td>
                  <td class="px-4 py-3">
                    <StatusBadge
                      status={item.device.is_blocked ? 'blocked' : 'allowed'}
                      label={item.device.is_blocked ? i18n.t('status.blocked') : i18n.t('status.allowed')}
                    />
                  </td>
                  <td class="px-4 py-3 text-right">
                    <button
                      type="button"
                      class={item.device.is_blocked ? 'btn-secondary px-2.5 py-1 text-xs' : 'btn-danger px-2.5 py-1 text-xs'}
                      disabled={blockingDeviceId === item.device.id}
                      onclick={() => handleToggleBlock(item)}
                    >
                      {#if item.device.is_blocked}
                        <CheckCircle2 class="h-3.5 w-3.5" />
                        <span>{i18n.t('sessions.unblock')}</span>
                      {:else}
                        <Ban class="h-3.5 w-3.5" />
                        <span>{i18n.t('sessions.block')}</span>
                      {/if}
                    </button>
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </div>
  {/if}
</div>

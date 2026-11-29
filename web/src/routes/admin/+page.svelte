<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import {
    Activity,
    ArrowDownRight,
    ArrowUpRight,
    Clock,
    HardDrive,
    Radio,
    RefreshCw,
    Server,
    Smartphone
  } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import { api, subscribeLiveStats, type StatsSubscription } from '$lib/api';
  import {
    formatBps,
    formatBytes,
    formatCategory,
    formatDateTime,
    formatQuotaScope,
    formatRelativeTime,
    formatTicks,
    formatUptime,
    normalizeSession,
    playbackProgressPct,
    sessionHttpConnections
  } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { LiveStatsEvent, OverviewResponse } from '$lib/types';

  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let overview = $state<OverviewResponse | null>(null);

  let sseState = $state<'connecting' | 'open' | 'error'>('connecting');
  let liveStats = $state<LiveStatsEvent | null>(null);
  let sub: StatsSubscription | null = null;
  let pollTimer: ReturnType<typeof setInterval> | null = null;

  async function loadOverview(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;
    try {
      overview = await api.getOverview();
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('overview.errorFallback');
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  onMount(() => {
    void loadOverview(false);
    sub = subscribeLiveStats(
      (ev) => {
        liveStats = ev;
      },
      (status) => {
        sseState = status;
      }
    );
    pollTimer = setInterval(() => {
      if (document.visibilityState === 'visible') {
        void loadOverview(true);
      }
    }, 30_000);
  });

  onDestroy(() => {
    sub?.close();
    if (pollTimer) clearInterval(pollTimer);
  });

  const activeSessions = $derived(liveStats?.active_sessions ?? overview?.active_sessions ?? 0);
  const activeHttpConns = $derived(
    liveStats?.active_http_connections ?? overview?.active_http_connections ?? 0
  );
  const currentInBps = $derived(liveStats?.current_in_bps ?? overview?.current_in_bps ?? 0);
  const currentOutBps = $derived(liveStats?.current_out_bps ?? overview?.current_out_bps ?? 0);
  const recentSessions = $derived(
    (overview?.recent_sessions ?? []).map((s) => normalizeSession(s))
  );
  const recentLogs = $derived(overview?.recent_logs ?? []);
</script>

<div class="space-y-5">
  <!-- Header row -->
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <div class="flex flex-wrap items-center gap-2">
        <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {i18n.t('overview.title')}
        </h2>
        <span
          class="inline-flex items-center gap-1.5 rounded-full border border-zinc-200/80 bg-white px-2 py-0.5 text-[11px] font-medium text-zinc-600 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-400"
          title={i18n.t('overview.quotaScopeTitle')}
        >
          {i18n.t('overview.quotaScope', { scope: formatQuotaScope(overview?.quota_scope) })}
        </span>
      </div>
      <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
        {i18n.t('overview.subtitle')}
      </p>
    </div>

    <div class="flex items-center gap-2">
      <span
        class="glass-pill inline-flex items-center gap-1.5 rounded-full px-2.5 py-1 text-[11px] font-medium text-zinc-600 dark:text-zinc-300"
      >
        <span
          class="h-1.5 w-1.5 rounded-full {sseState === 'open'
            ? 'bg-emerald-500'
            : sseState === 'connecting'
              ? 'bg-amber-500'
              : 'bg-zinc-400'}"
        ></span>
        <span>
          {sseState === 'open'
            ? i18n.t('overview.sseLive')
            : sseState === 'connecting'
              ? i18n.t('overview.sseConnecting')
              : i18n.t('overview.ssePolling')}
        </span>
      </span>

      <button
        type="button"
        class="btn-secondary"
        disabled={loading || refreshing}
        onclick={() => loadOverview(true)}
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
        <span>{i18n.t('common.refresh')}</span>
      </button>
    </div>
  </div>

  {#if loading && !overview}
    <div class="surface-card">
      <StatePanel
        state="loading"
        title={i18n.t('overview.loadingTitle')}
        description={i18n.t('overview.loadingDesc')}
      />
    </div>
  {:else if errorMsg && !overview}
    <div class="surface-card">
      <StatePanel
        state="error"
        title={i18n.t('overview.errorTitle')}
        description={errorMsg}
        onRetry={() => loadOverview(false)}
      />
    </div>
  {:else if overview}
    <!-- Live SSE Stats Bar -->
    <section class="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
      <!-- Concurrency: Active Playback Sessions vs HTTP Connections -->
      <div class="surface-card p-4">
        <div class="flex items-center justify-between text-xs text-zinc-500 dark:text-zinc-400">
          <span>{i18n.t('overview.activeSessions')}</span>
          <Activity class="h-3.5 w-3.5" />
        </div>
        <div class="tnum mt-2 flex items-baseline gap-2">
          <span class="text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {activeSessions}
          </span>
          <span class="text-xs text-zinc-500 dark:text-zinc-400">
            {activeHttpConns === 1
              ? i18n.t('overview.httpConnOne', { count: activeHttpConns })
              : i18n.t('overview.httpConnMany', { count: activeHttpConns })}
          </span>
        </div>
        <p class="mt-2 text-[11px] text-zinc-500 dark:text-zinc-400">
          {i18n.t('overview.rangeShareHint')}
        </p>
      </div>

      <!-- Live Throughput -->
      <div class="surface-card p-4">
        <div class="flex items-center justify-between text-xs text-zinc-500 dark:text-zinc-400">
          <span>{i18n.t('overview.liveThroughput')}</span>
          <Radio class="h-3.5 w-3.5" />
        </div>
        <div class="tnum mt-2 space-y-1">
          <div class="flex items-center justify-between text-sm">
            <span class="inline-flex items-center gap-1 text-xs text-zinc-500 dark:text-zinc-400">
              <ArrowUpRight class="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
              {i18n.t('overview.outbound')}
            </span>
            <span class="font-mono font-semibold text-zinc-950 dark:text-zinc-50">
              {formatBps(currentOutBps)}
            </span>
          </div>
          <div class="flex items-center justify-between text-sm">
            <span class="inline-flex items-center gap-1 text-xs text-zinc-500 dark:text-zinc-400">
              <ArrowDownRight class="h-3.5 w-3.5 text-zinc-500 dark:text-zinc-400" />
              {i18n.t('overview.inbound')}
            </span>
            <span class="font-mono font-medium text-zinc-700 dark:text-zinc-300">
              {formatBps(currentInBps)}
            </span>
          </div>
        </div>
        <p class="tnum mt-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">
          {liveStats?.timestamp
            ? i18n.t('overview.updatedAt', { time: formatRelativeTime(liveStats.timestamp) })
            : i18n.t('overview.liveStream')}
        </p>
      </div>

      <!-- Upstreams Health -->
      <div class="surface-card p-4">
        <div class="flex items-center justify-between text-xs text-zinc-500 dark:text-zinc-400">
          <span>{i18n.t('overview.upstreams')}</span>
          <Server class="h-3.5 w-3.5" />
        </div>
        <div class="tnum mt-2 flex items-baseline gap-2">
          <span class="text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {overview.upstreams_online}
          </span>
          <span class="text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('overview.ofTotalOnline', { total: overview.upstreams_total })}
          </span>
        </div>
        <div class="tnum mt-2 flex items-center gap-3 text-[11px]">
          <span class="text-amber-600 dark:text-amber-400">
            {i18n.t('overview.degradedCount', { count: overview.upstreams_degraded })}
          </span>
          <span class="text-rose-600 dark:text-rose-400">
            {i18n.t('overview.offlineCount', { count: overview.upstreams_offline })}
          </span>
        </div>
      </div>

      <!-- Devices & Uptime -->
      <div class="surface-card p-4">
        <div class="flex items-center justify-between text-xs text-zinc-500 dark:text-zinc-400">
          <span>{i18n.t('overview.registeredDevices')}</span>
          <Smartphone class="h-3.5 w-3.5" />
        </div>
        <div class="tnum mt-2 flex items-baseline gap-2">
          <span class="text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {overview.registered_devices}
          </span>
          <span class="text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('overview.onlineDevices', { count: overview.online_devices })}
          </span>
        </div>
        <p class="tnum mt-2 inline-flex items-center gap-1 text-[11px] text-zinc-500 dark:text-zinc-400">
          <Clock class="h-3 w-3" />
          {i18n.t('overview.uptime', { uptime: formatUptime(overview.uptime_seconds) })}
        </p>
      </div>
    </section>

    <!-- Traffic Totals Strip -->
    <section class="surface-card grid grid-cols-1 divide-y divide-zinc-200/70 sm:grid-cols-2 sm:divide-x sm:divide-y-0 dark:divide-zinc-800">
      <div class="flex items-center justify-between gap-4 px-4 py-3.5">
        <div class="flex items-center gap-2.5">
          <HardDrive class="h-4 w-4 text-zinc-400" />
          <div>
            <p class="text-xs font-medium text-zinc-900 dark:text-zinc-100">
              {i18n.t('overview.todayTraffic')}
            </p>
            <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('overview.todayTrafficDesc')}
            </p>
          </div>
        </div>
        <div class="tnum text-right font-mono text-xs">
          <div class="font-medium text-zinc-900 dark:text-zinc-100">
            {i18n.t('overview.trafficOut', { size: formatBytes(overview.today_bytes_out) })}
          </div>
          <div class="text-zinc-500 dark:text-zinc-400">
            {i18n.t('overview.trafficIn', { size: formatBytes(overview.today_bytes_in) })}
          </div>
        </div>
      </div>

      <div class="flex items-center justify-between gap-4 px-4 py-3.5">
        <div class="flex items-center gap-2.5">
          <HardDrive class="h-4 w-4 text-zinc-400" />
          <div>
            <p class="text-xs font-medium text-zinc-900 dark:text-zinc-100">
              {i18n.t('overview.monthlyTraffic')}
            </p>
            <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('overview.monthlyTrafficDesc')}
            </p>
          </div>
        </div>
        <div class="tnum text-right font-mono text-xs">
          <div class="font-medium text-zinc-900 dark:text-zinc-100">
            {i18n.t('overview.trafficOut', { size: formatBytes(overview.month_bytes_out) })}
          </div>
          <div class="text-zinc-500 dark:text-zinc-400">
            {i18n.t('overview.trafficIn', { size: formatBytes(overview.month_bytes_in) })}
          </div>
        </div>
      </div>
    </section>

    <!-- Recent Sessions & Recent Audit Logs -->
    <div class="grid grid-cols-1 gap-5 xl:grid-cols-12">
      <!-- Recent Sessions -->
      <section class="surface-card overflow-hidden xl:col-span-7">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div>
            <h3 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('overview.recentSessions')}
            </h3>
            <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('overview.recentSessionsDesc')}
            </p>
          </div>
          <a href="/admin/sessions" class="btn-ghost text-xs">{i18n.t('overview.viewAll')}</a>
        </div>

        {#if recentSessions.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('overview.noActiveSessions')}
            description={i18n.t('overview.noActiveSessionsDesc')}
          />
        {:else}
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
                <tr>
                  <th class="px-4 py-2.5">{i18n.t('overview.colMediaUser')}</th>
                  <th class="px-4 py-2.5">{i18n.t('overview.colUpstream')}</th>
                  <th class="px-4 py-2.5">{i18n.t('overview.colProgress')}</th>
                  <th class="px-4 py-2.5">{i18n.t('overview.colState')}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
                {#each recentSessions as sess (sess.id)}
                  {@const pct = playbackProgressPct(sess.position_ticks, sess.runtime_ticks)}
                  <tr class="hover:bg-zinc-50/70 dark:hover:bg-zinc-900/40">
                    <td class="px-4 py-2.5">
                      <p class="max-w-[220px] truncate font-medium text-zinc-900 dark:text-zinc-100">
                        {sess.item_title || sess.virtual_item_id}
                      </p>
                      <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
                        {sess.username || sess.user_id} · {sess.client_name || sess.device_name || i18n.t('common.client')}
                      </p>
                    </td>
                    <td class="px-4 py-2.5">
                      <p class="text-zinc-800 dark:text-zinc-200">
                        {sess.upstream_name || sess.upstream_id}
                      </p>
                      <p class="tnum font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                        {i18n.t('overview.httpAndBytes', {
                          count: sessionHttpConnections(sess),
                          bytes: formatBytes(sess.bytes_sent)
                        })}
                      </p>
                    </td>
                    <td class="px-4 py-2.5">
                      <div class="tnum font-mono text-[11px] text-zinc-700 dark:text-zinc-300">
                        {formatTicks(sess.position_ticks)} / {formatTicks(sess.runtime_ticks)}
                      </div>
                      <div class="mt-1 h-1 w-24 overflow-hidden rounded-full bg-zinc-200 dark:bg-zinc-800">
                        <div
                          class="h-full rounded-full bg-zinc-900 dark:bg-zinc-200"
                          style="width: {pct}%"
                        ></div>
                      </div>
                    </td>
                    <td class="px-4 py-2.5">
                      <StatusBadge status={sess.state} />
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </section>

      <!-- Recent Audit Alerts / Logs -->
      <section class="surface-card overflow-hidden xl:col-span-5">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div>
            <h3 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('overview.recentLogs')}
            </h3>
            <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('overview.recentLogsDesc')}
            </p>
          </div>
          <a href="/admin/logs" class="btn-ghost text-xs">{i18n.t('overview.viewLogs')}</a>
        </div>

        {#if recentLogs.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('overview.noRecentLogs')}
            description={i18n.t('overview.noRecentLogsDesc')}
          />
        {:else}
          <div class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
            {#each recentLogs as log (log.id)}
              <div class="px-4 py-3 text-xs">
                <div class="flex items-center justify-between gap-2">
                  <div class="flex items-center gap-1.5">
                    <StatusBadge status={log.level} />
                    <span class="rounded bg-zinc-100 px-1.5 py-0.5 text-[10px] font-medium text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                      {formatCategory(log.category)}
                    </span>
                  </div>
                  <span class="tnum text-[11px] text-zinc-400 dark:text-zinc-500" title={formatDateTime(log.created_at)}>
                    {formatRelativeTime(log.created_at)}
                  </span>
                </div>
                <p class="mt-1.5 font-medium text-zinc-900 dark:text-zinc-100">{log.action}</p>
                <p class="mt-0.5 break-words [overflow-wrap:anywhere] text-zinc-500 dark:text-zinc-400">{log.message}</p>
              </div>
            {/each}
          </div>
        {/if}
      </section>
    </div>
  {/if}
</div>

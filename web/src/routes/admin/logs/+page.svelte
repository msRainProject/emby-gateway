<script lang="ts">
  import { onMount } from 'svelte';
  import { ChevronDown, ChevronRight, RefreshCw, Search } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import { api } from '$lib/api';
  import { formatCategory, formatDateTime, tryPrettyJSON } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { AuditLog } from '$lib/types';

  const categoryIds = [
    'all',
    'system',
    'upstream_api',
    'auth',
    'playback',
    'routing',
    'network_error',
    'quota_error'
  ] as const;

  let selectedCategory = $state<string>('all');
  let limit = $state<number>(100);
  let searchText = $state('');
  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let logs = $state<AuditLog[]>([]);
  let expandedId = $state<string | null>(null);

  const filteredLogs = $derived.by(() => {
    const q = searchText.trim().toLowerCase();
    if (!q) return logs;
    return logs.filter(
      (l) =>
        l.action.toLowerCase().includes(q) ||
        l.message.toLowerCase().includes(q) ||
        l.category.toLowerCase().includes(q) ||
        formatCategory(l.category).toLowerCase().includes(q) ||
        l.client_ip_masked.toLowerCase().includes(q) ||
        l.details_json.toLowerCase().includes(q)
    );
  });

  async function loadLogs(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;
    try {
      const res = await api.listLogs(selectedCategory === 'all' ? '' : selectedCategory, limit);
      logs = res.items ?? [];
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('logs.errorFallback');
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  function selectCategory(cat: string) {
    selectedCategory = cat;
    void loadLogs(false);
  }

  function changeLimit(nextLimit: number) {
    limit = nextLimit;
    void loadLogs(false);
  }

  onMount(() => {
    void loadLogs(false);
  });
</script>

<div class="space-y-4">
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
        {i18n.t('logs.title')}
      </h2>
      <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
        {i18n.t('logs.subtitle')}
      </p>
    </div>

    <div class="flex items-center gap-2">
      <select
        aria-label={i18n.t('logs.limitAria')}
        class="input-field tnum w-auto py-1.5 text-xs"
        value={limit}
        onchange={(e) => changeLimit(Number(e.currentTarget.value))}
      >
        <option value={50}>{i18n.t('logs.lastN', { count: 50 })}</option>
        <option value={100}>{i18n.t('logs.lastN', { count: 100 })}</option>
        <option value={250}>{i18n.t('logs.lastN', { count: 250 })}</option>
      </select>

      <button
        type="button"
        class="btn-secondary"
        disabled={loading || refreshing}
        onclick={() => loadLogs(true)}
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
        <span>{i18n.t('common.refresh')}</span>
      </button>
    </div>
  </div>

  <!-- Category segmented bar + instant search -->
  <div class="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
    <div class="glass-pill flex items-center gap-1 overflow-x-auto rounded-xl p-1 text-xs font-medium">
      {#each categoryIds as catId (catId)}
        <button
          type="button"
          onclick={() => selectCategory(catId)}
          class="cursor-pointer rounded-lg px-2.5 py-1 whitespace-nowrap transition-all {selectedCategory ===
          catId
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
        >
          {formatCategory(catId)}
        </button>
      {/each}
    </div>

    <div class="relative w-full lg:w-64">
      <Search class="pointer-events-none absolute top-1/2 left-2.5 h-3.5 w-3.5 -translate-y-1/2 text-zinc-400" />
      <input
        type="search"
        class="input-field py-1.5 pl-8 text-xs"
        bind:value={searchText}
        placeholder={i18n.t('logs.searchPlaceholder')}
      />
    </div>
  </div>

  <div class="surface-card overflow-hidden">
    {#if loading && logs.length === 0}
      <StatePanel
        state="loading"
        title={i18n.t('logs.loadingTitle')}
        description={i18n.t('logs.loadingDesc')}
      />
    {:else if errorMsg && logs.length === 0}
      <StatePanel
        state="error"
        title={i18n.t('logs.errorTitle')}
        description={errorMsg}
        onRetry={() => loadLogs(false)}
      />
    {:else if filteredLogs.length === 0}
      <StatePanel
        state="empty"
        title={i18n.t('logs.emptyTitle')}
        description={searchText ? i18n.t('logs.emptySearchDesc') : i18n.t('logs.emptyCategoryDesc')}
      />
    {:else}
      <div class="overflow-x-auto">
        <table class="w-full text-left text-xs">
          <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
            <tr>
              <th class="w-8 px-3 py-2.5"></th>
              <th class="px-3 py-2.5">{i18n.t('logs.colTimestamp')}</th>
              <th class="px-3 py-2.5">{i18n.t('logs.colLevel')}</th>
              <th class="px-3 py-2.5">{i18n.t('logs.colCategory')}</th>
              <th class="px-3 py-2.5">{i18n.t('logs.colActionMsg')}</th>
              <th class="px-3 py-2.5">{i18n.t('logs.colClientIp')}</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
            {#each filteredLogs as log (log.id)}
              {@const prettyDetails = tryPrettyJSON(log.details_json)}
              {@const hasDetails = prettyDetails.length > 0}
              {@const isExpanded = expandedId === log.id}

              <tr
                class="transition-colors hover:bg-zinc-50/70 dark:hover:bg-zinc-900/40 {hasDetails
                  ? 'cursor-pointer'
                  : ''}"
                onclick={() => {
                  if (hasDetails) expandedId = isExpanded ? null : log.id;
                }}
              >
                <td class="px-3 py-2.5 text-zinc-400">
                  {#if hasDetails}
                    {#if isExpanded}
                      <ChevronDown class="h-3.5 w-3.5" />
                    {:else}
                      <ChevronRight class="h-3.5 w-3.5" />
                    {/if}
                  {/if}
                </td>
                <td class="tnum px-3 py-2.5 font-mono text-[11px] whitespace-nowrap text-zinc-500 dark:text-zinc-400">
                  {formatDateTime(log.created_at)}
                </td>
                <td class="px-3 py-2.5">
                  <StatusBadge status={log.level} />
                </td>
                <td class="px-3 py-2.5">
                  <span class="rounded bg-zinc-100 px-1.5 py-0.5 text-[10px] font-medium whitespace-nowrap text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                    {formatCategory(log.category)}
                  </span>
                </td>
                <td class="px-3 py-2.5">
                  <p class="font-medium text-zinc-900 dark:text-zinc-100">{log.action}</p>
                  <p class="mt-0.5 break-words [overflow-wrap:anywhere] text-zinc-500 dark:text-zinc-400">
                    {log.message}
                  </p>
                </td>
                <td class="tnum px-3 py-2.5 font-mono text-[11px] whitespace-nowrap text-zinc-600 dark:text-zinc-300">
                  {log.client_ip_masked || '—'}
                </td>
              </tr>

              {#if isExpanded && hasDetails}
                <tr class="bg-zinc-50/80 dark:bg-zinc-950/60">
                  <td colspan="6" class="px-6 py-3">
                    <pre class="overflow-x-auto rounded-lg border border-zinc-200/80 bg-white p-3 font-mono text-[11px] leading-relaxed text-zinc-700 dark:border-zinc-800 dark:bg-[#111114] dark:text-zinc-300">{prettyDetails}</pre>
                  </td>
                </tr>
              {/if}
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  </div>
</div>

<script lang="ts">
  import { Search, X } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import DeviceRow from './DeviceRow.svelte';
  import { formatQuotaScope } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { Device } from '$lib/types';

  let {
    devices,
    maxDevices = 0,
    activeSessionCountByDevice = {}
  }: {
    devices: Device[];
    maxDevices?: number;
    activeSessionCountByDevice?: Record<string, number>;
  } = $props();

  let query = $state('');

  const showFilter = $derived(devices.length > 5);
  const normalizedQuery = $derived(query.trim().toLowerCase());

  const filteredDevices = $derived.by(() => {
    if (!showFilter || !normalizedQuery) return devices;
    return devices.filter((d) => {
      const hay = `${d.device_name || ''} ${d.client_name || ''} ${d.client_version || ''} ${d.client_device_id || ''}`.toLowerCase();
      return hay.includes(normalizedQuery);
    });
  });

  const quotaText = $derived.by(() => {
    const scope = formatQuotaScope('local_tracked');
    if (maxDevices > 0) {
      return i18n.t('ps.deviceQuota', { used: devices.length, max: maxDevices, scope });
    }
    return i18n.t('ps.deviceUnlimited', { used: devices.length, scope });
  });
</script>

<section aria-labelledby="ps-devices-heading">
  <div class="mb-2.5 flex flex-wrap items-center justify-between gap-2 px-1">
    <div class="flex flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
      <h2
        id="ps-devices-heading"
        class="text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
      >
        {i18n.t('ps.sectionDevices')}
      </h2>
      <span class="tnum text-[12px] text-[var(--ps-text-tertiary)]">
        {quotaText}
      </span>
    </div>

    {#if showFilter}
      <div class="relative w-full sm:w-60">
        <Search
          class="pointer-events-none absolute top-1/2 left-3 h-3.5 w-3.5 -translate-y-1/2 text-[var(--ps-text-tertiary)]"
          aria-hidden="true"
        />
        <input
          type="search"
          bind:value={query}
          class="ps-input h-8 pr-8 pl-8 text-[12px]"
          placeholder={i18n.t('ps.deviceSearchPlaceholder')}
          aria-label={i18n.t('ps.deviceSearchPlaceholder')}
        />
        {#if query}
          <button
            type="button"
            class="ps-focus absolute top-1/2 right-1.5 flex h-5 w-5 -translate-y-1/2 items-center justify-center rounded-md text-[var(--ps-text-tertiary)] transition-colors hover:bg-[var(--ps-surface-subtle)] hover:text-[var(--ps-text-primary)]"
            aria-label={i18n.t('ps.clearSearch')}
            onclick={() => (query = '')}
          >
            <X class="h-3.5 w-3.5" />
          </button>
        {/if}
      </div>
    {/if}
  </div>

  <div class="ps-settings-group">
    {#if devices.length === 0}
      <StatePanel
        state="empty"
        compact
        title={i18n.t('account.noDevicesTitle')}
        description={i18n.t('account.noDevicesDesc')}
      />
    {:else if filteredDevices.length === 0}
      <StatePanel
        state="empty"
        compact
        title={i18n.t('ps.noSearchResultsTitle')}
        description={i18n.t('ps.noSearchResultsDesc')}
      >
        {#snippet action()}
          <button type="button" class="ps-btn-secondary ps-focus" onclick={() => (query = '')}>
            {i18n.t('ps.clearSearch')}
          </button>
        {/snippet}
      </StatePanel>
    {:else}
      {#each filteredDevices as device (device.id)}
        <DeviceRow
          {device}
          activeSessionCount={activeSessionCountByDevice[device.id] ??
            activeSessionCountByDevice[device.client_device_id] ??
            0}
        />
      {/each}
    {/if}
  </div>
</section>

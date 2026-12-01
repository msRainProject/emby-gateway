<script lang="ts">
  import { Globe, Laptop, Monitor, Smartphone, Tablet, Tv } from 'lucide-svelte';
  import { formatDateTime, formatRelativeTime } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { detectDeviceCategory } from '$lib/media';
  import type { Device } from '$lib/types';

  let {
    device,
    activeSessionCount = 0
  }: {
    device: Device;
    activeSessionCount?: number;
  } = $props();

  const category = $derived(detectDeviceCategory(device));
  const displayName = $derived(device.device_name || i18n.t('common.unnamedDevice'));
  const clientName = $derived(device.client_name || i18n.t('common.embyClient'));
  const versionLabel = $derived.by(() => {
    const raw = (device.client_version || '').trim();
    if (!raw) return '';
    return raw.toLowerCase().startsWith('v') ? raw : `v${raw}`;
  });
  const relativeLastSeen = $derived(formatRelativeTime(device.last_seen_at));
  const exactLastSeen = $derived(formatDateTime(device.last_seen_at));
</script>

<div
  class="ps-settings-row flex flex-col gap-2.5 px-4 py-3.5 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:px-5"
>
  <div class="flex min-w-0 flex-1 items-center gap-3.5">
    <div
      class="flex h-9 w-9 shrink-0 items-center justify-center rounded-[10px] bg-[var(--ps-surface-subtle)] text-[var(--ps-text-secondary)]"
      aria-hidden="true"
    >
      {#if category === 'tv'}
        <Tv class="h-[18px] w-[18px]" />
      {:else if category === 'mobile'}
        <Smartphone class="h-[18px] w-[18px]" />
      {:else if category === 'tablet'}
        <Tablet class="h-[18px] w-[18px]" />
      {:else if category === 'desktop'}
        <Laptop class="h-[18px] w-[18px]" />
      {:else if category === 'web'}
        <Globe class="h-[18px] w-[18px]" />
      {:else}
        <Monitor class="h-[18px] w-[18px]" />
      {/if}
    </div>

    <div class="min-w-0 flex-1">
      <div class="flex flex-wrap items-center gap-x-2.5 gap-y-0.5">
        <p class="truncate text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
          {displayName}
        </p>
        {#if activeSessionCount > 0}
          <span
            class="tnum inline-flex items-center gap-1.5 text-[11px] font-medium whitespace-nowrap text-emerald-600 dark:text-emerald-400"
          >
            <span class="h-1.5 w-1.5 rounded-full bg-emerald-500 dark:bg-emerald-400"></span>
            <span>
              {i18n.t('ps.activeNow')}{#if activeSessionCount > 1} · {activeSessionCount}{/if}
            </span>
          </span>
        {/if}
      </div>

      <p class="mt-0.5 flex flex-wrap items-center gap-x-1.5 text-[12px] text-[var(--ps-text-secondary)]">
        <span class="truncate">{clientName}</span>
        {#if versionLabel}
          <span aria-hidden="true" class="text-[var(--ps-text-tertiary)]">·</span>
          <span class="tnum font-mono text-[11px] text-[var(--ps-text-tertiary)]">
            {versionLabel}
          </span>
        {/if}
      </p>
    </div>
  </div>

  <div class="flex shrink-0 items-center justify-between gap-4 pl-[50px] sm:justify-end sm:pl-0">
    <span
      class="tnum text-[12px] whitespace-nowrap text-[var(--ps-text-tertiary)]"
      title={exactLastSeen}
    >
      {i18n.t('ps.deviceLastActive', { time: relativeLastSeen })}
    </span>

    <span
      class="inline-flex items-center gap-1.5 text-[12px] font-medium whitespace-nowrap {device.is_blocked
        ? 'text-rose-600 dark:text-rose-400'
        : 'text-[var(--ps-text-secondary)]'}"
    >
      <span
        class="h-1.5 w-1.5 rounded-full {device.is_blocked
          ? 'bg-rose-500 dark:bg-rose-400'
          : 'bg-emerald-500 dark:bg-emerald-400'}"
      ></span>
      <span>{device.is_blocked ? i18n.t('status.blocked') : i18n.t('status.allowed')}</span>
    </span>
  </div>
</div>

<script lang="ts">
  import { Loader2, StopCircle } from 'lucide-svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import {
    formatBytes,
    formatRuntimeTransport,
    formatTicks,
    playbackProgressPct
  } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { SessionView } from '$lib/types';

  let {
    session,
    terminating = false,
    onRequestTerminate
  }: {
    session: SessionView;
    terminating?: boolean;
    onRequestTerminate: (session: SessionView) => void;
  } = $props();

  const title = $derived(session.item_title || session.virtual_item_id);
  const deviceLabel = $derived(session.device_name || session.device_id);
  const clientLabel = $derived(session.client_name || i18n.t('common.embyClient'));
  const upstreamLabel = $derived(session.upstream_name || session.upstream_id);
  const transportLabel = $derived(formatRuntimeTransport(session.transport_mode));
  const transferredLabel = $derived(formatBytes(session.bytes_sent));
  const pct = $derived(playbackProgressPct(session.position_ticks, session.runtime_ticks));
</script>

<div
  class="ps-settings-row flex flex-col gap-3.5 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:gap-5 sm:px-5"
>
  <div class="min-w-0 flex-1 space-y-2.5">
    <!-- Title + state + device/client -->
    <div>
      <div class="flex flex-wrap items-center gap-2">
        <p class="truncate text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
          {title}
        </p>
        <StatusBadge status={session.state} />
      </div>

      <p class="mt-0.5 truncate text-[12px] text-[var(--ps-text-secondary)]">
        {deviceLabel}
        <span aria-hidden="true" class="mx-1 text-[var(--ps-text-tertiary)]">·</span>
        {clientLabel}
      </p>
    </div>

    <!-- Actual playback progress -->
    <div class="flex items-center gap-3">
      <div
        class="h-1.5 w-full max-w-[220px] overflow-hidden rounded-full bg-[var(--ps-surface-subtle)]"
        role="progressbar"
        aria-valuenow={pct}
        aria-valuemin={0}
        aria-valuemax={100}
      >
        <div
          class="h-full rounded-full bg-[var(--ps-accent)] transition-[width] duration-300"
          style="width: {pct}%"
        ></div>
      </div>
      <span class="tnum shrink-0 font-mono text-[11px] text-[var(--ps-text-secondary)]">
        {formatTicks(session.position_ticks)} / {formatTicks(session.runtime_ticks)}
      </span>
    </div>

    <!-- Compact real telemetry strip -->
    <dl class="flex flex-wrap items-center gap-x-4 gap-y-1 text-[12px]">
      <div class="flex items-center gap-1.5">
        <dt class="text-[var(--ps-text-tertiary)]">{i18n.t('ps.sessionUpstream')}</dt>
        <dd class="font-medium text-[var(--ps-text-secondary)]">{upstreamLabel}</dd>
      </div>
      <div class="flex items-center gap-1.5">
        <dt class="text-[var(--ps-text-tertiary)]">{i18n.t('ps.sessionTransport')}</dt>
        <dd class="font-medium text-[var(--ps-text-secondary)]">{transportLabel}</dd>
      </div>
      <div class="flex items-center gap-1.5">
        <dt class="text-[var(--ps-text-tertiary)]">{i18n.t('ps.sessionTransferred')}</dt>
        <dd class="tnum font-mono text-[var(--ps-text-secondary)]">{transferredLabel}</dd>
      </div>
    </dl>
  </div>

  <div class="flex shrink-0 items-center justify-end">
    <button
      type="button"
      class="btn-danger ps-focus"
      disabled={terminating}
      onclick={() => onRequestTerminate(session)}
    >
      {#if terminating}
        <Loader2 class="h-3.5 w-3.5 animate-spin" />
        <span>{i18n.t('sessions.stopping')}</span>
      {:else}
        <StopCircle class="h-3.5 w-3.5" />
        <span>{i18n.t('sessions.terminate')}</span>
      {/if}
    </button>
  </div>
</div>

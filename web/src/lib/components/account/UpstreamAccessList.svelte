<script lang="ts">
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { formatAuthMode } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import type { NormalizedAuthorizedUpstream } from '$lib/types';

  let {
    upstreams
  }: {
    upstreams: NormalizedAuthorizedUpstream[];
  } = $props();

  function healthMeta(up: NormalizedAuthorizedUpstream): {
    dot: string;
    text: string;
    label: string;
  } {
    if (!up.enabled) {
      return {
        dot: 'bg-zinc-400 dark:bg-zinc-500',
        text: 'text-[var(--ps-text-tertiary)]',
        label: i18n.t('ps.upstreamDisabled')
      };
    }

    switch ((up.status || 'unknown').toLowerCase()) {
      case 'online':
        return {
          dot: 'bg-emerald-500 dark:bg-emerald-400',
          text: 'text-emerald-600 dark:text-emerald-400',
          label: i18n.t('status.online')
        };
      case 'degraded':
        return {
          dot: 'bg-amber-500 dark:bg-amber-400',
          text: 'text-amber-600 dark:text-amber-400',
          label: i18n.t('status.degraded')
        };
      case 'offline':
        return {
          dot: 'bg-rose-500 dark:bg-rose-400',
          text: 'text-rose-600 dark:text-rose-400',
          label: i18n.t('status.offline')
        };
      default:
        return {
          dot: 'bg-zinc-400 dark:bg-zinc-500',
          text: 'text-[var(--ps-text-tertiary)]',
          label: i18n.t('status.unknown')
        };
    }
  }

  function buildSubtitle(up: NormalizedAuthorizedUpstream): string {
    const parts: string[] = [];
    if (up.accessMode) {
      parts.push(formatAuthMode(up.accessMode));
    }
    parts.push(
      up.canPlayback
        ? i18n.t('ps.upstreamPlaybackAllowed')
        : i18n.t('ps.upstreamPlaybackReadOnly')
    );
    if (up.accountLabel) {
      parts.push(up.accountLabel);
    }
    return parts.join(' · ');
  }
</script>

<div class="ps-settings-group">
  {#if upstreams.length === 0}
    <StatePanel
      state="empty"
      compact
      title={i18n.t('account.noUpstreamsTitle')}
      description={i18n.t('account.noUpstreamsDesc')}
    />
  {:else}
    {#each upstreams as up (up.key)}
      {@const health = healthMeta(up)}
      <div
        class="ps-settings-row flex flex-col gap-2 px-4 py-3.5 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:px-5"
      >
        <div class="flex min-w-0 flex-1 items-start gap-3">
          <span
            class="mt-[7px] h-2 w-2 shrink-0 rounded-full {health.dot}"
            aria-hidden="true"
          ></span>
          <div class="min-w-0 flex-1">
            <p class="truncate text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
              {up.name}
            </p>
            <p class="mt-0.5 truncate text-[12px] text-[var(--ps-text-secondary)]">
              {buildSubtitle(up)}
            </p>
          </div>
        </div>

        <div class="flex shrink-0 items-center gap-3 pl-5 sm:pl-0">
          <span class="text-[12px] font-medium whitespace-nowrap {health.text}">
            {health.label}
          </span>
          {#if up.latencyMs > 0}
            <span class="tnum font-mono text-[12px] whitespace-nowrap text-[var(--ps-text-tertiary)]">
              {up.latencyMs} ms
            </span>
          {/if}
        </div>
      </div>
    {/each}
  {/if}
</div>

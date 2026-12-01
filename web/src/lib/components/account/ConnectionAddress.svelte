<script lang="ts">
  import { ChevronDown, Tv } from 'lucide-svelte';
  import CopyButton from '$lib/components/CopyButton.svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    endpointUrl,
    username
  }: {
    endpointUrl: string;
    username: string;
  } = $props();

  let guideOpen = $state(false);
</script>

<div class="rounded-xl border border-[var(--ps-border)] bg-[var(--ps-surface)] px-3.5 py-3 sm:py-2.5">
  <div class="flex flex-col gap-2.5 sm:flex-row sm:items-center sm:justify-between sm:gap-3">
    <div class="flex min-w-0 flex-1 flex-col gap-1 sm:flex-row sm:items-center sm:gap-2.5">
      <div class="flex shrink-0 items-center gap-2">
        <Tv class="h-4 w-4 shrink-0 text-[var(--ps-text-tertiary)]" aria-hidden="true" />
        <span class="shrink-0 text-[12px] font-medium text-[var(--ps-text-secondary)]">
          {i18n.t('ps.connectionLabel')}
        </span>
      </div>
      <span class="hidden h-3.5 w-px shrink-0 bg-[var(--ps-border)] sm:block" aria-hidden="true"></span>
      {#if endpointUrl}
        <code
          class="block w-full min-w-0 flex-1 truncate font-mono text-[13px] text-[var(--ps-text-primary)] select-all"
          title={endpointUrl}
        >
          {endpointUrl}
        </code>
      {:else}
        <span class="block w-full min-w-0 flex-1 truncate text-[13px] text-[var(--ps-text-tertiary)]">
          {i18n.t('account.notConfigured')}
        </span>
      {/if}
    </div>

    <div class="flex shrink-0 items-center justify-between gap-1.5 sm:justify-end">
      {#if endpointUrl}
        <CopyButton text={endpointUrl} label={i18n.t('account.copyUrl')} />
      {/if}
      <button
        type="button"
        class="ps-btn-ghost ps-focus px-2 text-[12px]"
        aria-expanded={guideOpen}
        onclick={() => (guideOpen = !guideOpen)}
      >
        <span>{i18n.t('ps.connectionGuideToggle')}</span>
        <ChevronDown
          class="h-3.5 w-3.5 transition-transform duration-150 {guideOpen ? 'rotate-180' : ''}"
        />
      </button>
    </div>
  </div>

  {#if guideOpen}
    <p
      class="mt-2.5 border-t border-[var(--ps-border)] pt-2.5 text-[12px] leading-relaxed text-[var(--ps-text-secondary)]"
    >
      {i18n.t('ps.connectionHint', { username: username || '—' })}
    </p>
  {/if}
</div>

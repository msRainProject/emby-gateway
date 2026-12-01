<script lang="ts">
  import { ChevronLeft } from 'lucide-svelte';
  import type { Snippet } from 'svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    title,
    subtitle = '',
    backHref = '',
    backLabel = '',
    actions
  }: {
    title: string;
    subtitle?: string;
    backHref?: string;
    backLabel?: string;
    actions?: Snippet;
  } = $props();
</script>

<header class="mb-6 sm:mb-8">
  {#if backHref}
    <div class="mb-2">
      <a
        href={backHref}
        class="ps-focus -ml-1 inline-flex items-center gap-1 rounded-md px-1 py-0.5 text-xs font-medium text-[var(--ps-text-secondary)] transition-colors hover:text-[var(--ps-text-primary)]"
      >
        <ChevronLeft class="h-3.5 w-3.5 shrink-0" />
        <span>{backLabel || i18n.t('ps.backToOverview')}</span>
      </a>
    </div>
  {/if}

  <div class="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between sm:gap-6">
    <div class="min-w-0">
      <h1
        class="text-2xl leading-tight font-semibold tracking-[-0.02em] text-[var(--ps-text-primary)] sm:text-[26px]"
      >
        {title}
      </h1>
      {#if subtitle}
        <p class="mt-1 text-[13px] leading-relaxed text-[var(--ps-text-secondary)]">
          {subtitle}
        </p>
      {/if}
    </div>

    {#if actions}
      <div class="flex shrink-0 flex-wrap items-center gap-2">
        {@render actions()}
      </div>
    {/if}
  </div>
</header>

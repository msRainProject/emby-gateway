<script lang="ts">
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    variant = 'poster-grid',
    count = 8,
    compact = false
  }: {
    variant?: 'poster-grid' | 'continue-row' | 'list' | 'settings';
    count?: number;
    compact?: boolean;
  } = $props();

  const items = $derived(Array.from({ length: Math.max(1, count) }, (_, i) => i));
</script>

<div aria-busy="true" aria-label={i18n.t('common.loading')}>
  {#if variant === 'poster-grid'}
    <div
      class={compact
        ? 'grid grid-cols-2 gap-x-4 gap-y-6 sm:grid-cols-3 lg:grid-cols-4'
        : 'grid grid-cols-2 gap-x-4 gap-y-6 sm:grid-cols-3 md:grid-cols-4 xl:grid-cols-5 2xl:grid-cols-6'}
      aria-hidden="true"
    >
      {#each items as idx (idx)}
        <div>
          <div class="ps-skeleton aspect-[2/3] w-full rounded-[12px]"></div>
          <div class="mt-2.5 space-y-1.5 px-0.5">
            <div
              class="ps-skeleton h-3.5 rounded-md {idx % 3 === 0
                ? 'w-4/5'
                : idx % 3 === 1
                  ? 'w-2/3'
                  : 'w-3/4'}"
            ></div>
            <div
              class="ps-skeleton h-3 rounded-md {idx % 2 === 0 ? 'w-1/2' : 'w-2/5'}"
            ></div>
          </div>
        </div>
      {/each}
    </div>
  {:else if variant === 'continue-row'}
    <div class="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3" aria-hidden="true">
      {#each items as idx (idx)}
        <div>
          <div class="ps-skeleton aspect-video w-full rounded-[14px]"></div>
          <div class="mt-2.5 space-y-1.5 px-0.5">
            <div
              class="ps-skeleton h-3.5 rounded-md {idx % 2 === 0 ? 'w-3/5' : 'w-2/3'}"
            ></div>
            <div class="ps-skeleton h-3 w-2/5 rounded-md"></div>
          </div>
        </div>
      {/each}
    </div>
  {:else if variant === 'list'}
    <div class="ps-surface divide-y divide-[var(--ps-border)] overflow-hidden" aria-hidden="true">
      {#each items as idx (idx)}
        <div class="flex items-center gap-3.5 px-4 py-3">
          <div class="ps-skeleton h-[54px] w-[36px] shrink-0 rounded-md"></div>
          <div class="min-w-0 flex-1 space-y-2">
            <div
              class="ps-skeleton h-3.5 rounded-md {idx % 2 === 0
                ? 'w-48 max-w-[70%]'
                : 'w-40 max-w-[60%]'}"
            ></div>
            <div class="ps-skeleton h-3 w-28 max-w-[45%] rounded-md"></div>
          </div>
          <div class="ps-skeleton hidden h-3 w-20 shrink-0 rounded-md sm:block"></div>
          <div class="ps-skeleton h-7 w-7 shrink-0 rounded-lg"></div>
        </div>
      {/each}
    </div>
  {:else}
    <div class="ps-settings-group" aria-hidden="true">
      {#each items as idx (idx)}
        <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
          <div class="min-w-0 flex-1 space-y-2">
            <div
              class="ps-skeleton h-3.5 rounded-md {idx % 2 === 0 ? 'w-36' : 'w-28'}"
            ></div>
            <div class="ps-skeleton h-3 w-56 max-w-[85%] rounded-md"></div>
          </div>
          <div class="ps-skeleton h-8 w-24 shrink-0 rounded-[10px]"></div>
        </div>
      {/each}
    </div>
  {/if}
</div>

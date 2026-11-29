<script lang="ts">
  import { AlertCircle, Inbox, Loader2, RefreshCw } from 'lucide-svelte';
  import type { Snippet } from 'svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    state,
    title,
    description,
    onRetry,
    action,
    compact = false
  }: {
    state: 'loading' | 'empty' | 'error';
    title?: string;
    description?: string;
    onRetry?: () => void;
    action?: Snippet;
    compact?: boolean;
  } = $props();
</script>

<div
  class="flex flex-col items-center justify-center text-center {compact
    ? 'px-4 py-8'
    : 'px-6 py-14'}"
>
  {#if state === 'loading'}
    <Loader2 class="mb-3 h-5 w-5 animate-spin text-zinc-400 dark:text-zinc-500" />
    <p class="text-sm font-medium text-zinc-700 dark:text-zinc-300">
      {title ?? i18n.t('common.loading')}
    </p>
    {#if description}
      <p class="mt-1 max-w-sm text-xs text-zinc-500 dark:text-zinc-400">{description}</p>
    {/if}
  {:else if state === 'error'}
    <div
      class="mb-3 flex h-9 w-9 items-center justify-center rounded-full border border-rose-500/25 bg-rose-500/10 text-rose-600 dark:text-rose-400"
    >
      <AlertCircle class="h-4 w-4" />
    </div>
    <p class="text-sm font-medium text-zinc-900 dark:text-zinc-100">
      {title ?? i18n.t('common.loadFailed')}
    </p>
    {#if description}
      <p class="mt-1 max-w-md break-words text-xs text-zinc-500 dark:text-zinc-400">{description}</p>
    {/if}
    {#if onRetry}
      <button type="button" class="btn-secondary mt-4" onclick={onRetry}>
        <RefreshCw class="h-3.5 w-3.5" />
        <span>{i18n.t('common.retry')}</span>
      </button>
    {/if}
  {:else}
    <div
      class="mb-3 flex h-9 w-9 items-center justify-center rounded-full border border-zinc-200 bg-zinc-100 text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-400"
    >
      <Inbox class="h-4 w-4" />
    </div>
    <p class="text-sm font-medium text-zinc-900 dark:text-zinc-100">
      {title ?? i18n.t('common.empty')}
    </p>
    {#if description}
      <p class="mt-1 max-w-md text-xs text-zinc-500 dark:text-zinc-400">{description}</p>
    {/if}
    {#if action}
      <div class="mt-4">
        {@render action()}
      </div>
    {/if}
  {/if}
</div>

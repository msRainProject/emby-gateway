<script lang="ts">
  import { AlertCircle, CheckCircle2, Info, X } from 'lucide-svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import { toast } from '$lib/stores/toast.svelte';
</script>

{#if toast.items.length > 0}
  <div
    class="pointer-events-none fixed right-4 bottom-20 z-[60] flex w-full max-w-sm flex-col gap-2 sm:bottom-5"
    aria-live="polite"
  >
    {#each toast.items as item (item.id)}
      <div
        class="glass-surface pointer-events-auto flex items-start gap-2.5 rounded-xl px-3.5 py-2.5 text-xs text-zinc-900 dark:text-zinc-100"
      >
        {#if item.kind === 'success'}
          <CheckCircle2 class="mt-0.5 h-4 w-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
        {:else if item.kind === 'error'}
          <AlertCircle class="mt-0.5 h-4 w-4 shrink-0 text-rose-600 dark:text-rose-400" />
        {:else}
          <Info class="mt-0.5 h-4 w-4 shrink-0 text-zinc-500 dark:text-zinc-400" />
        {/if}
        <span class="flex-1 break-words leading-relaxed">{item.message}</span>
        <button
          type="button"
          onclick={() => toast.dismiss(item.id)}
          aria-label={i18n.t('common.dismiss')}
          class="text-zinc-400 hover:text-zinc-700 dark:hover:text-zinc-200"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      </div>
    {/each}
  </div>
{/if}

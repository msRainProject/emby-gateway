<script lang="ts">
  import { X } from 'lucide-svelte';
  import type { Snippet } from 'svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    open,
    title,
    subtitle,
    onClose,
    headerExtra,
    children
  }: {
    open: boolean;
    title: string;
    subtitle?: string;
    onClose: () => void;
    headerExtra?: Snippet;
    children: Snippet;
  } = $props();

  function handleKeydown(e: KeyboardEvent) {
    if (open && e.key === 'Escape') {
      onClose();
    }
  }
</script>

<svelte:window onkeydown={handleKeydown} />

{#if open}
  <div
    class="fixed inset-0 z-50 flex justify-end"
    role="dialog"
    aria-modal="true"
    aria-label={title}
  >
    <button
      type="button"
      aria-label={i18n.t('common.closeDrawer')}
      onclick={onClose}
      class="fixed inset-0 bg-zinc-950/30 backdrop-blur-[2px] dark:bg-black/55"
    ></button>

    <aside
      class="glass-sheet relative z-10 flex h-full w-full max-w-2xl flex-col overflow-hidden border-l sm:m-3 sm:h-[calc(100vh-1.5rem)] sm:rounded-2xl"
    >
      <div
        class="flex items-start justify-between gap-4 border-b border-zinc-200/70 px-5 py-4 dark:border-white/[0.08]"
      >
        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-2">
            <h2 class="truncate text-sm font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
              {title}
            </h2>
            {#if headerExtra}
              {@render headerExtra()}
            {/if}
          </div>
          {#if subtitle}
            <p class="mt-0.5 truncate font-mono text-xs text-zinc-500 dark:text-zinc-400">
              {subtitle}
            </p>
          {/if}
        </div>
        <button
          type="button"
          onclick={onClose}
          aria-label={i18n.t('common.closeDrawer')}
          class="btn-ghost -mr-1.5 -mt-1 p-1.5"
        >
          <X class="h-4 w-4" />
        </button>
      </div>

      <div class="flex-1 overflow-y-auto px-5 py-4">
        {@render children()}
      </div>
    </aside>
  </div>
{/if}

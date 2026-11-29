<script lang="ts">
  import { X } from 'lucide-svelte';
  import type { Snippet } from 'svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    open,
    title,
    subtitle,
    maxWidth = 'max-w-lg',
    onClose,
    children,
    footer
  }: {
    open: boolean;
    title: string;
    subtitle?: string;
    maxWidth?: string;
    onClose: () => void;
    children: Snippet;
    footer?: Snippet;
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
    class="fixed inset-0 z-50 flex items-center justify-center p-4"
    role="dialog"
    aria-modal="true"
    aria-label={title}
  >
    <button
      type="button"
      aria-label={i18n.t('common.closeModal')}
      onclick={onClose}
      class="fixed inset-0 bg-zinc-950/35 backdrop-blur-[2px] transition-opacity dark:bg-black/60"
    ></button>

    <div
      class="glass-sheet relative z-10 flex max-h-[88vh] w-full flex-col overflow-hidden rounded-2xl {maxWidth}"
    >
      <div
        class="flex items-start justify-between gap-4 border-b border-zinc-200/70 px-5 py-4 dark:border-white/[0.08]"
      >
        <div class="min-w-0">
          <h2 class="text-sm font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {title}
          </h2>
          {#if subtitle}
            <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">{subtitle}</p>
          {/if}
        </div>
        <button
          type="button"
          onclick={onClose}
          aria-label={i18n.t('common.close')}
          class="btn-ghost -mr-1.5 -mt-1 p-1.5"
        >
          <X class="h-4 w-4" />
        </button>
      </div>

      <div class="overflow-y-auto px-5 py-4">
        {@render children()}
      </div>

      {#if footer}
        <div
          class="flex items-center justify-end gap-2 border-t border-zinc-200/70 px-5 py-3.5 dark:border-white/[0.08]"
        >
          {@render footer()}
        </div>
      {/if}
    </div>
  </div>
{/if}

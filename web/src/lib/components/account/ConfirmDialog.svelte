<script lang="ts">
  import { Loader2 } from 'lucide-svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    open,
    title,
    description = '',
    confirmLabel,
    cancelLabel,
    destructive = false,
    busy = false,
    onConfirm,
    onCancel
  }: {
    open: boolean;
    title: string;
    description?: string;
    confirmLabel?: string;
    cancelLabel?: string;
    destructive?: boolean;
    busy?: boolean;
    onConfirm: () => void | Promise<void>;
    onCancel: () => void;
  } = $props();

  const resolvedCancelLabel = $derived(cancelLabel || i18n.t('common.cancel'));
  const resolvedConfirmLabel = $derived(
    confirmLabel || (destructive ? i18n.t('common.confirmDelete') : i18n.t('common.save'))
  );

  function handleKeydown(e: KeyboardEvent) {
    if (open && !busy && e.key === 'Escape') {
      e.preventDefault();
      onCancel();
    }
  }

  function handleBackdropClick() {
    if (!busy) {
      onCancel();
    }
  }

  function handleConfirm() {
    if (busy) return;
    void onConfirm();
  }
</script>

<svelte:window onkeydown={handleKeydown} />

{#if open}
  <div
    class="fixed inset-0 z-50 flex items-center justify-center p-4"
    role="alertdialog"
    aria-modal="true"
    aria-label={title}
  >
    <button
      type="button"
      tabindex="-1"
      aria-label={i18n.t('common.closeModal')}
      disabled={busy}
      onclick={handleBackdropClick}
      class="fixed inset-0 bg-black/30 backdrop-blur-[3px] transition-opacity dark:bg-black/60"
    ></button>

    <div class="ps-glass-menu relative z-10 w-full max-w-sm rounded-2xl p-5">
      <div class="space-y-1.5">
        <h2
          class="text-[15px] leading-snug font-semibold tracking-[-0.015em] text-[var(--ps-text-primary)]"
        >
          {title}
        </h2>
        {#if description}
          <p class="text-[13px] leading-relaxed text-[var(--ps-text-secondary)]">
            {description}
          </p>
        {/if}
      </div>

      <div class="mt-5 flex items-center justify-end gap-2">
        <button
          type="button"
          class="ps-btn-secondary ps-focus"
          disabled={busy}
          onclick={onCancel}
        >
          {resolvedCancelLabel}
        </button>

        <button
          type="button"
          disabled={busy}
          onclick={handleConfirm}
          class={destructive
            ? 'ps-focus inline-flex h-9 cursor-pointer items-center justify-center gap-1.5 rounded-[10px] border border-transparent bg-rose-600 px-3.5 text-[13px] font-medium text-white transition-[background-color,opacity,transform] duration-150 hover:bg-rose-700 active:scale-[0.985] disabled:cursor-not-allowed disabled:opacity-45 dark:bg-rose-500 dark:hover:bg-rose-400'
            : 'ps-btn-primary ps-focus'}
        >
          {#if busy}
            <Loader2 class="h-3.5 w-3.5 animate-spin" />
          {/if}
          <span>{resolvedConfirmLabel}</span>
        </button>
      </div>
    </div>
  </div>
{/if}

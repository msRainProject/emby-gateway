<script lang="ts">
  import { Check, Copy } from 'lucide-svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    text,
    label,
    compact = false
  }: {
    text: string;
    label?: string;
    compact?: boolean;
  } = $props();

  let copied = $state(false);
  let timer: ReturnType<typeof setTimeout> | null = null;

  const displayLabel = $derived(label ?? i18n.t('common.copy'));

  async function handleCopy() {
    if (!text) return;
    try {
      await navigator.clipboard.writeText(text);
      copied = true;
      if (timer) clearTimeout(timer);
      timer = setTimeout(() => {
        copied = false;
      }, 1800);
    } catch {
      // Fallback for non-HTTPS local origins
      const ta = document.createElement('textarea');
      ta.value = text;
      ta.style.position = 'fixed';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      document.body.removeChild(ta);
      copied = true;
      if (timer) clearTimeout(timer);
      timer = setTimeout(() => {
        copied = false;
      }, 1800);
    }
  }
</script>

<button
  type="button"
  onclick={handleCopy}
  title={copied ? i18n.t('common.copied') : displayLabel}
  class={compact
    ? 'btn-ghost px-2 py-1 text-xs'
    : 'btn-secondary px-2.5 py-1.5 text-xs'}
>
  {#if copied}
    <Check class="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400" />
    <span>{i18n.t('common.copied')}</span>
  {:else}
    <Copy class="h-3.5 w-3.5" />
    {#if !compact}
      <span>{displayLabel}</span>
    {/if}
  {/if}
</button>

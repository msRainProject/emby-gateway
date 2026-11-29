<script lang="ts">
  import { Monitor, Moon, Sun } from 'lucide-svelte';
  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';
  import { theme, type ThemeMode } from '$lib/stores/theme.svelte';

  let { compact = false }: { compact?: boolean } = $props();

  const options: {
    id: ThemeMode;
    labelKey: MessageKey;
    titleKey: MessageKey;
    icon: typeof Sun;
  }[] = [
    { id: 'light', labelKey: 'theme.light', titleKey: 'theme.lightTitle', icon: Sun },
    { id: 'dark', labelKey: 'theme.dark', titleKey: 'theme.darkTitle', icon: Moon },
    { id: 'system', labelKey: 'theme.system', titleKey: 'theme.systemTitle', icon: Monitor }
  ];
</script>

<div
  role="radiogroup"
  aria-label={i18n.t('theme.label')}
  class="glass-pill inline-flex items-center gap-0.5 rounded-full p-0.5"
>
  {#each options as opt (opt.id)}
    {@const active = theme.mode === opt.id}
    {@const Icon = opt.icon}
    <button
      type="button"
      role="radio"
      aria-checked={active}
      title={i18n.t(opt.titleKey)}
      onclick={() => theme.set(opt.id)}
      class="inline-flex cursor-pointer items-center gap-1.5 rounded-full transition-all duration-150 {compact
        ? 'p-1.5'
        : 'px-2.5 py-1 text-xs font-medium'} {active
        ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
        : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
    >
      <Icon class="h-3.5 w-3.5" strokeWidth={1.8} />
      {#if !compact}
        <span>{i18n.t(opt.labelKey)}</span>
      {/if}
    </button>
  {/each}
</div>

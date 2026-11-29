<script lang="ts">
  import { i18n, type Locale } from '$lib/i18n/index.svelte';

  const options: {
    id: Locale;
    labelKey: 'lang.zh' | 'lang.en';
    titleKey: 'lang.switchToZh' | 'lang.switchToEn';
  }[] = [
    { id: 'zh-CN', labelKey: 'lang.zh', titleKey: 'lang.switchToZh' },
    { id: 'en', labelKey: 'lang.en', titleKey: 'lang.switchToEn' }
  ];

  function handleKeydown(e: KeyboardEvent) {
    if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
      e.preventDefault();
      i18n.toggle();
    }
  }
</script>

<div
  role="radiogroup"
  aria-label={i18n.t('lang.label')}
  class="glass-pill inline-flex items-center gap-0.5 rounded-full p-0.5"
>
  {#each options as opt (opt.id)}
    {@const active = i18n.locale === opt.id}
    <button
      type="button"
      role="radio"
      aria-checked={active}
      title={i18n.t(opt.titleKey)}
      onclick={() => i18n.setLocale(opt.id)}
      onkeydown={handleKeydown}
      class="inline-flex cursor-pointer items-center justify-center rounded-full px-2 py-[5px] text-[11px] font-medium leading-4 transition-all duration-150 {active
        ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
        : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
    >
      <span>{i18n.t(opt.labelKey)}</span>
    </button>
  {/each}
</div>

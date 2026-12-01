<script lang="ts">
  import { i18n } from '$lib/i18n/index.svelte';

  const zh = $derived(i18n.locale === 'zh-CN');
</script>

<button
  type="button"
  class="lang-toggle"
  aria-label={zh ? i18n.t('lang.switchToEn') : i18n.t('lang.switchToZh')}
  title={zh ? i18n.t('lang.switchToEn') : i18n.t('lang.switchToZh')}
  onclick={() => i18n.toggle()}
>
  <span class={zh ? 'is-muted' : 'is-active'}>en</span><span class="is-sep">/</span><span class={zh ? 'is-active' : 'is-muted'}>zh</span>
</button>

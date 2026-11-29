<script lang="ts">
  import '../app.css';
  import { onMount } from 'svelte';
  import type { Snippet } from 'svelte';
  import Toaster from '$lib/components/Toaster.svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import { theme } from '$lib/stores/theme.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  let { children }: { children: Snippet } = $props();

  onMount(() => {
    theme.init();
    i18n.init();
    void auth.bootstrap();
  });

  $effect(() => {
    if (typeof document !== 'undefined') {
      document.documentElement.lang = i18n.locale;
      document.title = i18n.t('app.pageTitle');
    }
  });
</script>

{@render children()}
<Toaster />

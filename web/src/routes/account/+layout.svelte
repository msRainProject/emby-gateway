<script lang="ts">
  import type { Snippet } from 'svelte';
  import AccountLayout from '$lib/components/account/AccountLayout.svelte';

  let { children }: { children: Snippet } = $props();
</script>

<AccountLayout>
  {@render children()}
</AccountLayout>

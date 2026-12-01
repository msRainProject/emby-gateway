<script lang="ts">
  import { page } from '$app/stores';
  import AdminUserDetailView from '$lib/components/admin/AdminUserDetailView.svelte';

  const userId = $derived($page.params.id ?? '');
</script>

<AdminUserDetailView {userId} />

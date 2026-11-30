<script lang="ts">
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import { ArrowLeft } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { api, ApiError } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { consumeLoginVerifier, oidcErrorMessage } from '$lib/oidc';
  import { auth } from '$lib/stores/auth.svelte';

  let status = $state<'loading' | 'error'>('loading');
  let errorMsg = $state<string | null>(null);

  onMount(() => {
    void (async () => {
      if (typeof window === 'undefined') return;

      const rawHash = window.location.hash.replace(/^#/, '');
      // Immediately scrub the one-time exchange code from browser history & URL bar.
      window.history.replaceState({}, '', window.location.pathname);

      const params = new URLSearchParams(rawHash);
      const code = (params.get('code') ?? '').trim();
      const returnTo = (params.get('return_to') ?? '').trim();
      const clientVerifier = consumeLoginVerifier();

      if (!code) {
        status = 'error';
        errorMsg = oidcErrorMessage('invalid_state');
        return;
      }

      try {
        const res = await api.exchangeOIDCLogin(code, clientVerifier);
        await auth.applyAuth(res);

        let target = res.user.role === 'admin' ? '/admin' : '/account';
        const candidate = (res.return_to || returnTo).trim();
        if (candidate && candidate.startsWith('/') && !candidate.startsWith('//')) {
          if (candidate.startsWith('/admin') && res.user.role === 'admin') {
            target = candidate;
          } else if (candidate.startsWith('/account')) {
            target = candidate;
          }
        }
        await goto(target, { replaceState: true });
      } catch (err) {
        status = 'error';
        if (err instanceof ApiError) {
          errorMsg = oidcErrorMessage(err.code, err.message);
        } else {
          errorMsg = err instanceof Error ? err.message : i18n.t('oidc.err.generic');
        }
      }
    })();
  });
</script>

<div class="flex min-h-screen items-center justify-center px-4 py-10">
  <div class="surface-card w-full max-w-md p-2">
    {#if status === 'loading'}
      <StatePanel
        state="loading"
        title={i18n.t('oidc.callbackTitle')}
        description={i18n.t('oidc.callbackDesc')}
      />
    {:else}
      <StatePanel
        state="error"
        title={i18n.t('oidc.callbackFailedTitle')}
        description={errorMsg ?? i18n.t('oidc.err.generic')}
      >
        {#snippet action()}
          <a href="/admin/login" class="btn-primary">
            <ArrowLeft class="h-3.5 w-3.5" />
            <span>{i18n.t('oidc.backToLogin')}</span>
          </a>
        {/snippet}
      </StatePanel>
    {/if}
  </div>
</div>

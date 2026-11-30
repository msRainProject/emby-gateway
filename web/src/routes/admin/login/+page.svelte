<script lang="ts">
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import { ArrowRight, KeyRound, Loader2 } from 'lucide-svelte';
  import LanguageSwitcher from '$lib/components/LanguageSwitcher.svelte';
  import ThemeSwitcher from '$lib/components/ThemeSwitcher.svelte';
  import { api } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { createClientPKCE, oidcErrorMessage, saveLoginVerifier } from '$lib/oidc';
  import { auth } from '$lib/stores/auth.svelte';
  import type { OIDCOptionsResponse } from '$lib/types';

  let username = $state('');
  let password = $state('');
  let submitting = $state(false);
  let oidcRedirecting = $state(false);
  let oidcOptions = $state<OIDCOptionsResponse>({ enabled: false });
  let errorMsg = $state<string | null>(null);

  onMount(() => {
    if (typeof window !== 'undefined') {
      const url = new URL(window.location.href);
      const oidcErr = url.searchParams.get('oidc_error');
      if (oidcErr) {
        errorMsg = oidcErrorMessage(oidcErr);
        url.searchParams.delete('oidc_error');
        const cleaned = url.pathname + (url.searchParams.toString() ? `?${url.searchParams.toString()}` : '');
        window.history.replaceState({}, '', cleaned);
      }
    }

    void (async () => {
      try {
        oidcOptions = await api.getOIDCOptions();
      } catch {
        oidcOptions = { enabled: false };
      }
    })();
  });

  async function handleOIDCLogin() {
    if (oidcRedirecting || submitting) return;
    errorMsg = null;
    oidcRedirecting = true;
    try {
      const { verifier, challenge } = await createClientPKCE();
      saveLoginVerifier(verifier);
      const params = new URLSearchParams({ client_challenge: challenge });
      window.location.assign(`/api/v1/auth/oidc/login?${params.toString()}`);
    } catch (err) {
      oidcRedirecting = false;
      errorMsg = err instanceof Error ? err.message : i18n.t('oidc.err.generic');
    }
  }

  async function handleSubmit(e: SubmitEvent) {
    e.preventDefault();
    errorMsg = null;

    if (!username.trim() || !password) {
      errorMsg = i18n.t('login.errEmpty');
      return;
    }

    submitting = true;
    try {
      const res = await api.login(username.trim(), password);
      await auth.applyAuth(res);
      await goto(res.user.role === 'admin' ? '/admin' : '/account', { replaceState: true });
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('login.errFailed');
    } finally {
      submitting = false;
    }
  }
</script>

<div class="relative flex min-h-screen flex-col items-center justify-center px-4 py-10">
  <div class="fixed top-4 right-4 z-10 flex items-center gap-2">
    <LanguageSwitcher />
    <ThemeSwitcher compact />
  </div>

  <div class="w-full max-w-sm">
    <div class="mb-6 flex items-center gap-3">
      <div
        class="flex h-9 w-9 items-center justify-center rounded-xl bg-zinc-950 text-sm font-semibold text-zinc-50 dark:bg-zinc-100 dark:text-zinc-950"
      >
        R
      </div>
      <div>
        <h1 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {auth.serverName || 'Relay'}
        </h1>
        <p class="text-xs text-zinc-500 dark:text-zinc-400">
          {i18n.t('login.subtitle')}
        </p>
      </div>
    </div>

    <div class="glass-surface rounded-2xl p-6">
      {#if errorMsg}
        <div
          role="alert"
          class="mb-4 rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300"
        >
          {errorMsg}
        </div>
      {/if}

      {#if oidcOptions.enabled}
        <div class="mb-5">
          <button
            type="button"
            class="btn-primary w-full py-2.5"
            disabled={oidcRedirecting || submitting}
            onclick={handleOIDCLogin}
          >
            {#if oidcRedirecting}
              <Loader2 class="h-4 w-4 animate-spin" />
              <span>{i18n.t('oidc.redirecting', { provider: oidcOptions.provider_name || 'Identity' })}</span>
            {:else}
              <KeyRound class="h-4 w-4" />
              <span>{i18n.t('oidc.loginWith', { provider: oidcOptions.provider_name || 'Identity' })}</span>
            {/if}
          </button>

          <div class="relative my-5 flex items-center justify-center">
            <div class="h-px w-full bg-zinc-200/80 dark:bg-zinc-800"></div>
            <span
              class="shrink-0 bg-transparent px-3 text-[11px] font-medium text-zinc-400 dark:text-zinc-500"
            >
              {i18n.t('oidc.dividerOr')}
            </span>
            <div class="h-px w-full bg-zinc-200/80 dark:bg-zinc-800"></div>
          </div>
        </div>
      {/if}

      <form onsubmit={handleSubmit} class="space-y-4">
        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="login-user">
            {i18n.t('login.usernameLabel')}
          </label>
          <input
            id="login-user"
            type="text"
            class="input-field"
            bind:value={username}
            autocomplete="username"
            placeholder="admin"
            required
          />
        </div>

        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="login-pass">
            {i18n.t('login.passwordLabel')}
          </label>
          <input
            id="login-pass"
            type="password"
            class="input-field"
            bind:value={password}
            autocomplete="current-password"
            placeholder="••••••••••"
            required
          />
        </div>

        <button
          type="submit"
          class="{oidcOptions.enabled ? 'btn-secondary' : 'btn-primary'} w-full py-2.5"
          disabled={submitting || oidcRedirecting}
        >
          {#if submitting}
            <Loader2 class="h-4 w-4 animate-spin" />
            <span>{i18n.t('login.submitting')}</span>
          {:else}
            <span>{i18n.t('login.submit')}</span>
            <ArrowRight class="h-4 w-4" />
          {/if}
        </button>
      </form>
    </div>

    {#if auth.version}
      <p class="tnum mt-4 text-center text-[11px] text-zinc-400 dark:text-zinc-500">
        {i18n.t('login.footerVersion', { version: auth.version })}
      </p>
    {/if}
  </div>
</div>

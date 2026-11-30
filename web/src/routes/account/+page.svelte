<script lang="ts">
  import { goto } from '$app/navigation';
  import { onMount } from 'svelte';
  import {
    Activity,
    ArrowLeft,
    History,
    KeyRound,
    Link2,
    Loader2,
    Lock,
    LogOut,
    RefreshCw,
    Server,
    Smartphone,
    StopCircle,
    Tv,
    Unlink
  } from 'lucide-svelte';
  import CopyButton from '$lib/components/CopyButton.svelte';
  import LanguageSwitcher from '$lib/components/LanguageSwitcher.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import ThemeSwitcher from '$lib/components/ThemeSwitcher.svelte';
  import WatchHistoryPanel from '$lib/components/WatchHistoryPanel.svelte';
  import { api, ApiError, setStoredAuth } from '$lib/api';
  import {
    formatAuthMode,
    formatBytes,
    formatDateTime,
    formatQuotaScope,
    formatRelativeTime,
    formatTicks,
    normalizeSession,
    playbackProgressPct
  } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import {
    consumeBindVerifier,
    createClientPKCE,
    oidcErrorMessage,
    saveBindVerifier
  } from '$lib/oidc';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    AccountAuthorizedUpstream,
    AccountSummaryResponse,
    SessionView,
    UserOIDCIdentity
  } from '$lib/types';

  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let summary = $state<AccountSummaryResponse | null>(null);
  let terminatingId = $state<string | null>(null);

  // OIDC Identity binding state
  let oidcEnabled = $state(false);
  let oidcProviderName = $state('Identity');
  let oidcIdentity = $state<UserOIDCIdentity | null>(null);
  let oidcBindOpen = $state(false);
  let oidcBindPassword = $state('');
  let oidcBindStarting = $state(false);
  let oidcCompleting = $state(false);
  let oidcBindError = $state<string | null>(null);
  let oidcConfirmUnbind = $state(false);
  let oidcUnbinding = $state(false);

  // Self-service Emby / local password rotation state
  let pwCurrent = $state('');
  let pwNew = $state('');
  let pwConfirm = $state('');
  let pwSubmitting = $state(false);
  let pwError = $state<string | null>(null);

  $effect(() => {
    if (!auth.initialized || auth.bootError) return;
    if (auth.setupRequired) {
      void goto('/admin/setup', { replaceState: true });
    } else if (!auth.isAuthenticated) {
      void goto('/admin/login', { replaceState: true });
    }
  });

  async function loadSummary(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;
    try {
      const loaded = await api.getAccountSummary();
      summary = loaded;
      oidcEnabled = Boolean(loaded.oidc_enabled);
      oidcProviderName = loaded.oidc_provider_name || 'Identity';
      oidcIdentity = loaded.oidc_identity ?? null;
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('account.errorFallback');
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  async function processOIDCBindCallback() {
    if (typeof window === 'undefined') return;

    const url = new URL(window.location.href);
    const oidcErr = url.searchParams.get('oidc_error');
    const rawHash = window.location.hash.replace(/^#/, '');
    const hashParams = new URLSearchParams(rawHash);
    const bindCode = (hashParams.get('oidc_bind_code') ?? '').trim();

    if (oidcErr || bindCode) {
      url.searchParams.delete('oidc_error');
      const cleaned = url.pathname + (url.searchParams.toString() ? `?${url.searchParams.toString()}` : '');
      window.history.replaceState({}, '', cleaned);
    }

    if (oidcErr) {
      oidcBindError = oidcErrorMessage(oidcErr);
      toast.error(oidcBindError);
      return;
    }

    if (!bindCode) return;

    oidcCompleting = true;
    oidcBindError = null;
    const verifier = consumeBindVerifier();
    try {
      const bound = await api.completeAccountOIDCBind(bindCode, verifier);
      oidcIdentity = bound;
      oidcBindOpen = false;
      oidcBindPassword = '';
      toast.success(i18n.t('account.oidcToastBound', { provider: oidcProviderName || 'Identity' }));
    } catch (err) {
      if (err instanceof ApiError) {
        oidcBindError = oidcErrorMessage(err.code, err.message);
      } else {
        oidcBindError = err instanceof Error ? err.message : i18n.t('account.oidcErrBind');
      }
      toast.error(oidcBindError);
    } finally {
      oidcCompleting = false;
    }
  }

  onMount(() => {
    void (async () => {
      await auth.bootstrap();
      if (auth.isAuthenticated) {
        await loadSummary(false);
        await processOIDCBindCallback();
      }
    })();
  });

  async function handleStartOIDCBind(e: SubmitEvent) {
    e.preventDefault();
    if (oidcBindStarting) return;
    oidcBindError = null;
    if (!oidcBindPassword) {
      oidcBindError = i18n.t('oidc.err.invalidPassword');
      return;
    }
    oidcBindStarting = true;
    try {
      const { verifier, challenge } = await createClientPKCE();
      const res = await api.startAccountOIDCBind({
        current_password: oidcBindPassword,
        client_challenge: challenge,
        return_to: '/account'
      });
      saveBindVerifier(verifier);
      window.location.assign(res.authorize_url);
    } catch (err) {
      oidcBindStarting = false;
      if (err instanceof ApiError) {
        oidcBindError = oidcErrorMessage(err.code, err.message);
      } else {
        oidcBindError = err instanceof Error ? err.message : i18n.t('account.oidcErrBind');
      }
    }
  }

  async function handleUnbindOIDC() {
    if (!oidcIdentity || oidcUnbinding) return;
    oidcUnbinding = true;
    oidcBindError = null;
    try {
      await api.deleteAccountOIDC(oidcIdentity.id);
      oidcIdentity = null;
      oidcConfirmUnbind = false;
      toast.success(i18n.t('account.oidcToastUnbound', { provider: oidcProviderName || 'Identity' }));
    } catch (err) {
      oidcBindError = err instanceof Error ? err.message : i18n.t('account.oidcErrUnbind');
      toast.error(oidcBindError);
    } finally {
      oidcUnbinding = false;
    }
  }

  async function handleChangePassword(e: SubmitEvent) {
    e.preventDefault();
    pwError = null;
    const minLen = summary?.user.role === 'admin' ? 10 : 8;
    if (pwNew.length < minLen) {
      pwError = i18n.t('account.passwordErrTooShort', { min: minLen });
      return;
    }
    if (pwNew !== pwConfirm) {
      pwError = i18n.t('account.passwordErrMismatch');
      return;
    }
    pwSubmitting = true;
    try {
      const res = await api.changeAccountPassword(pwCurrent, pwNew);
      setStoredAuth(res.token, res.csrf_token);
      pwCurrent = '';
      pwNew = '';
      pwConfirm = '';
      toast.success(i18n.t('account.passwordToastUpdated', { revoked: res.revoked_tokens }));
    } catch (err) {
      pwError = err instanceof Error ? err.message : i18n.t('account.passwordErrUpdate');
    } finally {
      pwSubmitting = false;
    }
  }

  function shortSubject(sub: string): string {
    if (sub.length <= 16) return sub;
    return `${sub.slice(0, 8)}…${sub.slice(-6)}`;
  }

  async function handleTerminate(sess: SessionView) {
    terminatingId = sess.id;
    try {
      await api.terminateAccountSession(sess.id);
      toast.success(i18n.t('account.toastSessionTerminated'));
      await loadSummary(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('sessions.errTerminate'));
    } finally {
      terminatingId = null;
    }
  }

  function normalizeUpstreamCard(u: AccountAuthorizedUpstream) {
    return {
      key: u.id || u.upstream_id || u.upstream?.id || u.name || Math.random().toString(36),
      name: u.name || u.upstream_name || u.upstream?.name || u.upstream_id || i18n.t('common.upstream'),
      status: u.health_status || u.health?.status || u.status || 'unknown',
      accessMode: u.access_mode || u.permission?.access_mode || '',
      canPlayback: u.can_playback ?? u.permission?.can_playback ?? true,
      enabled: (u.enabled ?? u.permission?.enabled ?? true) && (u.upstream?.enabled ?? true),
      latencyMs: u.latency_ms ?? u.health?.latency_ms ?? 0,
      accountLabel: u.account_label || u.account?.label || ''
    };
  }

  const endpointUrl = $derived.by(() => {
    const raw = summary?.emby_endpoint || summary?.public_url || auth.embyEndpoint || auth.publicUrl;
    if (raw) return raw.replace(/\/+$/, '');
    if (typeof window !== 'undefined') return window.location.origin;
    return '';
  });

  const activeSessions = $derived(
    (summary?.active_sessions ?? []).map((s) => normalizeSession(s))
  );
  const authorizedUpstreams = $derived(
    (summary?.authorized_upstreams ?? []).map((u) => normalizeUpstreamCard(u))
  );
  const devices = $derived(summary?.devices ?? []);
</script>

<div class="min-h-screen bg-[#f6f7f9] text-zinc-950 dark:bg-[#09090b] dark:text-zinc-50">
  <!-- Floating Liquid Glass Header -->
  <header class="glass-bar sticky top-0 z-20">
    <div class="mx-auto flex h-14 max-w-5xl items-center justify-between gap-2 px-4 sm:px-6">
      <div class="flex min-w-0 items-center gap-2.5">
        <div
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg bg-zinc-950 text-xs font-semibold text-zinc-50 dark:bg-zinc-100 dark:text-zinc-950"
        >
          R
        </div>
        <div class="min-w-0">
          <p class="truncate text-sm font-semibold tracking-tight">
            {auth.serverName || 'Relay'}
          </p>
          <p class="truncate text-[11px] text-zinc-500 dark:text-zinc-400">
            {i18n.t('account.portalSubtitle')}
          </p>
        </div>
      </div>

      <div class="flex shrink-0 items-center gap-1.5 sm:gap-2">
        {#if auth.isAdmin}
          <a href="/admin" class="btn-secondary px-2.5 py-1.5 text-xs">
            <ArrowLeft class="h-3.5 w-3.5" />
            <span class="hidden sm:inline">{i18n.t('nav.adminConsole')}</span>
          </a>
        {/if}
        <LanguageSwitcher />
        <ThemeSwitcher compact />
        <button
          type="button"
          class="btn-ghost p-1.5"
          title={i18n.t('nav.signOut')}
          aria-label={i18n.t('nav.signOut')}
          onclick={() => auth.logout()}
        >
          <LogOut class="h-4 w-4" />
        </button>
      </div>
    </div>
  </header>

  <main class="mx-auto max-w-5xl space-y-5 px-4 py-6 sm:px-6">
    {#if auth.bootError}
      <div class="surface-card">
        <StatePanel
          state="error"
          title={i18n.t('boot.connectError')}
          description={auth.bootError}
          onRetry={async () => {
            await auth.bootstrap(true);
            if (auth.isAuthenticated) await loadSummary(false);
          }}
        />
      </div>
    {:else if !auth.initialized || (loading && !summary)}
      <div class="surface-card">
        <StatePanel
          state="loading"
          title={i18n.t('account.loadingTitle')}
          description={i18n.t('account.loadingDesc')}
        />
      </div>
    {:else if errorMsg && !summary}
      <div class="surface-card">
        <StatePanel
          state="error"
          title={i18n.t('account.errorTitle')}
          description={errorMsg}
          onRetry={() => loadSummary(false)}
        />
      </div>
    {:else if summary}
      <!-- Welcome + Refresh -->
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
            {summary.user.display_name || summary.user.username}
          </h1>
          <p class="tnum mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('account.quotasLine', {
              username: summary.user.username,
              sessions: summary.user.max_concurrent_sessions,
              devices: summary.user.max_devices,
              scope: formatQuotaScope('local_tracked')
            })}
          </p>
        </div>

        <button
          type="button"
          class="btn-secondary"
          disabled={refreshing}
          onclick={() => loadSummary(true)}
        >
          <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
          <span>{i18n.t('common.refresh')}</span>
        </button>
      </div>

      <!-- Emby Endpoint Card -->
      <section class="surface-card p-5">
        <div class="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
          <Tv class="h-3.5 w-3.5" />
          <span>{i18n.t('account.endpointTitle')}</span>
        </div>

        <div class="mt-3 flex flex-wrap items-center gap-2 rounded-xl border border-zinc-200/80 bg-zinc-50 px-3.5 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/60">
          <code class="min-w-0 flex-1 truncate font-mono text-xs text-zinc-900 sm:text-sm dark:text-zinc-100">
            {endpointUrl || i18n.t('account.notConfigured')}
          </code>
          {#if endpointUrl}
            <CopyButton text={endpointUrl} label={i18n.t('account.copyUrl')} />
          {/if}
        </div>

        <p class="mt-2.5 text-xs leading-relaxed text-zinc-500 dark:text-zinc-400">
          {i18n.t('account.endpointHelpPrefix')} <strong>Infuse</strong>, <strong>SenPlayer</strong>, <strong>VidHub</strong>, <strong>Fileball</strong>{i18n.t('account.endpointHelpMid')}<code class="font-mono text-zinc-700 dark:text-zinc-300">{summary.user.username}</code>{i18n.t('account.endpointHelpSuffix')}
        </p>
      </section>

      <!-- Account Security Grid: Identity SSO Linking + Emby Local Password -->
      <div class="grid grid-cols-1 gap-5 {oidcEnabled || oidcIdentity ? 'lg:grid-cols-2' : ''}">
        {#if oidcEnabled || oidcIdentity}
          <section class="surface-card flex flex-col justify-between p-5">
            <div class="space-y-4">
              <div class="flex items-start justify-between gap-3">
                <div>
                  <div class="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                    <KeyRound class="h-3.5 w-3.5" />
                    <span>{i18n.t('account.oidcTitle')}</span>
                  </div>
                  <p class="mt-1.5 text-xs leading-relaxed text-zinc-500 dark:text-zinc-400">
                    {i18n.t('account.oidcSubtitle', { provider: oidcProviderName || 'Identity' })}
                  </p>
                </div>
                <StatusBadge
                  status={oidcIdentity ? 'enabled' : 'pending'}
                  label={oidcIdentity
                    ? i18n.t('account.oidcLinkedBadge')
                    : i18n.t('account.oidcUnlinkedBadge')}
                />
              </div>

              {#if oidcCompleting}
                <div class="flex items-center gap-2 rounded-xl border border-zinc-200/80 bg-zinc-50 px-3.5 py-3 text-xs text-zinc-700 dark:border-zinc-800 dark:bg-zinc-900/50 dark:text-zinc-300">
                  <Loader2 class="h-4 w-4 animate-spin" />
                  <span>{i18n.t('account.oidcCompletingBind', { provider: oidcProviderName || 'Identity' })}</span>
                </div>
              {/if}

              {#if oidcBindError}
                <div
                  role="alert"
                  class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300"
                >
                  {oidcBindError}
                </div>
              {/if}

              {#if !oidcEnabled && oidcIdentity}
                <div class="rounded-xl border border-amber-500/25 bg-amber-500/8 px-3.5 py-2.5 text-xs text-amber-800 dark:text-amber-300">
                  {i18n.t('account.oidcDisabledNotice')}
                </div>
              {/if}

              {#if oidcIdentity}
                <dl class="grid grid-cols-1 gap-2.5 rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3.5 text-xs sm:grid-cols-2 dark:border-zinc-800 dark:bg-zinc-900/50">
                  <div>
                    <dt class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('account.oidcFieldProvider')}</dt>
                    <dd class="mt-0.5 truncate font-medium text-zinc-900 dark:text-zinc-100">
                      {oidcProviderName || 'Identity'}
                      <span class="block truncate font-mono text-[10px] font-normal text-zinc-500 dark:text-zinc-400">
                        {oidcIdentity.issuer}
                      </span>
                    </dd>
                  </div>
                  <div>
                    <dt class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('account.oidcFieldAccount')}</dt>
                    <dd class="mt-0.5 truncate font-medium text-zinc-900 dark:text-zinc-100">
                      {oidcIdentity.display_name || oidcIdentity.preferred_username || oidcIdentity.display_email || shortSubject(oidcIdentity.subject)}
                      {#if oidcIdentity.display_email}
                        <span class="block truncate font-mono text-[10px] font-normal text-zinc-500 dark:text-zinc-400">
                          {oidcIdentity.display_email}
                        </span>
                      {/if}
                    </dd>
                  </div>
                  <div>
                    <dt class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('account.oidcFieldSubject')}</dt>
                    <dd class="mt-0.5 font-mono text-[11px] text-zinc-700 dark:text-zinc-300" title={oidcIdentity.subject}>
                      {shortSubject(oidcIdentity.subject)}
                    </dd>
                  </div>
                  <div>
                    <dt class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('account.oidcFieldLastUsed')}</dt>
                    <dd class="tnum mt-0.5 text-zinc-700 dark:text-zinc-300" title={oidcIdentity.last_used_at ? formatDateTime(oidcIdentity.last_used_at) : ''}>
                      {oidcIdentity.last_used_at ? formatRelativeTime(oidcIdentity.last_used_at) : i18n.t('time.never')}
                    </dd>
                  </div>
                </dl>

                <div class="flex flex-wrap items-center justify-between gap-2 pt-1">
                  <span class="tnum text-[11px] text-zinc-400 dark:text-zinc-500" title={formatDateTime(oidcIdentity.created_at)}>
                    {i18n.t('account.oidcFieldLinkedAt')}: {formatRelativeTime(oidcIdentity.created_at)}
                  </span>
                  {#if oidcConfirmUnbind}
                    <div class="flex items-center gap-1.5">
                      <button
                        type="button"
                        class="btn-secondary px-2.5 py-1.5 text-xs"
                        disabled={oidcUnbinding}
                        onclick={() => (oidcConfirmUnbind = false)}
                      >
                        {i18n.t('common.cancel')}
                      </button>
                      <button
                        type="button"
                        class="btn-danger px-2.5 py-1.5 text-xs"
                        disabled={oidcUnbinding}
                        onclick={handleUnbindOIDC}
                      >
                        <Unlink class="h-3.5 w-3.5" />
                        <span>{oidcUnbinding ? i18n.t('account.oidcUnbinding') : i18n.t('account.oidcUnbindConfirm')}</span>
                      </button>
                    </div>
                  {:else}
                    <button
                      type="button"
                      class="btn-danger px-2.5 py-1.5 text-xs"
                      onclick={() => (oidcConfirmUnbind = true)}
                    >
                      <Unlink class="h-3.5 w-3.5" />
                      <span>{i18n.t('account.oidcUnbindBtn')}</span>
                    </button>
                  {/if}
                </div>
              {:else if oidcBindOpen}
                <form onsubmit={handleStartOIDCBind} class="space-y-3 rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/50">
                  <div>
                    <p class="text-xs font-medium text-zinc-900 dark:text-zinc-100">
                      {i18n.t('account.oidcBindConfirmTitle', { provider: oidcProviderName || 'Identity' })}
                    </p>
                    <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                      {i18n.t('account.oidcBindConfirmDesc', { provider: oidcProviderName || 'Identity' })}
                    </p>
                  </div>
                  <input
                    type="password"
                    class="input-field text-xs"
                    bind:value={oidcBindPassword}
                    autocomplete="current-password"
                    placeholder={i18n.t('account.oidcCurrentPasswordPlaceholder')}
                    required
                  />
                  <div class="flex items-center justify-end gap-2">
                    <button
                      type="button"
                      class="btn-secondary px-3 py-1.5 text-xs"
                      disabled={oidcBindStarting}
                      onclick={() => {
                        oidcBindOpen = false;
                        oidcBindPassword = '';
                        oidcBindError = null;
                      }}
                    >
                      {i18n.t('common.cancel')}
                    </button>
                    <button
                      type="submit"
                      class="btn-primary px-3 py-1.5 text-xs"
                      disabled={oidcBindStarting || !oidcBindPassword}
                    >
                      {#if oidcBindStarting}
                        <Loader2 class="h-3.5 w-3.5 animate-spin" />
                        <span>{i18n.t('account.oidcBinding')}</span>
                      {:else}
                        <Link2 class="h-3.5 w-3.5" />
                        <span>{i18n.t('account.oidcContinueBind', { provider: oidcProviderName || 'Identity' })}</span>
                      {/if}
                    </button>
                  </div>
                </form>
              {:else if oidcEnabled}
                <div class="pt-1">
                  <button
                    type="button"
                    class="btn-primary"
                    onclick={() => {
                      oidcBindError = null;
                      oidcBindPassword = '';
                      oidcBindOpen = true;
                    }}
                  >
                    <Link2 class="h-3.5 w-3.5" />
                    <span>{i18n.t('account.oidcBindBtn', { provider: oidcProviderName || 'Identity' })}</span>
                  </button>
                </div>
              {/if}
            </div>
          </section>
        {/if}

        <!-- Emby Client & Local Password Self-Service Rotation -->
        <section class="surface-card p-5">
          <div class="flex items-center gap-2 text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
            <Lock class="h-3.5 w-3.5" />
            <span>{i18n.t('account.passwordTitle')}</span>
          </div>
          <p class="mt-1.5 text-xs leading-relaxed text-zinc-500 dark:text-zinc-400">
            {i18n.t('account.passwordSubtitle')}
          </p>

          {#if pwError}
            <div
              role="alert"
              class="mt-3 rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300"
            >
              {pwError}
            </div>
          {/if}

          <form onsubmit={handleChangePassword} class="mt-3.5 space-y-3">
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="acct-pw-cur">
                {i18n.t('account.passwordCurrent')}
              </label>
              <input
                id="acct-pw-cur"
                type="password"
                class="input-field text-xs"
                bind:value={pwCurrent}
                autocomplete="current-password"
                required
              />
            </div>

            <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div>
                <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="acct-pw-new">
                  {i18n.t('account.passwordNew')}
                </label>
                <input
                  id="acct-pw-new"
                  type="password"
                  class="input-field text-xs"
                  bind:value={pwNew}
                  autocomplete="new-password"
                  placeholder={i18n.t('account.passwordMinHint', {
                    min: summary.user.role === 'admin' ? 10 : 8
                  })}
                  required
                />
              </div>
              <div>
                <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="acct-pw-confirm">
                  {i18n.t('account.passwordConfirm')}
                </label>
                <input
                  id="acct-pw-confirm"
                  type="password"
                  class="input-field text-xs"
                  bind:value={pwConfirm}
                  autocomplete="new-password"
                  required
                />
              </div>
            </div>

            <div class="flex justify-end pt-1">
              <button
                type="submit"
                class="btn-secondary"
                disabled={pwSubmitting || !pwCurrent || !pwNew || !pwConfirm}
              >
                {#if pwSubmitting}
                  <Loader2 class="h-3.5 w-3.5 animate-spin" />
                  <span>{i18n.t('account.passwordSubmitting')}</span>
                {:else}
                  <Lock class="h-3.5 w-3.5" />
                  <span>{i18n.t('account.passwordSubmit')}</span>
                {/if}
              </button>
            </div>
          </form>
        </section>
      </div>

      <!-- My Watch History & Favorites -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <History class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('watch.sectionTitle')}
            </h2>
          </div>
        </div>
        <div class="p-4">
          <WatchHistoryPanel mode="account" />
        </div>
      </section>

      <!-- Authorized Upstreams -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <Server class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('account.authorizedUpstreams', { count: authorizedUpstreams.length })}
            </h2>
          </div>
        </div>

        {#if authorizedUpstreams.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('account.noUpstreamsTitle')}
            description={i18n.t('account.noUpstreamsDesc')}
          />
        {:else}
          <div class="grid grid-cols-1 gap-px bg-zinc-200/70 sm:grid-cols-2 dark:bg-zinc-800">
            {#each authorizedUpstreams as up (up.key)}
              <div class="flex items-start justify-between gap-3 bg-white p-4 dark:bg-[#111114]">
                <div class="min-w-0">
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                      {up.name}
                    </span>
                    <StatusBadge status={up.enabled ? up.status : 'disabled'} />
                  </div>
                  <p class="mt-1 text-xs text-zinc-500 dark:text-zinc-400">
                    {#if up.accessMode}
                      {formatAuthMode(up.accessMode)} ·
                    {/if}
                    {i18n.t('account.playbackLabel', {
                      status: up.canPlayback ? i18n.t('common.allowed') : i18n.t('common.readOnly')
                    })}
                    {#if up.accountLabel}
                      · {up.accountLabel}
                    {/if}
                  </p>
                </div>
                {#if up.latencyMs > 0}
                  <span class="tnum shrink-0 font-mono text-xs text-zinc-500 dark:text-zinc-400">
                    {up.latencyMs} ms
                  </span>
                {/if}
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- Active Playback Sessions -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <Activity class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('account.activeSessions', { count: activeSessions.length })}
            </h2>
          </div>
        </div>

        {#if activeSessions.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('account.noActiveSessionsTitle')}
            description={i18n.t('account.noActiveSessionsDesc')}
          />
        {:else}
          <div class="divide-y divide-zinc-200/70 dark:divide-zinc-800">
            {#each activeSessions as sess (sess.id)}
              {@const pct = playbackProgressPct(sess.position_ticks, sess.runtime_ticks)}
              <div class="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5">
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <p class="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                      {sess.item_title || sess.virtual_item_id}
                    </p>
                    <StatusBadge status={sess.state} />
                  </div>
                  <p class="tnum mt-1 text-xs text-zinc-500 dark:text-zinc-400">
                    {sess.client_name || i18n.t('common.embyClient')} ({sess.device_name || sess.device_id}) · {sess.upstream_name || sess.upstream_id} · {formatBytes(sess.bytes_sent)}
                  </p>
                  <div class="tnum mt-2 flex items-center gap-2">
                    <div class="h-1.5 w-28 overflow-hidden rounded-full bg-zinc-200 dark:bg-zinc-800">
                      <div
                        class="h-full rounded-full bg-zinc-900 dark:bg-zinc-100"
                        style="width: {pct}%"
                      ></div>
                    </div>
                    <span class="font-mono text-[11px] text-zinc-600 dark:text-zinc-400">
                      {formatTicks(sess.position_ticks)} / {formatTicks(sess.runtime_ticks)}
                    </span>
                  </div>
                </div>

                <button
                  type="button"
                  class="btn-danger"
                  disabled={terminatingId === sess.id}
                  onclick={() => handleTerminate(sess)}
                >
                  <StopCircle class="h-3.5 w-3.5" />
                  <span>
                    {terminatingId === sess.id
                      ? i18n.t('sessions.stopping')
                      : i18n.t('sessions.terminate')}
                  </span>
                </button>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- Registered Devices -->
      <section class="surface-card overflow-hidden">
        <div class="flex items-center justify-between border-b border-zinc-200/70 px-4 py-3 dark:border-zinc-800">
          <div class="flex items-center gap-2">
            <Smartphone class="h-4 w-4 text-zinc-500" />
            <h2 class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('account.yourDevices', { count: devices.length })}
            </h2>
          </div>
        </div>

        {#if devices.length === 0}
          <StatePanel
            state="empty"
            compact
            title={i18n.t('account.noDevicesTitle')}
            description={i18n.t('account.noDevicesDesc')}
          />
        {:else}
          <div class="overflow-x-auto">
            <table class="w-full text-left text-xs">
              <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
                <tr>
                  <th class="px-4 py-2.5">{i18n.t('account.colDevice')}</th>
                  <th class="px-4 py-2.5">{i18n.t('account.colClient')}</th>
                  <th class="px-4 py-2.5">{i18n.t('account.colLastSeen')}</th>
                  <th class="px-4 py-2.5">{i18n.t('account.colStatus')}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
                {#each devices as dev (dev.id)}
                  <tr class="hover:bg-zinc-50/70 dark:hover:bg-zinc-900/40">
                    <td class="px-4 py-2.5 font-medium text-zinc-900 dark:text-zinc-100">
                      {dev.device_name || i18n.t('common.unnamedDevice')}
                    </td>
                    <td class="px-4 py-2.5 text-zinc-600 dark:text-zinc-400">
                      {dev.client_name}{dev.client_version ? ` v${dev.client_version}` : ''}
                    </td>
                    <td class="tnum px-4 py-2.5 text-zinc-500 dark:text-zinc-400" title={formatDateTime(dev.last_seen_at)}>
                      {formatRelativeTime(dev.last_seen_at)}
                    </td>
                    <td class="px-4 py-2.5">
                      <StatusBadge
                        status={dev.is_blocked ? 'blocked' : 'allowed'}
                        label={dev.is_blocked ? i18n.t('status.blocked') : i18n.t('status.allowed')}
                      />
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        {/if}
      </section>
    {/if}
  </main>
</div>

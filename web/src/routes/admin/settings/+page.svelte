<script lang="ts">
  import { onMount } from 'svelte';
  import { Activity, CheckCircle2, KeyRound, Loader2, Save, Search, Shield, Tv, XCircle } from 'lucide-svelte';
  import CopyButton from '$lib/components/CopyButton.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { api } from '$lib/api';
  import { parseMultilineList, canonicalTransportDefault } from '$lib/format';

  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';

  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    OIDCProbeReport,
    OIDCTokenAuthMethod,
    SchedulerDefaultMode,
    SearchDiagnosticReport,
    TransportDefaultMode
  } from '$lib/types';

  let loading = $state(true);
  let errorMsg = $state<string | null>(null);
  let saving = $state(false);
  let saveError = $state<string | null>(null);

  let serverName = $state('');
  let publicUrl = $state('');
  let trustedProxiesText = $state('');
  let maskLogIps = $state(true);
  let transportDefaultMode = $state<TransportDefaultMode>('auto');
  let transportDisabledClientsText = $state('');
  let schedulerDefaultMode = $state<SchedulerDefaultMode>('balanced');

  // Federated Search Settings
  let searchMaxConcurrency = $state(8);
  let searchUpstreamTimeoutMs = $state(5000);
  let searchGracePeriodMs = $state(1000);
  let searchTotalTimeoutMs = $state(6000);
  let searchCacheTtlSeconds = $state(60);
  let searchMaxResultsPerUpstream = $state(50);
  let searchBackgroundCompletion = $state(true);
  let searchDeduplication = $state(true);

  // OpenID Connect (Identity / auth.ggto.de) Settings
  let oidcEnabled = $state(false);
  let oidcProviderName = $state('Identity');
  let oidcIssuer = $state('https://auth.ggto.de');
  let oidcClientId = $state('');
  let oidcClientSecret = $state('');
  let oidcHasClientSecret = $state(false);
  let oidcClearClientSecret = $state(false);
  let oidcTokenAuthMethod = $state<OIDCTokenAuthMethod>('client_secret_basic');
  let oidcScopes = $state('openid profile email');
  let oidcRedirectUri = $state('');
  let oidcServerEffectiveRedirect = $state('');
  let oidcServerBackchannelUri = $state('');
  let oidcProbing = $state(false);
  let oidcProbeError = $state<string | null>(null);
  let oidcProbeReport = $state<OIDCProbeReport | null>(null);

  const schedulerModes: {
    id: SchedulerDefaultMode;
    labelKey: MessageKey;
    descKey: MessageKey;
  }[] = [
    { id: 'balanced', labelKey: 'scheduler.modeBalanced', descKey: 'scheduler.modeBalancedDesc' },
    { id: 'quality_first', labelKey: 'scheduler.modeQuality', descKey: 'scheduler.modeQualityDesc' },
    { id: 'speed_first', labelKey: 'scheduler.modeSpeed', descKey: 'scheduler.modeSpeedDesc' },
    { id: 'primary_first', labelKey: 'scheduler.modePrimary', descKey: 'scheduler.modePrimaryDesc' }
  ];

  // Live Search Diagnostics
  let diagQuery = $state('');
  let diagMode = $state<'items' | 'hints'>('items');
  let diagBypassCache = $state(false);
  let diagRunning = $state(false);
  let diagError = $state<string | null>(null);
  let diagReport = $state<SearchDiagnosticReport | null>(null);

  type ClientKey = 'infuse' | 'senplayer' | 'vidhub' | 'fileball' | 'emby';
  let activeClient = $state<ClientKey>('infuse');

  const resolvedEndpoint = $derived.by(() => {
    const trimmed = publicUrl.trim().replace(/\/+$/, '');
    if (trimmed) return trimmed;
    if (auth.embyEndpoint) return auth.embyEndpoint;
    if (typeof window !== 'undefined') return window.location.origin;
    return 'https://relay.example.com';
  });

  const computedOIDCRedirectUri = $derived.by(() => {
    const override = oidcRedirectUri.trim();
    if (override) return override;
    if (publicUrl.trim()) {
      return `${publicUrl.trim().replace(/\/+$/, '')}/api/v1/auth/oidc/callback`;
    }
    if (oidcServerEffectiveRedirect) return oidcServerEffectiveRedirect;
    return `${resolvedEndpoint}/api/v1/auth/oidc/callback`;
  });

  const computedOIDCBackchannelUri = $derived.by(() => {
    const redir = computedOIDCRedirectUri;
    try {
      const parsed = new URL(redir);
      return `${parsed.origin}/api/v1/auth/oidc/backchannel-logout`;
    } catch {
      return oidcServerBackchannelUri || `${resolvedEndpoint}/api/v1/auth/oidc/backchannel-logout`;
    }
  });

  const clientGuideKeys: Record<
    ClientKey,
    { nameKey: MessageKey; stepKeys: [MessageKey, MessageKey, MessageKey]; noteKey: MessageKey }
  > = {
    infuse: {
      nameKey: 'settings.guide.infuse.name',
      stepKeys: [
        'settings.guide.infuse.step1',
        'settings.guide.infuse.step2',
        'settings.guide.infuse.step3'
      ],
      noteKey: 'settings.guide.infuse.note'
    },
    senplayer: {
      nameKey: 'settings.guide.senplayer.name',
      stepKeys: [
        'settings.guide.senplayer.step1',
        'settings.guide.senplayer.step2',
        'settings.guide.senplayer.step3'
      ],
      noteKey: 'settings.guide.senplayer.note'
    },
    vidhub: {
      nameKey: 'settings.guide.vidhub.name',
      stepKeys: [
        'settings.guide.vidhub.step1',
        'settings.guide.vidhub.step2',
        'settings.guide.vidhub.step3'
      ],
      noteKey: 'settings.guide.vidhub.note'
    },
    fileball: {
      nameKey: 'settings.guide.fileball.name',
      stepKeys: [
        'settings.guide.fileball.step1',
        'settings.guide.fileball.step2',
        'settings.guide.fileball.step3'
      ],
      noteKey: 'settings.guide.fileball.note'
    },
    emby: {
      nameKey: 'settings.guide.emby.name',
      stepKeys: [
        'settings.guide.emby.step1',
        'settings.guide.emby.step2',
        'settings.guide.emby.step3'
      ],
      noteKey: 'settings.guide.emby.note'
    }
  };

  async function loadSettings() {
    loading = true;
    errorMsg = null;
    try {
      const s = await api.getSettings();
      serverName = s.server_name || 'Relay';
      publicUrl = s.public_url || '';
      trustedProxiesText = (s.trusted_proxies ?? []).join('\n');
      maskLogIps = Boolean(s.mask_log_ips);
      transportDefaultMode = canonicalTransportDefault(s.transport_default_mode);

      transportDisabledClientsText = (s.transport_disabled_clients ?? []).join('\n');
      schedulerDefaultMode = (s.scheduler_default_mode as SchedulerDefaultMode) || 'balanced';
      searchMaxConcurrency = s.search_max_concurrency ?? 8;
      searchUpstreamTimeoutMs = s.search_upstream_timeout_ms ?? 5000;
      searchGracePeriodMs = s.search_grace_period_ms ?? 1000;
      searchTotalTimeoutMs = s.search_total_timeout_ms ?? 6000;
      searchCacheTtlSeconds = s.search_cache_ttl_seconds ?? 60;
      searchMaxResultsPerUpstream = s.search_max_results_per_upstream ?? 50;
      searchBackgroundCompletion = s.search_background_completion ?? true;
      searchDeduplication = s.search_deduplication ?? true;
      oidcEnabled = Boolean(s.oidc_enabled);
      oidcProviderName = s.oidc_provider_name || 'Identity';
      oidcIssuer = s.oidc_issuer || 'https://auth.ggto.de';
      oidcClientId = s.oidc_client_id || '';
      oidcClientSecret = '';
      oidcHasClientSecret = Boolean(s.oidc_has_client_secret);
      oidcClearClientSecret = false;
      oidcTokenAuthMethod = (s.oidc_token_auth_method as OIDCTokenAuthMethod) || 'client_secret_basic';
      oidcScopes = s.oidc_scopes || 'openid profile email';
      oidcRedirectUri = s.oidc_redirect_uri || '';
      oidcServerEffectiveRedirect = s.oidc_effective_redirect_uri || '';
      oidcServerBackchannelUri = s.oidc_backchannel_logout_uri || '';
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('settings.errorFallback');
    } finally {
      loading = false;
    }
  }

  async function handleSave(e: SubmitEvent) {
    e.preventDefault();
    saving = true;
    saveError = null;
    try {
      const updated = await api.updateSettings({
        server_name: serverName.trim() || 'Relay',
        public_url: publicUrl.trim(),
        trusted_proxies: parseMultilineList(trustedProxiesText),
        mask_log_ips: maskLogIps,
        transport_default_mode: transportDefaultMode,
        transport_disabled_clients: parseMultilineList(transportDisabledClientsText),
        scheduler_default_mode: schedulerDefaultMode,
        search_max_concurrency: Number(searchMaxConcurrency),
        search_upstream_timeout_ms: Number(searchUpstreamTimeoutMs),
        search_grace_period_ms: Number(searchGracePeriodMs),
        search_total_timeout_ms: Number(searchTotalTimeoutMs),
        search_cache_ttl_seconds: Number(searchCacheTtlSeconds),
        search_max_results_per_upstream: Number(searchMaxResultsPerUpstream),
        search_background_completion: searchBackgroundCompletion,
        search_deduplication: searchDeduplication,
        oidc_enabled: oidcEnabled,
        oidc_provider_name: oidcProviderName.trim() || 'Identity',
        oidc_issuer: oidcIssuer.trim(),
        oidc_client_id: oidcClientId.trim(),
        oidc_client_secret: oidcClientSecret.trim() ? oidcClientSecret.trim() : undefined,
        oidc_clear_client_secret: oidcClearClientSecret || undefined,
        oidc_token_auth_method: oidcTokenAuthMethod,
        oidc_scopes: oidcScopes.trim() || 'openid profile email',
        oidc_redirect_uri: oidcRedirectUri.trim()
      });
      serverName = updated.server_name;
      publicUrl = updated.public_url;
      trustedProxiesText = (updated.trusted_proxies ?? []).join('\n');
      maskLogIps = updated.mask_log_ips;
      transportDefaultMode = canonicalTransportDefault(updated.transport_default_mode);

      transportDisabledClientsText = (updated.transport_disabled_clients ?? []).join('\n');
      schedulerDefaultMode =
        (updated.scheduler_default_mode as SchedulerDefaultMode) || schedulerDefaultMode;
      searchMaxConcurrency = updated.search_max_concurrency ?? searchMaxConcurrency;
      searchUpstreamTimeoutMs = updated.search_upstream_timeout_ms ?? searchUpstreamTimeoutMs;
      searchGracePeriodMs = updated.search_grace_period_ms ?? searchGracePeriodMs;
      searchTotalTimeoutMs = updated.search_total_timeout_ms ?? searchTotalTimeoutMs;
      searchCacheTtlSeconds = updated.search_cache_ttl_seconds ?? searchCacheTtlSeconds;
      searchMaxResultsPerUpstream =
        updated.search_max_results_per_upstream ?? searchMaxResultsPerUpstream;
      searchBackgroundCompletion =
        updated.search_background_completion ?? searchBackgroundCompletion;
      searchDeduplication = updated.search_deduplication ?? searchDeduplication;
      oidcEnabled = Boolean(updated.oidc_enabled);
      oidcProviderName = updated.oidc_provider_name || 'Identity';
      oidcIssuer = updated.oidc_issuer || 'https://auth.ggto.de';
      oidcClientId = updated.oidc_client_id || '';
      oidcClientSecret = '';
      oidcHasClientSecret = Boolean(updated.oidc_has_client_secret);
      oidcClearClientSecret = false;
      oidcTokenAuthMethod =
        (updated.oidc_token_auth_method as OIDCTokenAuthMethod) || oidcTokenAuthMethod;
      oidcScopes = updated.oidc_scopes || 'openid profile email';
      oidcRedirectUri = updated.oidc_redirect_uri || '';
      oidcServerEffectiveRedirect = updated.oidc_effective_redirect_uri || '';
      oidcServerBackchannelUri = updated.oidc_backchannel_logout_uri || '';
      auth.serverName = updated.server_name;
      auth.publicUrl = updated.public_url;
      toast.success(i18n.t('settings.toastSaved'));
    } catch (err) {
      saveError = err instanceof Error ? err.message : i18n.t('settings.errSave');
    } finally {
      saving = false;
    }
  }

  async function handleTestOIDC() {
    oidcProbing = true;
    oidcProbeError = null;
    try {
      const report = await api.testOIDCSettings({
        oidc_issuer: oidcIssuer.trim(),
        oidc_client_id: oidcClientId.trim(),
        oidc_client_secret: oidcClientSecret.trim() || undefined,
        oidc_clear_client_secret: oidcClearClientSecret || undefined,
        oidc_token_auth_method: oidcTokenAuthMethod
      });
      oidcProbeReport = report;
      if (report.ok) {
        toast.success(
          i18n.t('oidc.testPassed', {
            ms: report.latency_ms,
            keys: report.jwks_key_count
          })
        );
      } else {
        oidcProbeError = report.error || i18n.t('oidc.testFailed');
      }
    } catch (err) {
      oidcProbeError = err instanceof Error ? err.message : i18n.t('oidc.testFailed');
    } finally {
      oidcProbing = false;
    }
  }

  async function handleDiagnose(e: SubmitEvent) {
    e.preventDefault();
    const q = diagQuery.trim();
    if (!q) return;
    diagRunning = true;
    diagError = null;
    try {
      diagReport = await api.diagnoseSearch({
        query: q,
        mode: diagMode,
        item_types: diagMode === 'items' ? ['Movie', 'Series'] : undefined,
        limit: 50,
        bypass_cache: diagBypassCache
      });
    } catch (err) {
      diagError = err instanceof Error ? err.message : i18n.t('search.diagErr');
    } finally {
      diagRunning = false;
    }
  }

  function upstreamStatusLabel(status: string): string {
    switch (status) {
      case 'ok':
        return i18n.t('search.diagStatusOk');
      case 'empty':
        return i18n.t('search.diagStatusEmpty');
      case 'timeout':
        return i18n.t('search.diagStatusTimeout');
      case 'error':
        return i18n.t('search.diagStatusError');
      case 'skipped_cooldown':
        return i18n.t('search.diagStatusCooldown');
      case 'pending_background':
        return i18n.t('search.diagStatusBg');
      default:
        return status;
    }
  }

  function upstreamStatusClass(status: string): string {
    switch (status) {
      case 'ok':
        return 'border-emerald-500/25 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300';
      case 'empty':
        return 'border-zinc-300/70 bg-zinc-100 text-zinc-600 dark:border-zinc-700 dark:bg-zinc-800 dark:text-zinc-300';
      case 'pending_background':
        return 'border-sky-500/25 bg-sky-500/10 text-sky-700 dark:text-sky-300';
      case 'skipped_cooldown':
      case 'timeout':
        return 'border-amber-500/25 bg-amber-500/10 text-amber-700 dark:text-amber-300';
      default:
        return 'border-rose-500/25 bg-rose-500/10 text-rose-700 dark:text-rose-300';
    }
  }

  onMount(() => {
    void loadSettings();
  });
</script>

<div class="space-y-5">
  <div>
    <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
      {i18n.t('settings.title')}
    </h2>
    <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
      {i18n.t('settings.subtitle')}
    </p>
  </div>

  {#if loading}
    <div class="surface-card">
      <StatePanel state="loading" title={i18n.t('settings.loadingTitle')} />
    </div>
  {:else if errorMsg}
    <div class="surface-card">
      <StatePanel
        state="error"
        title={i18n.t('settings.errorTitle')}
        description={errorMsg}
        onRetry={loadSettings}
      />
    </div>
  {:else}
    <div class="grid grid-cols-1 gap-5 xl:grid-cols-12">
      <!-- Gateway Settings Form -->
      <form onsubmit={handleSave} class="surface-card space-y-4 p-5 xl:col-span-7">
        <div class="flex items-center gap-2 border-b border-zinc-200/70 pb-3 dark:border-zinc-800">
          <Shield class="h-4 w-4 text-zinc-500" />
          <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-600 dark:text-zinc-400">
            {i18n.t('settings.policySection')}
          </h3>
        </div>

        {#if saveError}
          <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300">
            {saveError}
          </div>
        {/if}

        <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <div>
            <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="set-name">
              {i18n.t('settings.serverName')}
            </label>
            <input
              id="set-name"
              class="input-field"
              bind:value={serverName}
              placeholder="Relay"
              required
            />
          </div>

          <div>
            <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="set-url">
              {i18n.t('settings.publicUrl')}
            </label>
            <input
              id="set-url"
              type="url"
              class="input-field font-mono"
              bind:value={publicUrl}
              placeholder="https://relay.example.com"
            />
          </div>
        </div>

        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="set-proxies">
            {i18n.t('settings.trustedProxies')}
          </label>
          <textarea
            id="set-proxies"
            rows="4"
            class="input-field font-mono text-xs"
            bind:value={trustedProxiesText}
            placeholder="127.0.0.1/32&#10;::1/128&#10;10.0.0.0/8"
          ></textarea>
          <p class="mt-1.5 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
            {i18n.t('settings.trustedProxiesHelpBefore')}
            <code class="font-mono">X-Forwarded-For</code> /
            <code class="font-mono">X-Real-IP</code> /
            <code class="font-mono">Forwarded</code>
            {i18n.t('settings.trustedProxiesHelpAfter')}
          </p>
        </div>

        <label class="flex items-start gap-2.5 rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3 text-xs dark:border-zinc-800 dark:bg-zinc-900/50">
          <input type="checkbox" bind:checked={maskLogIps} class="mt-0.5 rounded border-zinc-300" />
          <span>
            <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
              {i18n.t('settings.maskLogIps')}
            </strong>
            <span class="text-zinc-500 dark:text-zinc-400">
              {i18n.t('settings.maskLogIpsDesc')}
            </span>
          </span>
        </label>

        <!-- OpenID Connect (Identity / auth.ggto.de) Single Sign-On -->
        <div class="space-y-3.5 rounded-xl border border-zinc-200/80 bg-zinc-50/60 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/40">
          <div class="flex flex-wrap items-start justify-between gap-2">
            <div>
              <div class="flex items-center gap-1.5">
                <KeyRound class="h-3.5 w-3.5 text-zinc-500" />
                <h4 class="text-xs font-semibold tracking-tight text-zinc-900 dark:text-zinc-100">
                  {i18n.t('oidc.settingsTitle')}
                </h4>
              </div>
              <p class="mt-0.5 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
                {i18n.t('oidc.settingsSubtitle')}
              </p>
            </div>
            <button
              type="button"
              class="btn-secondary px-2.5 py-1.5 text-xs"
              disabled={oidcProbing || !oidcIssuer.trim()}
              onclick={handleTestOIDC}
            >
              {#if oidcProbing}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
                <span>{i18n.t('oidc.testingBtn')}</span>
              {:else}
                <Activity class="h-3.5 w-3.5" />
                <span>{i18n.t('oidc.testBtn')}</span>
              {/if}
            </button>
          </div>

          <label class="flex items-start gap-2.5 rounded-xl border border-zinc-200/80 bg-white/75 p-3 text-xs dark:border-zinc-800 dark:bg-zinc-950/40">
            <input type="checkbox" bind:checked={oidcEnabled} class="mt-0.5 rounded border-zinc-300" />
            <span>
              <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
                {i18n.t('oidc.enableLabel')}
              </strong>
              <span class="text-[11px] text-zinc-500 dark:text-zinc-400">
                {i18n.t('oidc.enableDesc')}
              </span>
            </span>
          </label>

          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-name">
                {i18n.t('oidc.providerNameLabel')}
              </label>
              <input
                id="set-oidc-name"
                class="input-field text-xs"
                bind:value={oidcProviderName}
                placeholder="Identity"
              />
            </div>

            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-issuer">
                {i18n.t('oidc.issuerLabel')}
              </label>
              <input
                id="set-oidc-issuer"
                type="url"
                class="input-field font-mono text-xs"
                bind:value={oidcIssuer}
                placeholder="https://auth.ggto.de"
              />
            </div>

            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-client-id">
                {i18n.t('oidc.clientIdLabel')}
              </label>
              <input
                id="set-oidc-client-id"
                class="input-field font-mono text-xs"
                bind:value={oidcClientId}
                placeholder="relay-gateway"
              />
            </div>

            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-auth-method">
                {i18n.t('oidc.authMethodLabel')}
              </label>
              <select
                id="set-oidc-auth-method"
                class="input-field text-xs"
                bind:value={oidcTokenAuthMethod}
              >
                <option value="client_secret_basic">{i18n.t('oidc.authMethodBasic')}</option>
                <option value="client_secret_post">{i18n.t('oidc.authMethodPost')}</option>
                <option value="none">{i18n.t('oidc.authMethodNone')}</option>
              </select>
            </div>
          </div>

          {#if oidcTokenAuthMethod !== 'none'}
            <div>
              <div class="mb-1 flex flex-wrap items-center justify-between gap-2">
                <label class="text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-secret">
                  {i18n.t('oidc.clientSecretLabel')}
                  {#if oidcHasClientSecret && !oidcClearClientSecret}
                    <span class="font-normal text-zinc-400">{i18n.t('oidc.clientSecretKeep')}</span>
                  {/if}
                </label>
                {#if oidcHasClientSecret}
                  <div class="flex items-center gap-2">
                    {#if oidcClearClientSecret}
                      <span class="text-[11px] text-amber-600 dark:text-amber-400">
                        {i18n.t('oidc.clearSecretPending')}
                      </span>
                      <button
                        type="button"
                        class="text-[11px] font-medium text-zinc-500 underline hover:text-zinc-800 dark:hover:text-zinc-200"
                        onclick={() => (oidcClearClientSecret = false)}
                      >
                        {i18n.t('common.cancel')}
                      </button>
                    {:else}
                      <span class="rounded-full border border-emerald-500/25 bg-emerald-500/10 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
                        {i18n.t('oidc.clientSecretStoredBadge')}
                      </span>
                      <button
                        type="button"
                        class="text-[11px] font-medium text-rose-600 hover:underline dark:text-rose-400"
                        onclick={() => {
                          oidcClearClientSecret = true;
                          oidcClientSecret = '';
                        }}
                      >
                        {i18n.t('oidc.clearSecretBtn')}
                      </button>
                    {/if}
                  </div>
                {/if}
              </div>
              <input
                id="set-oidc-secret"
                type="password"
                autocomplete="new-password"
                class="input-field font-mono text-xs"
                bind:value={oidcClientSecret}
                oninput={() => {
                  if (oidcClientSecret.trim()) oidcClearClientSecret = false;
                }}
                placeholder={oidcHasClientSecret && !oidcClearClientSecret ? '••••••••••••••••••••' : 'Client Secret'}
              />
            </div>
          {/if}

          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-scopes">
                {i18n.t('oidc.scopesLabel')}
              </label>
              <input
                id="set-oidc-scopes"
                class="input-field font-mono text-xs"
                bind:value={oidcScopes}
                placeholder="openid profile email"
              />
            </div>

            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-oidc-redir">
                {i18n.t('oidc.redirectOverrideLabel')}
              </label>
              <input
                id="set-oidc-redir"
                type="url"
                class="input-field font-mono text-xs"
                bind:value={oidcRedirectUri}
                placeholder={i18n.t('oidc.redirectOverridePlaceholder')}
              />
            </div>
          </div>

          <!-- Registered Endpoints Helper -->
          <div class="space-y-2 rounded-xl border border-zinc-200/80 bg-white/75 p-3 dark:border-zinc-800 dark:bg-zinc-950/40">
            <p class="text-[11px] font-semibold text-zinc-700 dark:text-zinc-300">
              {i18n.t('oidc.endpointsBoxTitle')}
            </p>
            <div class="space-y-1.5">
              <div>
                <p class="mb-1 text-[10px] font-medium text-zinc-500 dark:text-zinc-400">
                  {i18n.t('oidc.redirectUriLabel')}
                </p>
                <div class="flex items-center gap-2 rounded-lg border border-zinc-200/80 bg-zinc-50 px-2.5 py-1.5 dark:border-zinc-800 dark:bg-zinc-900/60">
                  <code class="min-w-0 flex-1 truncate font-mono text-[11px] text-zinc-800 dark:text-zinc-200">
                    {computedOIDCRedirectUri}
                  </code>
                  <CopyButton text={computedOIDCRedirectUri} compact />
                </div>
              </div>
              <div>
                <p class="mb-1 text-[10px] font-medium text-zinc-500 dark:text-zinc-400">
                  {i18n.t('oidc.backchannelLogoutUriLabel')}
                </p>
                <div class="flex items-center gap-2 rounded-lg border border-zinc-200/80 bg-zinc-50 px-2.5 py-1.5 dark:border-zinc-800 dark:bg-zinc-900/60">
                  <code class="min-w-0 flex-1 truncate font-mono text-[11px] text-zinc-800 dark:text-zinc-200">
                    {computedOIDCBackchannelUri}
                  </code>
                  <CopyButton text={computedOIDCBackchannelUri} compact />
                </div>
              </div>
            </div>
          </div>

          {#if oidcProbeError}
            <div class="flex items-start gap-2 rounded-xl border border-rose-500/25 bg-rose-500/8 px-3 py-2 text-xs text-rose-700 dark:text-rose-300">
              <XCircle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span class="break-words">{oidcProbeError}</span>
            </div>
          {/if}

          {#if oidcProbeReport}
            <div class="grid grid-cols-2 gap-2 sm:grid-cols-4">
              <div class="rounded-lg border border-zinc-200/80 bg-white/80 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/50">
                <div class="text-[10px] text-zinc-500 dark:text-zinc-400">{i18n.t('oidc.probePkce')}</div>
                <div class="mt-0.5 flex items-center gap-1 text-xs font-medium {oidcProbeReport.pkce_s256_supported ? 'text-emerald-600 dark:text-emerald-400' : 'text-rose-600 dark:text-rose-400'}">
                  {#if oidcProbeReport.pkce_s256_supported}
                    <CheckCircle2 class="h-3.5 w-3.5" />
                    <span>{i18n.t('transport.yes')}</span>
                  {:else}
                    <XCircle class="h-3.5 w-3.5" />
                    <span>{i18n.t('transport.no')}</span>
                  {/if}
                </div>
              </div>
              <div class="rounded-lg border border-zinc-200/80 bg-white/80 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/50">
                <div class="text-[10px] text-zinc-500 dark:text-zinc-400">{i18n.t('oidc.probeBackchannel')}</div>
                <div class="mt-0.5 text-xs font-medium text-zinc-900 dark:text-zinc-100">
                  {oidcProbeReport.backchannel_logout_supported ? i18n.t('transport.yes') : i18n.t('transport.no')}
                </div>
              </div>
              <div class="rounded-lg border border-zinc-200/80 bg-white/80 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/50">
                <div class="text-[10px] text-zinc-500 dark:text-zinc-400">{i18n.t('oidc.probeAuthMethod')}</div>
                <div class="mt-0.5 text-xs font-medium {oidcProbeReport.configured_auth_method_matched ? 'text-emerald-600 dark:text-emerald-400' : 'text-rose-600 dark:text-rose-400'}">
                  {oidcProbeReport.configured_auth_method_matched ? i18n.t('transport.yes') : i18n.t('transport.no')}
                </div>
              </div>
              <div class="rounded-lg border border-zinc-200/80 bg-white/80 px-2.5 py-2 dark:border-zinc-800 dark:bg-zinc-950/50">
                <div class="text-[10px] text-zinc-500 dark:text-zinc-400">{i18n.t('oidc.probeJwks')}</div>
                <div class="mt-0.5 font-mono text-xs font-semibold text-zinc-900 dark:text-zinc-100">
                  {oidcProbeReport.jwks_key_count} · {oidcProbeReport.latency_ms} ms
                </div>
              </div>
            </div>
          {/if}
        </div>

        <!-- Default Playback Scheduler Policy -->
        <div class="space-y-3 rounded-xl border border-zinc-200/80 bg-zinc-50/60 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/40">
          <div>
            <h4 class="text-xs font-semibold tracking-tight text-zinc-900 dark:text-zinc-100">
              {i18n.t('scheduler.settingsTitle')}
            </h4>
            <p class="mt-0.5 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
              {i18n.t('scheduler.settingsSubtitle')}
            </p>
          </div>

          <div class="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            {#each schedulerModes as mode (mode.id)}
              {@const selected = schedulerDefaultMode === mode.id}
              <label
                class="flex cursor-pointer items-start gap-2.5 rounded-xl border p-3 text-xs transition-all {selected
                  ? 'border-zinc-900/80 bg-white shadow-xs dark:border-zinc-200/70 dark:bg-zinc-900'
                  : 'border-zinc-200/80 bg-white/55 hover:border-zinc-300 dark:border-zinc-800 dark:bg-zinc-950/40 dark:hover:border-zinc-700'}"
              >
                <input
                  type="radio"
                  name="scheduler_default_mode"
                  value={mode.id}
                  bind:group={schedulerDefaultMode}
                  class="mt-0.5 border-zinc-300 text-zinc-900 focus:ring-zinc-500 dark:border-zinc-700"
                />
                <span class="min-w-0">
                  <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
                    {i18n.t(mode.labelKey)}
                  </strong>
                  <span class="mt-0.5 block text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
                    {i18n.t(mode.descKey)}
                  </span>
                </span>
              </label>
            {/each}
          </div>
        </div>

        <!-- Global Video Transport Policy -->
        <div class="space-y-3 rounded-xl border border-zinc-200/80 bg-zinc-50/60 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/40">
          <h4 class="text-xs font-semibold tracking-tight text-zinc-900 dark:text-zinc-100">
            {i18n.t('transport.settingsTitle')}
          </h4>

          <div>
            <label
              class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300"
              for="set-transport-mode"
            >
              {i18n.t('transport.settingsDefaultMode')}
            </label>
            <select
              id="set-transport-mode"
              class="input-field text-xs"
              bind:value={transportDefaultMode}
            >
              <option value="auto">{i18n.t('transport.modeAuto')}</option>
              <option value="direct">{i18n.t('transport.modeDirect')}</option>
              <option value="proxy">{i18n.t('transport.modeProxy')}</option>
            </select>
            <p class="mt-1.5 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
              {#if transportDefaultMode === 'direct'}
                {i18n.t('transport.modeDirectHint')}
              {:else if transportDefaultMode === 'proxy'}
                {i18n.t('transport.modeProxyHint')}
              {:else}
                {i18n.t('transport.modeAutoHint')}
              {/if}
            </p>
          </div>


          <div>
            <label
              class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300"
              for="set-disabled-clients"
            >
              {i18n.t('transport.settingsDisabledClients')}
            </label>
            <textarea
              id="set-disabled-clients"
              rows="2"
              class="input-field font-mono text-xs"
              bind:value={transportDisabledClientsText}
              placeholder={i18n.t('transport.settingsDisabledClientsPlaceholder')}
            ></textarea>
            <p class="mt-1 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
              {i18n.t('transport.settingsDisabledClientsHint')}
            </p>
          </div>
        </div>

        <!-- Realtime Federated Search Policy -->
        <div class="space-y-3 rounded-xl border border-zinc-200/80 bg-zinc-50/60 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/40">
          <div>
            <h4 class="text-xs font-semibold tracking-tight text-zinc-900 dark:text-zinc-100">
              {i18n.t('search.settingsTitle')}
            </h4>
            <p class="mt-0.5 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
              {i18n.t('search.settingsSubtitle')}
            </p>
          </div>

          <div class="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-search-conc">
                {i18n.t('search.maxConcurrency')}
              </label>
              <input
                id="set-search-conc"
                type="number"
                min="1"
                max="32"
                class="input-field font-mono text-xs"
                bind:value={searchMaxConcurrency}
              />
            </div>
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-search-up-to">
                {i18n.t('search.upstreamTimeout')}
              </label>
              <input
                id="set-search-up-to"
                type="number"
                min="500"
                max="30000"
                step="100"
                class="input-field font-mono text-xs"
                bind:value={searchUpstreamTimeoutMs}
              />
            </div>
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-search-grace">
                {i18n.t('search.gracePeriod')}
              </label>
              <input
                id="set-search-grace"
                type="number"
                min="0"
                max="10000"
                step="100"
                class="input-field font-mono text-xs"
                bind:value={searchGracePeriodMs}
              />
            </div>
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-search-total-to">
                {i18n.t('search.totalTimeout')}
              </label>
              <input
                id="set-search-total-to"
                type="number"
                min="1000"
                max="30000"
                step="100"
                class="input-field font-mono text-xs"
                bind:value={searchTotalTimeoutMs}
              />
            </div>
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-search-ttl">
                {i18n.t('search.cacheTTL')}
              </label>
              <input
                id="set-search-ttl"
                type="number"
                min="0"
                max="600"
                step="5"
                class="input-field font-mono text-xs"
                bind:value={searchCacheTtlSeconds}
              />
            </div>
            <div>
              <label class="mb-1 block text-[11px] font-medium text-zinc-700 dark:text-zinc-300" for="set-search-max-res">
                {i18n.t('search.maxResultsPerUp')}
              </label>
              <input
                id="set-search-max-res"
                type="number"
                min="10"
                max="200"
                step="5"
                class="input-field font-mono text-xs"
                bind:value={searchMaxResultsPerUpstream}
              />
            </div>
          </div>

          <div class="space-y-2 pt-1">
            <label class="flex items-start gap-2.5 text-xs">
              <input type="checkbox" bind:checked={searchBackgroundCompletion} class="mt-0.5 rounded border-zinc-300" />
              <span>
                <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
                  {i18n.t('search.bgCompletion')}
                </strong>
                <span class="text-[11px] text-zinc-500 dark:text-zinc-400">
                  {i18n.t('search.bgCompletionDesc')}
                </span>
              </span>
            </label>

            <label class="flex items-start gap-2.5 text-xs">
              <input type="checkbox" bind:checked={searchDeduplication} class="mt-0.5 rounded border-zinc-300" />
              <span>
                <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
                  {i18n.t('search.dedup')}
                </strong>
                <span class="text-[11px] text-zinc-500 dark:text-zinc-400">
                  {i18n.t('search.dedupDesc')}
                </span>
              </span>
            </label>
          </div>
        </div>

        <div class="flex justify-end pt-1">
          <button type="submit" class="btn-primary" disabled={saving}>
            {#if saving}
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
              <span>{i18n.t('common.saving')}</span>
            {:else}
              <Save class="h-3.5 w-3.5" />
              <span>{i18n.t('settings.saveBtn')}</span>
            {/if}
          </button>
        </div>
      </form>

      <!-- Client Setup Guide -->
      <section class="surface-card flex flex-col justify-between p-5 xl:col-span-5">
        <div class="space-y-4">
          <div class="flex items-center gap-2 border-b border-zinc-200/70 pb-3 dark:border-zinc-800">
            <Tv class="h-4 w-4 text-zinc-500" />
            <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-600 dark:text-zinc-400">
              {i18n.t('settings.guideTitle')}
            </h3>
          </div>

          <div>
            <p class="mb-1.5 text-xs font-medium text-zinc-700 dark:text-zinc-300">
              {i18n.t('settings.endpointLabel')}
            </p>
            <div class="flex items-center gap-2 rounded-xl border border-zinc-200/80 bg-zinc-50 px-3 py-2 dark:border-zinc-800 dark:bg-zinc-900/60">
              <code class="flex-1 truncate font-mono text-xs text-zinc-900 dark:text-zinc-100">
                {resolvedEndpoint}
              </code>
              <CopyButton text={resolvedEndpoint} compact />
            </div>
            <p class="mt-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('settings.endpointPrefixNoteBefore')}<code class="font-mono">/</code>{i18n.t('settings.endpointPrefixNoteMid')}
              <code class="font-mono">/emby</code>
              {i18n.t('settings.endpointPrefixNoteAfter')}
            </p>
          </div>

          <!-- Client selector pills -->
          <div class="glass-pill flex flex-wrap gap-1 rounded-xl p-1 text-xs font-medium">
            {#each [
              { id: 'infuse', label: 'Infuse' },
              { id: 'senplayer', label: 'SenPlayer' },
              { id: 'vidhub', label: 'VidHub' },
              { id: 'fileball', label: 'Fileball' },
              { id: 'emby', label: i18n.t('settings.clientEmbyTab') }
            ] as c (c.id)}
              <button
                type="button"
                onclick={() => (activeClient = c.id as ClientKey)}
                class="cursor-pointer rounded-lg px-2.5 py-1 transition-all {activeClient === c.id
                  ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
                  : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
              >
                {c.label}
              </button>
            {/each}
          </div>

          <div class="space-y-2.5">
            <p class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('settings.connectingWith', {
                name: i18n.t(clientGuideKeys[activeClient].nameKey)
              })}
            </p>
            <ol class="list-decimal space-y-1.5 pl-4 text-xs leading-relaxed text-zinc-600 dark:text-zinc-400">
              {#each clientGuideKeys[activeClient].stepKeys as stepKey (stepKey)}
                <li>{i18n.t(stepKey)}</li>
              {/each}
            </ol>
            <p class="rounded-lg border border-zinc-200/80 bg-zinc-50/70 px-3 py-2 text-[11px] text-zinc-600 dark:border-zinc-800 dark:bg-zinc-900/50 dark:text-zinc-400">
              {i18n.t(clientGuideKeys[activeClient].noteKey)}
            </p>
          </div>
        </div>
      </section>
    </div>

    <!-- Lightweight Live Search Diagnostics -->
    <section class="surface-card space-y-4 p-5">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-200/70 pb-3 dark:border-zinc-800">
        <div class="flex items-center gap-2">
          <Activity class="h-4 w-4 text-zinc-500" />
          <div>
            <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-600 dark:text-zinc-400">
              {i18n.t('search.diagTitle')}
            </h3>
            <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('search.diagSubtitle')}
            </p>
          </div>
        </div>
      </div>

      <form onsubmit={handleDiagnose} class="flex flex-wrap items-center gap-2.5">
        <div class="relative min-w-[220px] flex-1">
          <Search class="pointer-events-none absolute top-1/2 left-3 h-3.5 w-3.5 -translate-y-1/2 text-zinc-400" />
          <input
            type="text"
            class="input-field pl-8 text-xs"
            bind:value={diagQuery}
            placeholder={i18n.t('search.diagPlaceholder')}
            required
          />
        </div>

        <select class="input-field w-auto text-xs" bind:value={diagMode}>
          <option value="items">{i18n.t('search.diagModeItems')}</option>
          <option value="hints">{i18n.t('search.diagModeHints')}</option>
        </select>

        <label class="flex cursor-pointer items-center gap-1.5 rounded-xl border border-zinc-200/80 bg-zinc-50/70 px-3 py-2 text-xs text-zinc-700 dark:border-zinc-800 dark:bg-zinc-900/50 dark:text-zinc-300">
          <input type="checkbox" bind:checked={diagBypassCache} class="rounded border-zinc-300" />
          <span>{i18n.t('search.diagBypassCache')}</span>
        </label>

        <button type="submit" class="btn-primary" disabled={diagRunning || !diagQuery.trim()}>
          {#if diagRunning}
            <Loader2 class="h-3.5 w-3.5 animate-spin" />
            <span>{i18n.t('search.diagRunning')}</span>
          {:else}
            <Search class="h-3.5 w-3.5" />
            <span>{i18n.t('search.diagRunBtn')}</span>
          {/if}
        </button>
      </form>

      {#if diagError}
        <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs text-rose-700 dark:text-rose-300">
          {diagError}
        </div>
      {/if}

      {#if diagReport}
        <!-- Summary Metrics -->
        <div class="grid grid-cols-2 gap-2.5 sm:grid-cols-3 lg:grid-cols-6">
          <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('search.diagMetricFirst')}</div>
            <div class="mt-0.5 font-mono text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              {diagReport.first_response_ms} ms
            </div>
          </div>
          <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('search.diagMetricTotal')}</div>
            <div class="mt-0.5 font-mono text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              {diagReport.total_elapsed_ms} ms
            </div>
          </div>
          <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('search.diagMetricDedup')}</div>
            <div class="mt-0.5 font-mono text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              {diagReport.raw_count} → {diagReport.deduped_count}
            </div>
          </div>
          <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('search.diagMetricMulti')}</div>
            <div class="mt-0.5 font-mono text-sm font-semibold text-zinc-950 dark:text-zinc-50">
              {diagReport.multi_source_count}
            </div>
          </div>
          <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('search.diagMetricCache')}</div>
            <div class="mt-0.5 text-xs font-semibold text-zinc-950 dark:text-zinc-50">
              {diagReport.cache_hit ? i18n.t('search.diagCacheHit') : i18n.t('search.diagCacheMiss')}
            </div>
          </div>
          <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('search.diagMetricBg')}</div>
            <div class="mt-0.5 text-xs font-semibold text-zinc-950 dark:text-zinc-50">
              {#if diagReport.background_pending}
                {i18n.t('search.diagBgPending')}
              {:else if diagReport.background_completed}
                {i18n.t('search.diagBgDone')}
              {:else if diagReport.complete}
                {i18n.t('search.diagBgComplete')}
              {:else}
                {i18n.t('search.diagBgPartial')}
              {/if}
            </div>
          </div>
        </div>

        <!-- Per-Upstream Breakdown -->
        <div class="space-y-2">
          <h4 class="text-xs font-semibold text-zinc-800 dark:text-zinc-200">
            {i18n.t('search.diagUpstreamsTitle', { count: diagReport.upstreams.length })}
          </h4>
          <div class="overflow-x-auto rounded-xl border border-zinc-200/80 dark:border-zinc-800">
            <table class="min-w-full divide-y divide-zinc-200/70 text-left text-xs dark:divide-zinc-800">
              <thead class="bg-zinc-50/80 text-[11px] text-zinc-500 dark:bg-zinc-900/60 dark:text-zinc-400">
                <tr>
                  <th class="px-3 py-2 font-medium">{i18n.t('search.diagColUpstream')}</th>
                  <th class="px-3 py-2 font-medium">{i18n.t('search.diagColStatus')}</th>
                  <th class="px-3 py-2 font-medium">{i18n.t('search.diagColLatency')}</th>
                  <th class="px-3 py-2 font-medium">{i18n.t('search.diagColCount')}</th>
                  <th class="px-3 py-2 font-medium">{i18n.t('search.diagColNote')}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/70">
                {#each diagReport.upstreams as up, idx (up.upstream_id + ':' + (up.upstream_library_id ?? '') + ':' + idx)}
                  <tr>
                    <td class="px-3 py-2 font-medium text-zinc-900 dark:text-zinc-100">
                      {up.upstream_name}
                      {#if up.upstream_library_id}
                        <span class="ml-1 font-mono text-[10px] text-zinc-400">({up.upstream_library_id})</span>
                      {/if}
                    </td>
                    <td class="px-3 py-2">
                      <span class="inline-flex items-center rounded-full border px-2 py-0.5 text-[10px] font-medium {upstreamStatusClass(up.status)}">
                        {upstreamStatusLabel(up.status)}
                      </span>
                    </td>
                    <td class="px-3 py-2 font-mono text-zinc-700 dark:text-zinc-300">{up.latency_ms} ms</td>
                    <td class="px-3 py-2 font-mono text-zinc-700 dark:text-zinc-300">{up.result_count}</td>
                    <td class="px-3 py-2 text-[11px] text-zinc-500 dark:text-zinc-400">
                      {#if up.error}
                        <span class="text-rose-600 dark:text-rose-400">{up.error}</span>
                      {:else if up.completed_in_background}
                        {i18n.t('search.diagBgDone')}
                      {:else}
                        —
                      {/if}
                    </td>
                  </tr>
                {/each}
              </tbody>
            </table>
          </div>
        </div>

        <!-- Top Deduplicated Results -->
        <div class="space-y-2">
          <h4 class="text-xs font-semibold text-zinc-800 dark:text-zinc-200">
            {i18n.t('search.diagItemsTitle', { count: diagReport.items.length })}
          </h4>
          {#if diagReport.items.length === 0}
            <p class="rounded-xl border border-zinc-200/80 bg-zinc-50/60 px-3.5 py-3 text-xs text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
              {i18n.t('search.diagNoItems')}
            </p>
          {:else}
            <div class="max-h-96 space-y-2 overflow-y-auto pr-1">
              {#each diagReport.items as item, idx (item.virtual_item_id + ':' + idx)}
                <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/50 px-3.5 py-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
                  <div class="flex flex-wrap items-center justify-between gap-2">
                    <div class="min-w-0">
                      <span class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">{item.title}</span>
                      {#if item.original_title && item.original_title !== item.title}
                        <span class="ml-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">{item.original_title}</span>
                      {/if}
                      {#if item.production_year}
                        <span class="ml-1.5 font-mono text-[11px] text-zinc-500">({item.production_year})</span>
                      {/if}
                    </div>
                    <div class="flex flex-wrap items-center gap-1.5 text-[10px]">
                      <span class="rounded-full border border-zinc-300/70 bg-white px-2 py-0.5 font-medium text-zinc-700 dark:border-zinc-700 dark:bg-zinc-800 dark:text-zinc-300">
                        {item.item_type}
                      </span>
                      <span class="rounded-full border border-sky-500/25 bg-sky-500/10 px-2 py-0.5 font-mono font-medium text-sky-700 dark:text-sky-300">
                        {i18n.t('search.diagScoreBadge', { score: item.relevance_score })}
                      </span>
                      <span class="rounded-full border border-emerald-500/25 bg-emerald-500/10 px-2 py-0.5 font-medium text-emerald-700 dark:text-emerald-300">
                        {i18n.t('search.diagSourcesBadge', { count: item.source_count })}
                      </span>
                    </div>
                  </div>
                  <div class="mt-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                    <code class="rounded bg-zinc-200/70 px-1.5 py-0.5 font-mono text-[10px] text-zinc-700 dark:bg-zinc-800 dark:text-zinc-300">
                      {item.match_basis}
                    </code>
                    {#each item.sources as src (src.upstream_id + ':' + src.upstream_item_id)}
                      <span class="rounded-md border border-zinc-200/80 bg-white/80 px-1.5 py-0.5 text-[10px] text-zinc-700 dark:border-zinc-700/80 dark:bg-zinc-800/80 dark:text-zinc-300">
                        {src.upstream_name}{#if src.resolution} · {src.resolution}{/if}{#if src.hdr_format} {src.hdr_format}{/if}
                      </span>
                    {/each}
                  </div>
                </div>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    </section>
  {/if}
</div>

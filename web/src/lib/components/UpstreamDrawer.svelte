<script lang="ts">
  import {
    AlertTriangle,
    CheckCircle2,
    KeyRound,
    Loader2,
    MinusCircle,
    Play,
    Plus,
    Radar,
    ShieldCheck,
    Trash2,
    UserCheck,
    XCircle
  } from 'lucide-svelte';
  import Drawer from './Drawer.svelte';
  import StatusBadge from './StatusBadge.svelte';
  import { api, ApiError } from '$lib/api';
  import {
    formatAuthMode,
    formatCustomHeadersText,
    formatDateTime,
    formatIPForwardStatus,
    formatRelativeTime,
    parseClientIdentityJSON,
    parseCustomHeadersText,
    parseMultilineList,
    parseUpstreamCIDRs,
    serializeClientIdentityJSON
  } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    AuthMode,
    ClientIPMode,
    TestStep,
    TransportDiagnosticReport,
    TransportPolicyMode,
    UpstreamAccountView,
    UpstreamLibraryDetail,
    UpstreamListItem,
    UpstreamTestResult,
    UpstreamTransportCheck,
    User,
    VirtualLibraryOverview
  } from '$lib/types';

  let {
    item,
    users = [],
    initialTab = 'diagnostics',
    isCurrentAdminBound = false,
    boundUsersCount = 0,
    usersLoaded = true,
    onClose,
    onUpdated,
    onDeleted
  }: {
    item: UpstreamListItem | null;
    users?: User[];
    initialTab?: 'diagnostics' | 'transport' | 'libraries' | 'settings' | 'accounts';
    isCurrentAdminBound?: boolean;
    boundUsersCount?: number;
    usersLoaded?: boolean;
    onClose: () => void;
    onUpdated: () => Promise<void> | void;
    onDeleted: () => Promise<void> | void;
  } = $props();

  let activeTab = $state<'diagnostics' | 'transport' | 'libraries' | 'settings' | 'accounts'>('diagnostics');
  let lastUpstreamId = $state<string | null>(null);

  // Transport tab state
  let transportMode = $state<TransportPolicyMode>('inherit');
  let allowDirectRedirect = $state(true);
  let savingTransport = $state(false);
  let probingTransport = $state(false);
  let transportReport = $state<TransportDiagnosticReport | null>(null);
  let transportError = $state<string | null>(null);
  let transportChecks = $state<UpstreamTransportCheck[]>([]);
  let loadingTransportChecks = $state(false);
  let transportLoadSeq = 0;
  let transportProbeSeq = 0;

  // Upstream libraries mapping tab state
  let loadingLibraries = $state(false);
  let discoveringLibraries = $state(false);
  let savingLibraryMapping = $state(false);
  let upstreamLibraries = $state<UpstreamLibraryDetail[]>([]);
  let virtualLibraries = $state<VirtualLibraryOverview[]>([]);
  let librariesError = $state<string | null>(null);
  let librariesLoadSeq = 0;

  // Diagnostics state
  let testing = $state(false);
  let testResult = $state<UpstreamTestResult | null>(null);
  let testError = $state<string | null>(null);

  // Settings edit form state
  let saving = $state(false);
  let deleting = $state(false);
  let confirmDelete = $state(false);
  let name = $state('');
  let baseUrl = $state('');
  let enabled = $state(true);
  let priority = $state(100);
  let clientIpMode = $state<ClientIPMode>('standard');
  let forwardRealIp = $state(false);
  let allowPrivateCidrsText = $state('');
  let outboundProxyUrl = $state('');
  let connectTimeoutMs = $state(10000);
  let requestTimeoutMs = $state(30000);
  let maxPlaybackSessions = $state(10);
  let maxDevices = $state(20);
  let maxOnlineDevices = $state(10);
  let ciClient = $state('');
  let ciDevice = $state('');
  let ciVersion = $state('');
  let ciDeviceId = $state('');
  let customHeadersText = $state('');
  let saveError = $state<string | null>(null);

  // Account editor state
  let showAccountForm = $state(false);
  let editingAccountId = $state<string | undefined>(undefined);
  let accLabel = $state('');
  let accAuthMode = $state<AuthMode>('user_binding');
  let accOwnerUserId = $state('');
  let accUsername = $state('');
  let accPassword = $state('');
  let accAccessToken = $state('');
  let accUpstreamUserId = $state('');
  let accMaxPlayback = $state(2);
  let accMaxDevices = $state(5);
  let accEnabled = $state(true);
  let savingAccount = $state(false);
  let accountError = $state<string | null>(null);
  let grantingSelf = $state(false);

  const bindableAccount = $derived.by((): UpstreamAccountView | null => {
    const uid = auth.user?.id;
    const accounts = item?.accounts ?? [];
    if (!uid || accounts.length === 0) return null;
    const compatible = accounts.filter(
      (acc) =>
        !acc.owner_user_id ||
        acc.owner_user_id === uid ||
        acc.auth_mode === 'authorized_shared'
    );
    if (compatible.length === 0) return null;
    return compatible.find((acc) => acc.enabled) ?? compatible[0];
  });

  $effect(() => {
    if (!item) {
      lastUpstreamId = null;
      return;
    }
    if (item.upstream.id !== lastUpstreamId) {
      lastUpstreamId = item.upstream.id;
      activeTab = initialTab;
      testResult = null;
      testError = null;
      transportReport = null;
      transportError = null;
      transportChecks = [];
      probingTransport = false;
      transportProbeSeq++;
      confirmDelete = false;
      showAccountForm = false;
      upstreamLibraries = [];
      librariesError = null;
      syncFormFromItem(item);
      void loadUpstreamLibraries(item.upstream.id);
      void loadTransportChecks(item.upstream.id);
    }
  });

  async function loadTransportChecks(upstreamId: string) {
    const seq = ++transportLoadSeq;
    loadingTransportChecks = true;
    try {
      const res = await api.listUpstreamTransportChecks(upstreamId, 10);
      if (seq !== transportLoadSeq || item?.upstream.id !== upstreamId) return;
      transportChecks = res.items ?? [];
    } catch {
      if (seq !== transportLoadSeq || item?.upstream.id !== upstreamId) return;
      transportChecks = [];
    } finally {
      if (seq === transportLoadSeq) {
        loadingTransportChecks = false;
      }
    }
  }

  async function handleSaveTransportPolicy() {
    if (!item) return;
    const targetId = item.upstream.id;
    savingTransport = true;
    transportError = null;
    try {
      const u = item.upstream;
      const updated = await api.updateUpstream(targetId, {
        name: u.name,
        base_url: u.base_url,
        enabled: u.enabled,
        priority: u.priority,
        client_ip_mode: u.client_ip_mode || 'standard',
        forward_real_ip: Boolean(u.forward_real_ip),
        allow_private_cidrs: parseUpstreamCIDRs(u),
        custom_headers_json: u.custom_headers_json ?? '{}',
        outbound_proxy_url: u.outbound_proxy_url || '',
        client_identity_json: u.client_identity_json ?? '{}',
        connect_timeout_ms: u.connect_timeout_ms || 10000,
        request_timeout_ms: u.request_timeout_ms || 30000,
        max_playback_sessions: u.max_playback_sessions ?? 10,
        max_devices: u.max_devices ?? 20,
        max_online_devices: u.max_online_devices ?? 10,
        transport_mode: transportMode,
        allow_direct_redirect: allowDirectRedirect
      });
      if (updated?.upstream) {
        syncFormFromItem(updated);
      }
      toast.success(i18n.t('transport.toastSaved'));
      await onUpdated();
    } catch (err) {
      transportError = err instanceof Error ? err.message : i18n.t('transport.errSave');
      toast.error(transportError);
    } finally {
      savingTransport = false;
    }
  }

  async function runTransportProbe() {
    if (!item) return;
    const targetId = item.upstream.id;
    const seq = ++transportProbeSeq;
    probingTransport = true;
    transportError = null;
    try {
      const res = await api.testUpstreamTransport(targetId);
      if (seq !== transportProbeSeq || item?.upstream.id !== targetId) return;
      transportReport = res.report;
      toast.success(
        i18n.t('transport.toastProbeDone', {
          status: res.report.status,
          mode: res.report.recommended_mode
        })
      );
      await onUpdated();
      await loadTransportChecks(targetId);
    } catch (err) {
      if (seq !== transportProbeSeq || item?.upstream.id !== targetId) return;
      transportError = err instanceof Error ? err.message : i18n.t('transport.errProbe');
      toast.error(transportError);
    } finally {
      if (seq === transportProbeSeq) {
        probingTransport = false;
      }
    }
  }

  async function loadUpstreamLibraries(upstreamId: string) {
    const seq = ++librariesLoadSeq;
    loadingLibraries = true;
    librariesError = null;
    try {
      const [upLibRes, vlibRes] = await Promise.all([
        api.listUpstreamLibraries(upstreamId),
        api.listVirtualLibraries()
      ]);
      if (seq !== librariesLoadSeq || item?.upstream.id !== upstreamId) return;
      upstreamLibraries = upLibRes.libraries ?? [];
      virtualLibraries = vlibRes.virtual_libraries ?? [];
    } catch (err) {
      if (seq !== librariesLoadSeq || item?.upstream.id !== upstreamId) return;
      librariesError = err instanceof Error ? err.message : i18n.t('common.loadFailed');
    } finally {
      if (seq === librariesLoadSeq) {
        loadingLibraries = false;
      }
    }
  }

  async function handleDiscoverUpstreamLibraries() {
    if (!item) return;
    const targetUpstreamId = item.upstream.id;
    const seq = ++librariesLoadSeq;
    discoveringLibraries = true;
    librariesError = null;
    try {
      const res = await api.discoverUpstreamLibraries(targetUpstreamId);
      if (seq !== librariesLoadSeq || item?.upstream.id !== targetUpstreamId) return;
      upstreamLibraries = res.libraries ?? [];
      if (virtualLibraries.length === 0) {
        const vlibRes = await api.listVirtualLibraries();
        if (seq !== librariesLoadSeq || item?.upstream.id !== targetUpstreamId) return;
        virtualLibraries = vlibRes.virtual_libraries ?? [];
      }
      toast.success(
        i18n.t('drawer.toastDiscovered', {
          discovered: res.result?.discovered ?? 0,
          auto: res.result?.auto_mapped ?? 0
        })
      );
    } catch (err) {
      if (seq !== librariesLoadSeq || item?.upstream.id !== targetUpstreamId) return;
      const msg = err instanceof Error ? err.message : i18n.t('drawer.errDiscoverLibraries');
      librariesError = msg;
      toast.error(msg);
    } finally {
      if (seq === librariesLoadSeq) {
        discoveringLibraries = false;
      }
    }
  }

  async function handleUpstreamLibraryMappingChange(lib: UpstreamLibraryDetail, value: string) {
    const targetUpstreamId = lib.upstream_id;
    if (!targetUpstreamId) return;
    savingLibraryMapping = true;
    try {
      if (value === '__unmapped__') {
        await api.updateLibraryMappings([
          {
            upstream_id: targetUpstreamId,
            upstream_library_id: lib.upstream_library_id,
            status: 'unmapped'
          }
        ]);
      } else if (value === '__ignored__') {
        await api.updateLibraryMappings([
          {
            upstream_id: targetUpstreamId,
            upstream_library_id: lib.upstream_library_id,
            status: 'ignored'
          }
        ]);
      } else {
        await api.updateLibraryMappings([
          {
            upstream_id: targetUpstreamId,
            upstream_library_id: lib.upstream_library_id,
            status: 'mapped',
            virtual_library_id: value
          }
        ]);
      }
      toast.success(i18n.t('drawer.toastMappingUpdated'));
      await loadUpstreamLibraries(targetUpstreamId);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('drawer.errMappingUpdate'));
    } finally {
      savingLibraryMapping = false;
    }
  }

  function syncFormFromItem(src: UpstreamListItem) {
    const u = src.upstream;
    name = u.name;
    baseUrl = u.base_url;
    enabled = u.enabled;
    priority = u.priority;
    clientIpMode = u.client_ip_mode || 'standard';
    forwardRealIp = Boolean(u.forward_real_ip);
    allowPrivateCidrsText = parseUpstreamCIDRs(u).join('\n');
    outboundProxyUrl = u.outbound_proxy_url || '';
    connectTimeoutMs = u.connect_timeout_ms || 10000;
    requestTimeoutMs = u.request_timeout_ms || 30000;
    maxPlaybackSessions = u.max_playback_sessions ?? 10;
    maxDevices = u.max_devices ?? 20;
    maxOnlineDevices = u.max_online_devices ?? 10;
    const ident = parseClientIdentityJSON(u.client_identity_json);
    ciClient = ident.client;
    ciDevice = ident.device;
    ciVersion = ident.version;
    ciDeviceId = ident.device_id;
    customHeadersText = formatCustomHeadersText(u.custom_headers_json);
    transportMode = (u.transport_mode as TransportPolicyMode) || 'inherit';
    allowDirectRedirect = u.allow_direct_redirect !== false;
    saveError = null;
  }

  async function runDiagnostics() {
    if (!item) return;
    testing = true;
    testError = null;
    try {
      testResult = await api.testUpstream(item.upstream.id);
      await onUpdated();
    } catch (err) {
      testError = err instanceof Error ? err.message : i18n.t('drawer.errTestFailed');
    } finally {
      testing = false;
    }
  }

  async function handleSaveSettings(e: SubmitEvent) {
    e.preventDefault();
    if (!item) return;
    saveError = null;

    const parsedHeaders = parseCustomHeadersText(customHeadersText);
    if (!parsedHeaders.ok) {
      saveError = i18n.t('drawer.errInvalidCustomHeader', { line: parsedHeaders.errorLine });
      return;
    }

    const clientIdentityJson = serializeClientIdentityJSON({
      client: ciClient,
      device: ciDevice,
      version: ciVersion,
      device_id: ciDeviceId
    });

    saving = true;
    try {
      const updated = await api.updateUpstream(item.upstream.id, {
        name: name.trim(),
        base_url: baseUrl.trim(),
        enabled,
        priority: Number(priority),
        client_ip_mode: clientIpMode,
        forward_real_ip: clientIpMode === 'trusted_forward' ? forwardRealIp : false,
        allow_private_cidrs: parseMultilineList(allowPrivateCidrsText),
        custom_headers_json: parsedHeaders.json,
        outbound_proxy_url: outboundProxyUrl.trim(),
        client_identity_json: clientIdentityJson,
        connect_timeout_ms: Number(connectTimeoutMs),
        request_timeout_ms: Number(requestTimeoutMs),
        max_playback_sessions: Number(maxPlaybackSessions),
        max_devices: Number(maxDevices),
        max_online_devices: Number(maxOnlineDevices),
        transport_mode: transportMode,
        allow_direct_redirect: allowDirectRedirect
      });
      if (updated?.upstream) {
        syncFormFromItem(updated);
      }
      toast.success(i18n.t('drawer.toastConfigSaved'));
      await onUpdated();
    } catch (err) {
      saveError = err instanceof Error ? err.message : i18n.t('drawer.errConfigSave');
    } finally {
      saving = false;
    }
  }

  async function handleGrantToMe(targetAcc: UpstreamAccountView) {
    if (!item || !auth.user?.id) return;
    grantingSelf = true;
    try {
      await api.putUserPermission(auth.user.id, {
        upstream_id: item.upstream.id,
        upstream_account_id: targetAcc.id,
        access_mode: targetAcc.auth_mode || 'user_binding',
        can_playback: true,
        enabled: true
      });
      toast.success(
        i18n.t('drawer.toastGrantedSelf', {
          upstream: item.upstream.name,
          account: targetAcc.label || targetAcc.upstream_username || i18n.t('common.account')
        })
      );
      await onUpdated();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('drawer.errGrantSelf'));
    } finally {
      grantingSelf = false;
    }
  }

  async function handleDelete() {
    if (!item) return;
    deleting = true;
    try {
      await api.deleteUpstream(item.upstream.id);
      toast.success(i18n.t('drawer.toastDeleted', { name: item.upstream.name }));
      await onDeleted();
      onClose();
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('drawer.errDelete'));
    } finally {
      deleting = false;
    }
  }

  function startNewAccount() {
    editingAccountId = undefined;
    accLabel = '';
    accAuthMode = 'user_binding';
    accOwnerUserId = '';
    accUsername = '';
    accPassword = '';
    accAccessToken = '';
    accUpstreamUserId = '';
    accMaxPlayback = 2;
    accMaxDevices = 5;
    accEnabled = true;
    accountError = null;
    showAccountForm = true;
  }

  function startEditAccount(acc: UpstreamAccountView) {
    editingAccountId = acc.id;
    accLabel = acc.label;
    accAuthMode = acc.auth_mode || 'user_binding';
    accOwnerUserId = acc.owner_user_id || '';
    accUsername = acc.upstream_username || '';
    accPassword = '';
    accAccessToken = '';
    accUpstreamUserId = acc.upstream_user_id || '';
    accMaxPlayback = acc.max_playback_sessions ?? 2;
    accMaxDevices = acc.max_devices ?? 5;
    accEnabled = acc.enabled;
    accountError = null;
    showAccountForm = true;
  }

  async function handleSaveAccount(e: SubmitEvent) {
    e.preventDefault();
    if (!item) return;
    savingAccount = true;
    accountError = null;
    try {
      const payload: Parameters<typeof api.saveUpstreamAccount>[1] = {
        id: editingAccountId,
        label: accLabel.trim() || accUsername.trim() || i18n.t('drawer.accDefaultLabel'),
        auth_mode: accAuthMode,
        owner_user_id: accOwnerUserId || null,
        upstream_username: accUsername.trim(),
        upstream_user_id: accUpstreamUserId.trim() || undefined,
        max_playback_sessions: Number(accMaxPlayback),
        max_devices: Number(accMaxDevices),
        enabled: accEnabled
      };
      if (accPassword.trim() !== '') payload.password = accPassword;
      if (accAccessToken.trim() !== '') payload.access_token = accAccessToken.trim();

      await api.saveUpstreamAccount(item.upstream.id, payload);
      toast.success(
        editingAccountId ? i18n.t('drawer.toastAccUpdated') : i18n.t('drawer.toastAccSaved')
      );
      showAccountForm = false;
      await onUpdated();
    } catch (err) {
      accountError = err instanceof ApiError ? err.message : i18n.t('drawer.errAccSave');
    } finally {
      savingAccount = false;
    }
  }

  function isStepSkipped(step: TestStep | undefined): boolean {
    if (!step) return true;
    if (step.ok) return false;
    return !step.status_code && (!step.error_category || step.error_category === 'none');
  }

  function stepDetailText(step: TestStep | undefined): string {
    if (!step) return i18n.t('drawer.stepNotExecuted');
    if (step.message) return step.message;
    if (step.detail) return step.detail;
    if (step.error) return step.error;
    if (step.ok) return i18n.t('drawer.stepPassed');
    if (isStepSkipped(step)) return i18n.t('drawer.stepSkipped');
    return i18n.t('drawer.stepFailed');
  }
</script>

<Drawer
  open={item !== null}
  title={item?.upstream.name ?? ''}
  subtitle={item?.upstream.base_url ?? ''}
  {onClose}
>
  {#snippet headerExtra()}
    {#if item}
      <StatusBadge status={item.health?.status || 'unknown'} />
    {/if}
  {/snippet}

  {#if item}
    <!-- Segmented Liquid Glass tab control -->
    <div class="glass-pill mb-5 grid grid-cols-5 rounded-xl p-1 text-[11px] font-medium sm:text-xs">
      {#each [
        { id: 'diagnostics', label: i18n.t('drawer.tabDiagnostics') },
        { id: 'transport', label: i18n.t('transport.tabTitle') },
        { id: 'libraries', label: i18n.t('drawer.tabLibraries') },
        { id: 'accounts', label: i18n.t('drawer.tabAccounts', { count: item.accounts?.length ?? 0 }) },
        { id: 'settings', label: i18n.t('drawer.tabSettings') }
      ] as tab (tab.id)}
        <button
          type="button"
          onclick={() => (activeTab = tab.id as typeof activeTab)}
          class="cursor-pointer truncate rounded-lg px-1 py-1.5 transition-all {activeTab === tab.id
            ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
            : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
        >
          {tab.label}
        </button>
      {/each}
    </div>

    {#if activeTab === 'transport'}
      {@const up = item.upstream}
      <div class="space-y-4">
        <!-- Mode & Policy Config -->
        <div class="surface-card space-y-3.5 p-4">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
              {i18n.t('transport.sectionTitle')}
            </h3>
            <StatusBadge status={up.direct_redirect_status || 'unknown'} />
          </div>

          {#if transportError}
            <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3 py-2 text-xs text-rose-700 dark:text-rose-300">
              {transportError}
            </div>
          {/if}

          <div>
            <label
              class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300"
              for="up-transport-mode"
            >
              {i18n.t('transport.modeLabel')}
            </label>
            <select id="up-transport-mode" class="input-field text-xs" bind:value={transportMode}>
              <option value="inherit">{i18n.t('transport.modeInherit')}</option>
              <option value="auto">{i18n.t('transport.modeAuto')}</option>
              <option value="redirect">{i18n.t('transport.modeRedirect')}</option>
              <option value="proxy">{i18n.t('transport.modeProxy')}</option>
            </select>
          </div>

          <label class="flex items-start gap-2.5 rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3 text-xs dark:border-zinc-800 dark:bg-zinc-900/50">
            <input
              type="checkbox"
              bind:checked={allowDirectRedirect}
              class="mt-0.5 rounded border-zinc-300"
            />
            <span>
              <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
                {i18n.t('transport.allowDirectLabel')}
              </strong>
              <span class="text-[11px] text-zinc-500 dark:text-zinc-400">
                {i18n.t('transport.allowDirectHint')}
              </span>
            </span>
          </label>

          <div class="flex flex-wrap items-center gap-2 pt-1">
            <button
              type="button"
              class="btn-primary text-xs"
              disabled={savingTransport}
              onclick={handleSaveTransportPolicy}
            >
              {#if savingTransport}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
              {/if}
              <span>{i18n.t('transport.saveBtn')}</span>
            </button>

            <button
              type="button"
              class="btn-secondary text-xs"
              disabled={probingTransport}
              onclick={runTransportProbe}
            >
              {#if probingTransport}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
                <span>{i18n.t('transport.probingBtn')}</span>
              {:else}
                <Radar class="h-3.5 w-3.5" />
                <span>{i18n.t('transport.probeBtn')}</span>
              {/if}
            </button>
          </div>
        </div>

        <!-- Persisted Capability Status Matrix -->
        <div class="surface-card space-y-3 p-4">
          <h4 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
            {i18n.t('transport.capabilityTitle')}
          </h4>

          <div class="grid grid-cols-2 gap-2.5 text-xs">
            <div class="rounded-xl border border-zinc-200/70 bg-zinc-50/60 p-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
              <p class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldCdn')}</p>
              <p class="mt-0.5 font-medium text-zinc-900 dark:text-zinc-100">
                {up.direct_cdn_detected ? i18n.t('transport.yes') : i18n.t('transport.no')}
              </p>
            </div>
            <div class="rounded-xl border border-zinc-200/70 bg-zinc-50/60 p-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
              <p class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldRange')}</p>
              <p class="mt-0.5 font-medium text-zinc-900 dark:text-zinc-100">
                {up.direct_range_supported ? i18n.t('transport.yes') : i18n.t('transport.no')}
              </p>
            </div>
            <div class="rounded-xl border border-zinc-200/70 bg-zinc-50/60 p-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
              <p class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldIpBound')}</p>
              <p class="mt-0.5 font-medium text-zinc-900 dark:text-zinc-100">
                {up.direct_ip_bound ? i18n.t('transport.suspected') : i18n.t('transport.notDetected')}
              </p>
            </div>
            <div class="rounded-xl border border-zinc-200/70 bg-zinc-50/60 p-2.5 dark:border-zinc-800 dark:bg-zinc-900/40">
              <p class="text-[11px] text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldAuthHeader')}</p>
              <p class="mt-0.5 font-medium text-zinc-900 dark:text-zinc-100">
                {up.direct_requires_auth_header ? i18n.t('transport.yes') : i18n.t('transport.no')}
              </p>
            </div>
          </div>

          <dl class="space-y-1.5 border-t border-zinc-200/70 pt-3 text-xs dark:border-zinc-800">
            <div class="flex items-center justify-between gap-2">
              <dt class="text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldLastSuccessMode')}</dt>
              <dd>
                {#if up.last_success_transport_mode}
                  <StatusBadge status={up.last_success_transport_mode} showDot={false} />
                {:else}
                  <span class="text-zinc-400">—</span>
                {/if}
              </dd>
            </div>
            <div class="flex items-center justify-between gap-2">
              <dt class="text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldLastChecked')}</dt>
              <dd class="tnum text-zinc-800 dark:text-zinc-200">
                {up.direct_last_checked_at ? formatDateTime(up.direct_last_checked_at) : i18n.t('transport.neverChecked')}
              </dd>
            </div>
            {#if up.direct_check_expires_at}
              <div class="flex items-center justify-between gap-2">
                <dt class="text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldExpiresAt')}</dt>
                <dd class="tnum text-zinc-600 dark:text-zinc-400">{formatDateTime(up.direct_check_expires_at)}</dd>
              </div>
            {/if}
            {#if up.direct_last_result}
              <div class="flex items-start justify-between gap-2">
                <dt class="shrink-0 text-zinc-500 dark:text-zinc-400">{i18n.t('transport.fieldLastResult')}</dt>
                <dd class="text-right font-mono text-[11px] text-zinc-800 dark:text-zinc-200">{up.direct_last_result}</dd>
              </div>
            {/if}
            {#if up.direct_fail_reason}
              <div class="rounded-lg border border-rose-500/20 bg-rose-500/5 px-2.5 py-1.5 text-[11px] text-rose-700 dark:text-rose-300">
                <strong>{i18n.t('transport.fieldFailReason')}:</strong> {up.direct_fail_reason}
              </div>
            {/if}
            {#if up.proxy_fallback_reason}
              <div class="rounded-lg border border-amber-500/20 bg-amber-500/5 px-2.5 py-1.5 text-[11px] text-amber-700 dark:text-amber-300">
                <strong>{i18n.t('transport.fieldFallbackReason')}:</strong> {up.proxy_fallback_reason}
              </div>
            {/if}
          </dl>
        </div>

        <!-- Latest Live Probe Report (Redacted) -->
        {#if transportReport}
          <div class="surface-card space-y-3 p-4 text-xs">
            <div class="flex items-center justify-between gap-2">
              <h4 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                {i18n.t('transport.reportTitle')}
              </h4>
              <StatusBadge status={transportReport.status} />
            </div>

            <div class="space-y-1 text-[11px] text-zinc-600 dark:text-zinc-300">
              <p>
                <strong>{i18n.t('transport.reportItem')}:</strong>
                {transportReport.tested_item_title || transportReport.tested_item_id || '—'}
                (HTTP {transportReport.initial_status_code || '—'})
              </p>
              <p>
                <strong>{i18n.t('transport.reportServerReady')}:</strong>
                {transportReport.server_redirect_ready ? i18n.t('transport.yes') : i18n.t('transport.no')}
              </p>
              <p>
                <strong>{i18n.t('transport.reportClientVerified')}:</strong>
                {i18n.t('transport.reportClientUnverified')}
              </p>
              <p class="font-mono">
                <strong>{i18n.t('transport.reportRangeResult')}:</strong>
                HTTP {transportReport.range_status_code || '—'} ·
                {transportReport.content_range || transportReport.accept_ranges || '—'} ·
                {transportReport.bytes_read} B
              </p>
            </div>

            {#if transportReport.hops && transportReport.hops.length > 0}
              <div class="space-y-1.5 border-t border-zinc-200/70 pt-2.5 dark:border-zinc-800">
                <p class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                  {i18n.t('transport.reportHops')}
                </p>
                {#each transportReport.hops as h (h.hop)}
                  <div class="rounded-lg border border-zinc-200/70 bg-zinc-50/70 p-2 font-mono text-[11px] dark:border-zinc-800 dark:bg-zinc-900/50">
                    <div class="flex items-center justify-between gap-2">
                      <span>#{h.hop} HTTP {h.status_code} → {h.target_scheme}://{h.target_host}</span>
                      <StatusBadge status={h.safe_for_client ? 'supported' : 'unsupported'} showDot={false} />
                    </div>
                    <p class="mt-0.5 truncate text-[10px] text-zinc-500 dark:text-zinc-400">
                      {h.target_path}{h.query_keys?.length ? `?keys=${h.query_keys.join(',')}` : ''}
                    </p>
                    {#if h.note}
                      <p class="mt-0.5 text-[10px] text-amber-600 dark:text-amber-400">{h.note}</p>
                    {/if}
                  </div>
                {/each}
              </div>
            {/if}
          </div>
        {/if}

        <!-- Recent Persisted Probe History -->
        {#if !loadingTransportChecks && transportChecks.length > 0}
          <div class="surface-card space-y-2 p-4">
            <h4 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
              {i18n.t('transport.historyTitle')}
            </h4>
            <div class="divide-y divide-zinc-200/70 text-xs dark:divide-zinc-800">
              {#each transportChecks.slice(0, 5) as chk (chk.id)}
                <div class="flex items-center justify-between gap-2 py-2">
                  <div class="min-w-0">
                    <div class="flex items-center gap-1.5">
                      <StatusBadge status={chk.status} />
                      <span class="truncate font-mono text-[11px] text-zinc-700 dark:text-zinc-300">
                        {chk.tested_item_title || chk.tested_item_id || '—'}
                      </span>
                    </div>
                    {#if chk.fallback_reason || chk.failure_reason}
                      <p class="mt-0.5 truncate text-[11px] text-zinc-500 dark:text-zinc-400">
                        {chk.failure_reason || chk.fallback_reason}
                      </p>
                    {/if}
                  </div>
                  <span class="tnum shrink-0 text-[11px] text-zinc-400">
                    {formatRelativeTime(chk.checked_at)}
                  </span>
                </div>
              {/each}
            </div>
          </div>
        {/if}
      </div>
    {:else if activeTab === 'diagnostics'}
      <div class="space-y-4">
        <!-- Live Health Summary -->
        <div class="surface-card p-4">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div class="min-w-0 flex-1">
              <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                {i18n.t('drawer.probeTitle')}
              </h3>
              <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
                {i18n.t('drawer.probeDesc')}
              </p>
            </div>
            <button
              type="button"
              class="btn-primary shrink-0"
              disabled={testing}
              onclick={runDiagnostics}
            >
              {#if testing}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
                <span>{i18n.t('drawer.runningProbe')}</span>
              {:else}
                <Play class="h-3.5 w-3.5" />
                <span>{i18n.t('drawer.runLiveTest')}</span>
              {/if}
            </button>
          </div>

          <div class="mt-4 grid grid-cols-2 gap-3 border-t border-zinc-200/70 pt-3.5 text-xs sm:grid-cols-4 dark:border-zinc-800">
            <div>
              <span class="text-zinc-500 dark:text-zinc-400">{i18n.t('drawer.health')}</span>
              <div class="mt-1">
                <StatusBadge status={item.health?.status || 'unknown'} />
              </div>
            </div>
            <div>
              <span class="text-zinc-500 dark:text-zinc-400">{i18n.t('drawer.latency')}</span>
              <p class="tnum mt-1 font-mono text-sm font-medium text-zinc-900 dark:text-zinc-100">
                {item.health?.latency_ms ? `${item.health.latency_ms} ms` : '—'}
              </p>
            </div>
            <div>
              <span class="text-zinc-500 dark:text-zinc-400">{i18n.t('drawer.lastCheck')}</span>
              <p class="tnum mt-1 text-zinc-800 dark:text-zinc-200">
                {formatRelativeTime(item.health?.last_check_at)}
              </p>
            </div>
            <div>
              <span class="text-zinc-500 dark:text-zinc-400">{i18n.t('drawer.ipForwardStatus')}</span>
              <div class="mt-1">
                <StatusBadge status={item.upstream.ip_forward_status || 'not_applicable'} />
              </div>
            </div>
          </div>

          {#if item.health?.last_error_message}
            <div class="mt-3 overflow-hidden rounded-lg border border-rose-500/20 bg-rose-500/8 px-3 py-2 text-xs break-words [overflow-wrap:anywhere] text-rose-700 dark:text-rose-300">
              <span class="font-medium">{item.health.last_error_code || i18n.t('common.error')}:</span>
              {item.health.last_error_message}
            </div>
          {/if}
        </div>

        {#if testError}
          <div class="overflow-hidden rounded-xl border border-rose-500/25 bg-rose-500/8 p-3.5 text-xs break-words [overflow-wrap:anywhere] text-rose-700 dark:text-rose-300">
            {testError}
          </div>
        {/if}

        {#if testResult}
          <!-- Step Results -->
          <div class="surface-card overflow-hidden">
            <div class="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-200/70 px-4 py-2.5 dark:border-zinc-800">
              <span class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
                {i18n.t('drawer.probeSteps')}
              </span>
              <div class="flex flex-wrap items-center gap-2 text-xs">
                {#if testResult.error_category && testResult.error_category !== 'none'}
                  <StatusBadge status="error" label={testResult.error_category} />
                {/if}
                <span class="tnum font-mono text-zinc-500 dark:text-zinc-400">
                  {i18n.t('drawer.totalLatency', { ms: testResult.latency_ms })}
                </span>
              </div>
            </div>

            <div class="divide-y divide-zinc-200/70 dark:divide-zinc-800">
              {#each [
                { id: 'connection', label: i18n.t('drawer.stepConnection'), step: testResult.connection },
                { id: 'auth', label: i18n.t('drawer.stepAuth'), step: testResult.auth },
                { id: 'api', label: i18n.t('drawer.stepApi'), step: testResult.api },
                { id: 'range', label: i18n.t('drawer.stepRange'), step: testResult.range }
              ] as row (row.id)}
                {@const skipped = isStepSkipped(row.step)}
                <div class="flex items-start justify-between gap-3 px-4 py-3 text-xs">
                  <div class="flex min-w-0 flex-1 items-start gap-2.5">
                    {#if row.step?.ok}
                      <CheckCircle2 class="mt-0.5 h-4 w-4 shrink-0 text-emerald-600 dark:text-emerald-400" />
                    {:else if skipped}
                      <MinusCircle class="mt-0.5 h-4 w-4 shrink-0 text-amber-500 dark:text-amber-400" />
                    {:else}
                      <XCircle class="mt-0.5 h-4 w-4 shrink-0 text-rose-600 dark:text-rose-400" />
                    {/if}
                    <div class="min-w-0 flex-1">
                      <div class="flex flex-wrap items-center gap-1.5">
                        <p class="font-medium text-zinc-900 dark:text-zinc-100">{row.label}</p>
                        {#if skipped}
                          <StatusBadge status="skipped" showDot={false} />
                        {/if}
                      </div>
                      <p class="mt-0.5 break-words [overflow-wrap:anywhere] text-zinc-500 dark:text-zinc-400">
                        {stepDetailText(row.step)}
                      </p>
                    </div>
                  </div>
                  {#if row.step?.status_code || row.step?.latency_ms !== undefined}
                    <div class="tnum shrink-0 text-right font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                      {#if row.step?.status_code}
                        <div>HTTP {row.step.status_code}</div>
                      {/if}
                      {#if row.step?.latency_ms !== undefined}
                        <div>{row.step.latency_ms} ms</div>
                      {/if}
                    </div>
                  {/if}
                </div>
              {/each}
            </div>
          </div>

          <!-- 5-Field Honest IP Forwarding Breakdown -->
          {#if testResult.ip_forward}
            {@const ipf = testResult.ip_forward}
            <div class="surface-card overflow-hidden">
              <div class="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-200/70 px-4 py-2.5 dark:border-zinc-800">
                <div class="flex items-center gap-1.5">
                  <ShieldCheck class="h-3.5 w-3.5 text-zinc-500" />
                  <span class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
                    {i18n.t('drawer.ipForwardTitle')}
                  </span>
                </div>
                <StatusBadge
                  status={ipf.verification_status}
                  label={formatIPForwardStatus(ipf.verification_status)}
                />
              </div>

              <div class="grid grid-cols-1 gap-px bg-zinc-200/70 sm:grid-cols-2 dark:bg-zinc-800">
                {#each [
                  { id: 'client_real', label: i18n.t('drawer.ipClientReal'), value: ipf.client_real_ip },
                  { id: 'relay_in', label: i18n.t('drawer.ipRelayInbound'), value: ipf.relay_inbound_ip },
                  { id: 'relay_out', label: i18n.t('drawer.ipRelayOutbound'), value: ipf.relay_outbound_ip },
                  { id: 'forwarded', label: i18n.t('drawer.ipForwardedClient'), value: ipf.forwarded_client_ip },
                  { id: 'observed', label: i18n.t('drawer.ipUpstreamObserved'), value: ipf.upstream_observed_ip },
                  {
                    id: 'mode',
                    label: i18n.t('drawer.ipPolicyMode'),
                    value: `${ipf.mode} (${ipf.forward_real_ip ? i18n.t('drawer.ipHeadersEnabled') : i18n.t('drawer.ipHeadersOff')})`
                  }
                ] as field (field.id)}
                  <div class="min-w-0 bg-white px-4 py-2.5 dark:bg-[#111114]">
                    <p class="text-[11px] text-zinc-500 dark:text-zinc-400">{field.label}</p>
                    <p class="tnum mt-0.5 break-all font-mono text-xs text-zinc-900 dark:text-zinc-100">
                      {field.value || '—'}
                    </p>
                  </div>
                {/each}
              </div>

              {#if ipf.note}
                <div class="border-t border-zinc-200/70 bg-zinc-50/80 px-4 py-2.5 text-xs break-words [overflow-wrap:anywhere] text-zinc-600 dark:border-zinc-800 dark:bg-zinc-900/50 dark:text-zinc-400">
                  {ipf.note}
                </div>
              {/if}
            </div>
          {/if}
        {/if}
      </div>
    {:else if activeTab === 'libraries'}
      <div class="space-y-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="min-w-0 flex-1">
            <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
              {i18n.t('drawer.librariesTitle')}
            </h3>
            <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
              {i18n.t('drawer.librariesDesc')}
            </p>
          </div>
          <button
            type="button"
            class="btn-primary shrink-0"
            disabled={discoveringLibraries}
            onclick={handleDiscoverUpstreamLibraries}
          >
            {#if discoveringLibraries}
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
              <span>{i18n.t('drawer.discoveringLibraries')}</span>
            {:else}
              <Radar class="h-3.5 w-3.5" />
              <span>{i18n.t('drawer.discoverLibraries')}</span>
            {/if}
          </button>
        </div>

        {#if librariesError}
          <div class="overflow-hidden rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words [overflow-wrap:anywhere] text-rose-700 dark:text-rose-300">
            {librariesError}
          </div>
        {/if}

        {#if loadingLibraries}
          <div class="surface-card flex items-center justify-center gap-2 p-6 text-xs text-zinc-500 dark:text-zinc-400">
            <Loader2 class="h-4 w-4 animate-spin" />
            <span>{i18n.t('common.loading')}</span>
          </div>
        {:else if upstreamLibraries.length === 0}
          <div class="surface-card p-6 text-center text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('drawer.noDiscoveredLibraries')}
          </div>
        {:else}
          <div class="space-y-2.5">
            {#each upstreamLibraries as lib (lib.upstream_library_id)}
              {@const selectValue =
                lib.status === 'mapped' && lib.virtual_library_id
                  ? lib.virtual_library_id
                  : lib.status === 'ignored'
                    ? '__ignored__'
                    : '__unmapped__'}
              <div class="surface-card p-3.5">
                <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                  <div class="min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="truncate text-sm font-medium text-zinc-900 dark:text-zinc-100">
                        {lib.name}
                      </span>
                      <StatusBadge status={lib.status} />
                      {#if lib.collection_type}
                        <span class="font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                          {lib.collection_type}
                        </span>
                      {/if}
                      {#if lib.sync_state}
                        <StatusBadge status={lib.sync_state.status} />
                      {/if}
                    </div>
                    <div class="mt-1 flex flex-wrap items-center gap-3 text-[11px] text-zinc-500 dark:text-zinc-400">
                      {#if lib.item_count_reported > 0}
                        <span class="tnum">
                          {i18n.t('drawer.libraryReportedCount', { count: lib.item_count_reported })}
                        </span>
                      {/if}
                      {#if lib.status === 'unmapped' && lib.suggested_virtual_library_name}
                        <span>
                          {i18n.t('drawer.librarySuggested', {
                            name: lib.suggested_virtual_library_name,
                            pct: Math.round((lib.suggestion_confidence || 0) * 100)
                          })}
                        </span>
                      {/if}
                      {#if lib.sync_state?.last_sync_completed_at}
                        <span>
                          {i18n.t('libraries.lastUpdated', {
                            time: formatRelativeTime(lib.sync_state.last_sync_completed_at)
                          })}
                        </span>
                      {/if}
                    </div>
                  </div>

                  <div class="shrink-0 sm:w-48">
                    <select
                      aria-label={i18n.t('drawer.libraryMappingSelect')}
                      class="input-field py-1.5 text-xs"
                      disabled={savingLibraryMapping}
                      value={selectValue}
                      onchange={(e) =>
                        handleUpstreamLibraryMappingChange(
                          lib,
                          (e.currentTarget as HTMLSelectElement).value
                        )}
                    >
                      <option value="__unmapped__">{i18n.t('drawer.libraryOptionUnmapped')}</option>
                      <option value="__ignored__">{i18n.t('drawer.libraryOptionIgnored')}</option>
                      {#each virtualLibraries as vl (vl.id)}
                        <option value={vl.id}>{vl.name}</option>
                      {/each}
                    </select>
                  </div>
                </div>
              </div>
            {/each}
          </div>
        {/if}
      </div>
    {:else if activeTab === 'accounts'}
      <div class="space-y-4">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="min-w-0 flex-1">
            <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
              {i18n.t('drawer.accountsTitle')}
            </h3>
            <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
              {i18n.t('drawer.accountsDesc')}
            </p>
          </div>
          <button type="button" class="btn-primary shrink-0" onclick={startNewAccount}>
            <Plus class="h-3.5 w-3.5" />
            <span>{i18n.t('drawer.addAccount')}</span>
          </button>
        </div>

        {#if usersLoaded && !isCurrentAdminBound && auth.user?.id && bindableAccount}
          <div class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-amber-500/25 bg-amber-500/8 px-3.5 py-3 text-xs text-amber-900 dark:border-amber-500/22 dark:bg-amber-500/10 dark:text-amber-200">
            <div class="flex min-w-0 flex-1 items-start gap-2">
              <AlertTriangle class="mt-0.5 h-4 w-4 shrink-0 text-amber-600 dark:text-amber-400" />
              <div class="min-w-0">
                <p class="font-medium">
                  {boundUsersCount === 0
                    ? i18n.t('drawer.unboundWarningTitle')
                    : i18n.t('drawer.adminNotBoundTitle')}
                </p>
                <p class="mt-0.5 text-[11px] text-amber-800/85 dark:text-amber-300/85">
                  {i18n.t('drawer.grantToMeDesc', {
                    account:
                      bindableAccount.label ||
                      bindableAccount.upstream_username ||
                      i18n.t('common.account')
                  })}
                </p>
              </div>
            </div>
            <button
              type="button"
              class="btn-primary shrink-0"
              disabled={grantingSelf}
              onclick={() => handleGrantToMe(bindableAccount)}
            >
              {#if grantingSelf}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
                <span>{i18n.t('drawer.grantingToMe')}</span>
              {:else}
                <UserCheck class="h-3.5 w-3.5" />
                <span>{i18n.t('drawer.grantToMe')}</span>
              {/if}
            </button>
          </div>
        {/if}

        {#if showAccountForm}
          <form onsubmit={handleSaveAccount} class="surface-card space-y-3.5 p-4">
            <div class="flex items-center justify-between">
              <p class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
                {editingAccountId ? i18n.t('drawer.editAccount') : i18n.t('drawer.newAccount')}
              </p>
              <button
                type="button"
                class="btn-ghost text-xs"
                onclick={() => (showAccountForm = false)}
              >
                {i18n.t('common.cancel')}
              </button>
            </div>

            {#if accountError}
              <div class="overflow-hidden rounded-lg border border-rose-500/25 bg-rose-500/8 px-3 py-2 text-xs break-words [overflow-wrap:anywhere] text-rose-700 dark:text-rose-300">
                {accountError}
              </div>
            {/if}

            <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-label">
                  {i18n.t('drawer.accLabel')}
                </label>
                <input
                  id="acc-label"
                  class="input-field"
                  bind:value={accLabel}
                  placeholder={i18n.t('drawer.accLabelPlaceholder')}
                  required
                />
              </div>

              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-mode">
                  {i18n.t('drawer.accAuthMode')}
                </label>
                <select id="acc-mode" class="input-field" bind:value={accAuthMode}>
                  <option value="personal">{i18n.t('authMode.personal')}</option>
                  <option value="user_binding">{i18n.t('authMode.user_binding')}</option>
                  <option value="authorized_shared">{i18n.t('authMode.authorized_shared')}</option>
                </select>
              </div>

              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-user">
                  {i18n.t('drawer.accUsername')}
                </label>
                <input
                  id="acc-user"
                  class="input-field"
                  bind:value={accUsername}
                  placeholder="emby_username"
                />
              </div>

              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-pass">
                  {i18n.t('drawer.accPassword')} {editingAccountId ? i18n.t('drawer.accPasswordKeep') : ''}
                </label>
                <input
                  id="acc-pass"
                  type="password"
                  class="input-field"
                  bind:value={accPassword}
                  autocomplete="new-password"
                  placeholder="••••••••"
                />
              </div>

              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-token">
                  {i18n.t('drawer.accToken')} {editingAccountId ? i18n.t('drawer.accTokenOptional') : ''}
                </label>
                <input
                  id="acc-token"
                  type="password"
                  class="input-field font-mono"
                  bind:value={accAccessToken}
                  autocomplete="off"
                  placeholder={i18n.t('drawer.accTokenPlaceholder')}
                />
              </div>

              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-uid">
                  {i18n.t('drawer.accUserId')}
                </label>
                <input
                  id="acc-uid"
                  class="input-field font-mono"
                  bind:value={accUpstreamUserId}
                  placeholder={i18n.t('drawer.accUserIdPlaceholder')}
                />
              </div>

              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-owner">
                  {i18n.t('drawer.accOwner')}
                </label>
                <select id="acc-owner" class="input-field" bind:value={accOwnerUserId}>
                  <option value="">{i18n.t('drawer.accOwnerNone')}</option>
                  {#each users as u (u.id)}
                    <option value={u.id}>{u.display_name || u.username} (@{u.username})</option>
                  {/each}
                </select>
              </div>

              <div class="grid grid-cols-2 gap-2">
                <div>
                  <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-max-sess">
                    {i18n.t('drawer.accMaxSessions')}
                  </label>
                  <input
                    id="acc-max-sess"
                    type="number"
                    min="0"
                    class="input-field tnum"
                    bind:value={accMaxPlayback}
                  />
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="acc-max-dev">
                    {i18n.t('drawer.accMaxDevices')}
                  </label>
                  <input
                    id="acc-max-dev"
                    type="number"
                    min="0"
                    class="input-field tnum"
                    bind:value={accMaxDevices}
                  />
                </div>
              </div>
            </div>

            <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
              <input type="checkbox" bind:checked={accEnabled} class="rounded border-zinc-300" />
              <span>{i18n.t('drawer.accEnabled')}</span>
            </label>

            <div class="flex justify-end gap-2 pt-1">
              <button
                type="button"
                class="btn-secondary"
                onclick={() => (showAccountForm = false)}
              >
                {i18n.t('common.cancel')}
              </button>
              <button type="submit" class="btn-primary" disabled={savingAccount}>
                {#if savingAccount}
                  <Loader2 class="h-3.5 w-3.5 animate-spin" />
                {/if}
                <span>{i18n.t('drawer.saveAccount')}</span>
              </button>
            </div>
          </form>
        {/if}

        {#if !item.accounts || item.accounts.length === 0}
          <div class="surface-card p-6 text-center text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('drawer.noAccounts')}
          </div>
        {:else}
          <div class="space-y-2.5">
            {#each item.accounts as acc (acc.id)}
              <div class="surface-card p-3.5">
                <div class="flex items-start justify-between gap-3">
                  <div class="min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="text-sm font-medium text-zinc-900 dark:text-zinc-100">
                        {acc.label || acc.upstream_username || i18n.t('common.account')}
                      </span>
                      <StatusBadge
                        status={acc.enabled ? acc.status : 'disabled'}
                        label={acc.enabled && acc.status === 'active'
                          ? i18n.t('status.accountActive')
                          : undefined}
                      />
                      <span class="rounded-md bg-zinc-100 px-1.5 py-0.5 text-[11px] text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                        {formatAuthMode(acc.auth_mode)}
                      </span>
                    </div>
                    <p class="mt-1 break-all font-mono text-xs text-zinc-500 dark:text-zinc-400">
                      user: {acc.upstream_username || '—'}
                      {#if acc.upstream_user_id}
                        · uid: {acc.upstream_user_id}
                      {/if}
                    </p>
                  </div>
                  <button
                    type="button"
                    class="btn-secondary shrink-0 px-2.5 py-1 text-xs"
                    onclick={() => startEditAccount(acc)}
                  >
                    {i18n.t('common.edit')}
                  </button>
                </div>

                <div class="tnum mt-3 flex flex-wrap items-center gap-x-4 gap-y-1 text-[11px] text-zinc-500 dark:text-zinc-400">
                  <span class="inline-flex items-center gap-1">
                    <KeyRound class="h-3 w-3" />
                    {i18n.t('drawer.accCredentials', {
                      password: acc.has_password ? i18n.t('common.stored') : i18n.t('common.none'),
                      token: acc.has_token ? i18n.t('common.stored') : i18n.t('common.none')
                    })}
                  </span>
                  <span>{i18n.t('drawer.accSessionsCap', { count: acc.max_playback_sessions })}</span>
                  <span>{i18n.t('drawer.accDevicesCap', { count: acc.max_devices })}</span>
                  {#if acc.last_auth_at}
                    <span>{i18n.t('drawer.accLastAuth', { time: formatDateTime(acc.last_auth_at) })}</span>
                  {/if}
                </div>

                {#if acc.last_error}
                  <p class="mt-2 overflow-hidden rounded-lg border border-rose-500/20 bg-rose-500/8 px-2.5 py-1.5 text-xs break-words [overflow-wrap:anywhere] text-rose-700 dark:text-rose-300">
                    {acc.last_error}
                  </p>
                {/if}
              </div>
            {/each}
          </div>
        {/if}
      </div>
    {:else}
      <!-- Settings Tab -->
      <form onsubmit={handleSaveSettings} class="space-y-4">
        {#if saveError}
          <div class="overflow-hidden rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words [overflow-wrap:anywhere] text-rose-700 dark:text-rose-300">
            {saveError}
          </div>
        {/if}

        <div class="surface-card space-y-3.5 p-4">
          <p class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
            {i18n.t('drawer.generalSection')}
          </p>

          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-name">
                {i18n.t('drawer.name')}
              </label>
              <input id="edit-name" class="input-field" bind:value={name} required />
            </div>
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-priority">
                {i18n.t('drawer.priorityHint')}
              </label>
              <input
                id="edit-priority"
                type="number"
                class="input-field tnum"
                bind:value={priority}
              />
            </div>
          </div>

          <div>
            <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-url">
              {i18n.t('drawer.baseUrl')}
            </label>
            <input
              id="edit-url"
              type="url"
              class="input-field font-mono"
              bind:value={baseUrl}
              required
            />
          </div>

          <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
            <input type="checkbox" bind:checked={enabled} class="rounded border-zinc-300" />
            <span>{i18n.t('drawer.enabledSchedule')}</span>
          </label>
        </div>

        <div class="surface-card space-y-3.5 p-4">
          <p class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
            {i18n.t('drawer.ipPolicySection')}
          </p>

          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ip-mode">
                {i18n.t('upstreams.clientIpMode')}
              </label>
              <select id="edit-ip-mode" class="input-field" bind:value={clientIpMode}>
                <option value="standard">{i18n.t('drawer.ipModeStandardFull')}</option>
                <option value="trusted_forward">{i18n.t('drawer.ipModeTrustedFull')}</option>
              </select>
            </div>
            <div class="flex items-end pb-1">
              <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
                <input
                  type="checkbox"
                  bind:checked={forwardRealIp}
                  disabled={clientIpMode !== 'trusted_forward'}
                  class="rounded border-zinc-300"
                />
                <span>{i18n.t('drawer.sendForwardHeaders')}</span>
              </label>
            </div>
          </div>

          {#if clientIpMode === 'trusted_forward' && forwardRealIp}
            <div class="flex items-start gap-2 rounded-lg border border-amber-500/25 bg-amber-500/8 px-3 py-2 text-xs text-amber-800 dark:text-amber-300">
              <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span class="break-words">
                {i18n.t('drawer.tcpSourceWarn')}
              </span>
            </div>
          {/if}
        </div>

        <div class="surface-card space-y-3.5 p-4">
          <p class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
            {i18n.t('drawer.networkSection')}
          </p>

          <div>
            <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-cidrs">
              {i18n.t('drawer.allowedCidrsFull')}
            </label>
            <textarea
              id="edit-cidrs"
              rows="2"
              class="input-field font-mono text-xs"
              bind:value={allowPrivateCidrsText}
              placeholder="192.168.1.0/24&#10;10.0.0.10/32"
            ></textarea>
          </div>

          <div>
            <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-proxy">
              {i18n.t('drawer.outboundProxyFull')}
            </label>
            <input
              id="edit-proxy"
              class="input-field font-mono"
              bind:value={outboundProxyUrl}
              placeholder="socks5://127.0.0.1:1080"
            />
          </div>

          <div class="grid grid-cols-2 gap-3 sm:grid-cols-3">
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ct">
                {i18n.t('drawer.connectTimeout')}
              </label>
              <input id="edit-ct" type="number" min="500" class="input-field tnum" bind:value={connectTimeoutMs} />
            </div>
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-rt">
                {i18n.t('drawer.apiTimeout')}
              </label>
              <input id="edit-rt" type="number" min="1000" class="input-field tnum" bind:value={requestTimeoutMs} />
            </div>
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ms">
                {i18n.t('drawer.accMaxSessions')}
              </label>
              <input id="edit-ms" type="number" min="0" class="input-field tnum" bind:value={maxPlaybackSessions} />
            </div>
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-md">
                {i18n.t('drawer.accMaxDevices')}
              </label>
              <input id="edit-md" type="number" min="0" class="input-field tnum" bind:value={maxDevices} />
            </div>
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-mod">
                {i18n.t('drawer.maxOnlineDevices')}
              </label>
              <input id="edit-mod" type="number" min="0" class="input-field tnum" bind:value={maxOnlineDevices} />
            </div>
          </div>
        </div>

        <div class="surface-card space-y-3.5 p-4">
          <p class="text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
            {i18n.t('drawer.identityHeadersSection')}
          </p>

          <div>
            <p class="mb-2 text-xs font-medium text-zinc-800 dark:text-zinc-200">
              {i18n.t('drawer.clientIdentityTitle')}
            </p>
            <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ci-client">
                  {i18n.t('drawer.clientIdentityClient')}
                </label>
                <input
                  id="edit-ci-client"
                  class="input-field"
                  bind:value={ciClient}
                  placeholder="SenPlayer / Infuse"
                />
              </div>
              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ci-device">
                  {i18n.t('drawer.clientIdentityDevice')}
                </label>
                <input
                  id="edit-ci-device"
                  class="input-field"
                  bind:value={ciDevice}
                  placeholder="iPhone / Apple TV"
                />
              </div>
              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ci-version">
                  {i18n.t('drawer.clientIdentityVersion')}
                </label>
                <input
                  id="edit-ci-version"
                  class="input-field font-mono"
                  bind:value={ciVersion}
                  placeholder="6.2.3"
                />
              </div>
              <div>
                <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-ci-device-id">
                  {i18n.t('drawer.clientIdentityDeviceId')}
                </label>
                <input
                  id="edit-ci-device-id"
                  class="input-field font-mono"
                  bind:value={ciDeviceId}
                  placeholder={i18n.t('drawer.clientIdentityDeviceIdPlaceholder')}
                />
              </div>
            </div>
            <p class="mt-2 text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('drawer.clientIdentityNote')}
            </p>
          </div>

          <div class="border-t border-zinc-200/70 pt-3.5 dark:border-zinc-800">
            <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="edit-custom-headers">
              {i18n.t('drawer.customHeadersLabel')}
            </label>
            <textarea
              id="edit-custom-headers"
              rows="3"
              class="input-field font-mono text-xs"
              bind:value={customHeadersText}
              placeholder="X-Custom-Header: value"
            ></textarea>
            <p class="mt-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('drawer.customHeadersNote')}
            </p>
          </div>
        </div>

        <div class="flex flex-wrap items-center justify-between gap-3 pt-1">
          {#if confirmDelete}
            <div class="flex flex-wrap items-center gap-2">
              <span class="text-xs text-rose-600 dark:text-rose-400">
                {i18n.t('drawer.deleteConfirmPrompt')}
              </span>
              <button
                type="button"
                class="btn-danger"
                disabled={deleting}
                onclick={handleDelete}
              >
                {deleting ? i18n.t('common.deleting') : i18n.t('common.confirmDelete')}
              </button>
              <button
                type="button"
                class="btn-ghost text-xs"
                onclick={() => (confirmDelete = false)}
              >
                {i18n.t('common.cancel')}
              </button>
            </div>
          {:else}
            <button
              type="button"
              class="btn-danger"
              onclick={() => (confirmDelete = true)}
            >
              <Trash2 class="h-3.5 w-3.5" />
              <span>{i18n.t('drawer.deleteUpstream')}</span>
            </button>
          {/if}

          <button type="submit" class="btn-primary" disabled={saving}>
            {#if saving}
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
            {/if}
            <span>{i18n.t('common.saveChanges')}</span>
          </button>
        </div>
      </form>
    {/if}
  {/if}
</Drawer>

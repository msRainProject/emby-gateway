<script lang="ts">
  import { onMount } from 'svelte';
  import {
    Activity,
    AlertTriangle,
    Loader2,
    Play,
    Plus,
    RefreshCw,
    Search,
    SlidersHorizontal,
    Star
  } from 'lucide-svelte';
  import Modal from '$lib/components/Modal.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import UpstreamDrawer from '$lib/components/UpstreamDrawer.svelte';
  import { api } from '$lib/api';
  import { directRedirectBadgeStatus, directRedirectKind, parseMultilineList } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    AuthMode,
    ClientIPMode,
    UpstreamAccountView,
    UpstreamListItem,
    UpstreamPayload,
    UpstreamRolesPayload,
    UserListItem
  } from '$lib/types';

  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let items = $state<UpstreamListItem[]>([]);
  let userItems = $state<UserListItem[]>([]);
  let usersLoaded = $state(false);

  const users = $derived(userItems.map((u) => u.user));

  const boundUsersCountByUpstream = $derived.by(() => {
    const counts: Record<string, number> = {};
    for (const entry of userItems) {
      const seen = new Set<string>();
      for (const perm of entry.permissions ?? []) {
        if (perm.enabled && perm.upstream_id && !seen.has(perm.upstream_id)) {
          seen.add(perm.upstream_id);
          counts[perm.upstream_id] = (counts[perm.upstream_id] ?? 0) + 1;
        }
      }
    }
    return counts;
  });

  const currentAdminBoundUpstreams = $derived.by(() => {
    const set = new Set<string>();
    const uid = auth.user?.id;
    if (!uid) return set;
    const me = userItems.find((entry) => entry.user.id === uid);
    for (const perm of me?.permissions ?? []) {
      if (perm.enabled && perm.upstream_id) {
        set.add(perm.upstream_id);
      }
    }
    return set;
  });

  // Selected drawer item
  let selectedId = $state<string | null>(null);
  let drawerTab = $state<'diagnostics' | 'transport' | 'settings' | 'accounts'>('diagnostics');
  let rolePending = $state<Record<string, boolean>>({});

  const selectedItem = $derived(
    selectedId ? (items.find((i) => i.upstream.id === selectedId) ?? null) : null
  );

  // Create modal state
  let createOpen = $state(false);
  let creating = $state(false);
  let createError = $state<string | null>(null);

  let formName = $state('');
  let formBaseUrl = $state('');
  let formEnabled = $state(true);
  let formPriority = $state(100);
  let formPrimaryCatalog = $state(false);
  let formSearchEnabled = $state(true);
  let formPlaybackEnabled = $state(true);
  let formIpMode = $state<ClientIPMode>('standard');
  let formForwardRealIp = $state(false);
  let formCidrsText = $state('');
  let formOutboundProxy = $state('');
  let formConnectTimeout = $state(10000);
  let formRequestTimeout = $state(30000);
  let formMaxSessions = $state(10);
  let formMaxDevices = $state(20);
  let formMaxOnlineDevices = $state(10);

  // Optional initial account
  let includeAccount = $state(true);
  let grantCurrentAdmin = $state(true);
  let accLabel = $state('');
  let accAuthMode = $state<AuthMode>('user_binding');
  let accUsername = $state('');
  let accPassword = $state('');
  let accAccessToken = $state('');
  let accUpstreamUserId = $state('');

  async function loadUpstreams(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;
    try {
      const [upRes, userRes] = await Promise.all([
        api.listUpstreams(),
        api
          .listUsers()
          .then((res) => ({ ok: true as const, items: res.items ?? [] }))
          .catch(() => ({ ok: false as const, items: [] as UserListItem[] }))
      ]);
      items = upRes.items ?? [];
      if (userRes.ok) {
        userItems = userRes.items;
        usersLoaded = true;
      }
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('upstreams.errorFallback');
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  onMount(() => {
    void loadUpstreams(false);
  });

  function openCreateModal() {
    formName = '';
    formBaseUrl = '';
    formEnabled = true;
    formPriority = 100;
    formPrimaryCatalog = items.length === 0;
    formSearchEnabled = true;
    formPlaybackEnabled = true;
    formIpMode = 'standard';
    formForwardRealIp = false;
    formCidrsText = '';
    formOutboundProxy = '';
    formConnectTimeout = 10000;
    formRequestTimeout = 30000;
    formMaxSessions = 10;
    formMaxDevices = 20;
    formMaxOnlineDevices = 10;
    includeAccount = true;
    grantCurrentAdmin = true;
    accLabel = i18n.t('upstreams.defaultAccountLabel');
    accAuthMode = 'user_binding';
    accUsername = '';
    accPassword = '';
    accAccessToken = '';
    accUpstreamUserId = '';
    createError = null;
    createOpen = true;
  }

  function openDrawer(id: string, tab: 'diagnostics' | 'transport' | 'settings' | 'accounts') {
    drawerTab = tab;
    selectedId = id;
  }

  function accountAuthSummary(accounts: UpstreamAccountView[] | undefined): {
    status: string;
    label?: string;
    detail: string;
  } {
    const list = accounts ?? [];
    if (list.length === 0) {
      return { status: 'none', label: i18n.t('upstreams.accountNone'), detail: '' };
    }
    const enabledList = list.filter((a) => a.enabled);
    const activeCount = enabledList.filter((a) => a.status === 'active').length;
    const failedAcc = enabledList.find((a) => a.status === 'auth_failed');
    const expiredAcc = enabledList.find((a) => a.status === 'token_expired');

    const detail =
      list.length === 1
        ? list[0].upstream_username || list[0].label || ''
        : i18n.t('upstreams.accountsCount', { count: list.length });

    if (enabledList.length === 0) {
      return { status: 'disabled', detail };
    }
    if (activeCount > 0) {
      return { status: 'active', label: i18n.t('status.accountActive'), detail };
    }
    if (failedAcc) {
      return { status: 'auth_failed', detail };
    }
    if (expiredAcc) {
      return { status: 'token_expired', detail };
    }
    return { status: enabledList[0].status || 'unknown', detail };
  }

  async function handleRoleUpdate(
    row: UpstreamListItem,
    patch: UpstreamRolesPayload,
    pendingKey: string
  ) {
    const targetId = row.upstream.id;
    if (rolePending[pendingKey]) return;

    // Optimistic snapshot for instant UI feedback and clean rollback on error
    const prevItems = items.map((entry) => ({
      ...entry,
      upstream: { ...entry.upstream }
    }));

    items = items.map((entry) => {
      if (entry.upstream.id === targetId) {
        return {
          ...entry,
          upstream: {
            ...entry.upstream,
            primary_catalog:
              patch.primary_catalog !== undefined
                ? patch.primary_catalog
                : entry.upstream.primary_catalog,
            search_enabled:
              patch.search_enabled !== undefined
                ? patch.search_enabled
                : entry.upstream.search_enabled,
            playback_enabled:
              patch.playback_enabled !== undefined
                ? patch.playback_enabled
                : entry.upstream.playback_enabled
          }
        };
      }
      if (patch.primary_catalog === true && entry.upstream.primary_catalog) {
        return {
          ...entry,
          upstream: { ...entry.upstream, primary_catalog: false }
        };
      }
      return entry;
    });

    rolePending = { ...rolePending, [pendingKey]: true };
    try {
      await api.updateUpstreamRoles(targetId, patch);
      if (patch.primary_catalog === true) {
        toast.success(i18n.t('upstreams.toastPrimaryChanged', { name: row.upstream.name }));
      } else {
        toast.success(i18n.t('upstreams.toastRoleUpdated', { name: row.upstream.name }));
      }
      await loadUpstreams(true);
    } catch (err) {
      items = prevItems;
      toast.error(err instanceof Error ? err.message : i18n.t('upstreams.errRoleUpdate'));
    } finally {
      const next = { ...rolePending };
      delete next[pendingKey];
      rolePending = next;
    }
  }

  async function handleCreate(e: SubmitEvent) {
    e.preventDefault();
    createError = null;
    if (!formName.trim() || !formBaseUrl.trim()) {
      createError = i18n.t('upstreams.errRequired');
      return;
    }

    creating = true;
    try {
      const payload: UpstreamPayload = {
        name: formName.trim(),
        base_url: formBaseUrl.trim(),
        enabled: formEnabled,
        priority: Number(formPriority),
        primary_catalog: formPrimaryCatalog,
        search_enabled: formSearchEnabled,
        playback_enabled: formPlaybackEnabled,
        client_ip_mode: formIpMode,
        forward_real_ip: formIpMode === 'trusted_forward' ? formForwardRealIp : false,
        allow_private_cidrs: parseMultilineList(formCidrsText),
        outbound_proxy_url: formOutboundProxy.trim(),
        connect_timeout_ms: Number(formConnectTimeout),
        request_timeout_ms: Number(formRequestTimeout),
        max_playback_sessions: Number(formMaxSessions),
        max_devices: Number(formMaxDevices),
        max_online_devices: Number(formMaxOnlineDevices)
      };

      const hasInitialAccount =
        includeAccount && (accUsername.trim() !== '' || accAccessToken.trim() !== '');

      const created = await api.createUpstream(payload);
      const createdId =
        created?.upstream?.id ?? (created as unknown as { id?: string } | null)?.id ?? '';

      if (hasInitialAccount && createdId) {
        try {
          const savedAcc = await api.saveUpstreamAccount(createdId, {
            label: accLabel.trim() || accUsername.trim() || i18n.t('upstreams.defaultAccountLabel'),
            auth_mode: accAuthMode,
            upstream_username: accUsername.trim(),
            password: accPassword || undefined,
            access_token: accAccessToken.trim() || undefined,
            upstream_user_id: accUpstreamUserId.trim() || undefined,
            max_playback_sessions: 2,
            max_devices: 5,
            enabled: true
          });

          if (grantCurrentAdmin && auth.user?.id) {
            let savedAccountId = savedAcc?.id ?? '';
            if (!savedAccountId) {
              const refreshed = await api.listUpstreams().catch(() => ({ items: [] }));
              const found = (refreshed.items ?? []).find((i) => i.upstream.id === createdId);
              savedAccountId = found?.accounts?.[0]?.id ?? '';
            }
            if (savedAccountId) {
              try {
                await api.putUserPermission(auth.user.id, {
                  upstream_id: createdId,
                  upstream_account_id: savedAccountId,
                  access_mode: accAuthMode,
                  can_playback: true,
                  enabled: true
                });
              } catch (permErr) {
                toast.error(
                  i18n.t('upstreams.errGrantPartial', {
                    error: permErr instanceof Error ? permErr.message : i18n.t('common.error')
                  })
                );
              }
            }
          }
        } catch (accErr) {
          toast.error(
            i18n.t('upstreams.errAccountPartial', {
              error: accErr instanceof Error ? accErr.message : i18n.t('common.error')
            })
          );
        }
      }

      toast.success(i18n.t('upstreams.toastAdded', { name: formName.trim() }));
      createOpen = false;
      await loadUpstreams(true);
      if (createdId) {
        openDrawer(createdId, 'diagnostics');
      }
    } catch (err) {
      createError = err instanceof Error ? err.message : i18n.t('upstreams.errCreateFailed');
    } finally {
      creating = false;
    }
  }
</script>

<div class="space-y-5">
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
        {i18n.t('upstreams.title')}
      </h2>
      <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
        {i18n.t('upstreams.subtitle')}
      </p>
    </div>

    <div class="flex items-center gap-2">
      <button
        type="button"
        class="btn-secondary"
        disabled={loading || refreshing}
        onclick={() => loadUpstreams(true)}
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
        <span>{i18n.t('common.refresh')}</span>
      </button>
      <button type="button" class="btn-primary" onclick={openCreateModal}>
        <Plus class="h-3.5 w-3.5" />
        <span>{i18n.t('upstreams.add')}</span>
      </button>
    </div>
  </div>

  <div class="surface-card overflow-hidden">
    {#if loading && items.length === 0}
      <StatePanel
        state="loading"
        title={i18n.t('upstreams.loadingTitle')}
        description={i18n.t('upstreams.loadingDesc')}
      />
    {:else if errorMsg && items.length === 0}
      <StatePanel
        state="error"
        title={i18n.t('upstreams.errorTitle')}
        description={errorMsg}
        onRetry={() => loadUpstreams(false)}
      />
    {:else if items.length === 0}
      <StatePanel
        state="empty"
        title={i18n.t('upstreams.emptyTitle')}
        description={i18n.t('upstreams.emptyDesc')}
      >
        {#snippet action()}
          <button type="button" class="btn-primary" onclick={openCreateModal}>
            <Plus class="h-3.5 w-3.5" />
            <span>{i18n.t('upstreams.addFirst')}</span>
          </button>
        {/snippet}
      </StatePanel>
    {:else}
      <div class="overflow-x-auto">
        <table class="w-full text-left text-xs">
          <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
            <tr>
              <th class="px-4 py-2.5">{i18n.t('upstreams.colUpstream')}</th>
              <th class="px-4 py-2.5">{i18n.t('upstreams.colHealth')}</th>
              <th class="px-4 py-2.5">{i18n.t('upstreams.colDirectRedirect')}</th>
              <th class="px-4 py-2.5">{i18n.t('upstreams.colRoles')}</th>
              <th class="px-4 py-2.5">{i18n.t('upstreams.colLatency')}</th>
              <th class="px-4 py-2.5">{i18n.t('upstreams.colAccountAuth')}</th>
              <th class="px-4 py-2.5 text-right">{i18n.t('upstreams.colActions')}</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
            {#each items as row (row.upstream.id)}
              {@const apiLat = row.health?.api_latency_ms || row.health?.latency_ms || 0}
              {@const mediaTtfb = row.health?.media_ttfb_ms ?? 0}
              {@const accAuth = accountAuthSummary(row.accounts)}
              {@const searchKey = `${row.upstream.id}:search`}
              {@const playKey = `${row.upstream.id}:playback`}
              {@const primaryKey = `${row.upstream.id}:primary`}
              <tr
                class="cursor-pointer transition-colors hover:bg-zinc-50/80 dark:hover:bg-zinc-900/50"
                onclick={() => openDrawer(row.upstream.id, 'diagnostics')}
              >
                <td class="px-4 py-3">
                  <div class="flex flex-wrap items-center gap-1.5">
                    <span class="font-medium text-zinc-950 dark:text-zinc-50">
                      {row.upstream.name}
                    </span>
                    {#if row.upstream.primary_catalog}
                      <span
                        class="inline-flex items-center gap-1 rounded-full border border-indigo-500/25 bg-indigo-500/10 px-2 py-0.5 text-[11px] font-medium leading-4 whitespace-nowrap text-indigo-700 dark:border-indigo-400/25 dark:bg-indigo-400/12 dark:text-indigo-300"
                      >
                        <Star class="h-3 w-3 fill-current" />
                        <span>{i18n.t('upstreams.primaryCatalogBadge')}</span>
                      </span>
                    {/if}
                    {#if !row.upstream.enabled}
                      <StatusBadge status="disabled" showDot={false} />
                    {/if}
                    {#if usersLoaded && (boundUsersCountByUpstream[row.upstream.id] ?? 0) === 0}
                      <button
                        type="button"
                        title={i18n.t('upstreams.noUsersBoundHint')}
                        onclick={(e) => {
                          e.stopPropagation();
                          openDrawer(row.upstream.id, 'accounts');
                        }}
                        class="inline-flex cursor-pointer items-center gap-1 rounded-full border border-amber-500/25 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium leading-4 whitespace-nowrap text-amber-700 transition-colors hover:bg-amber-500/18 dark:border-amber-500/22 dark:bg-amber-500/12 dark:text-amber-400 dark:hover:bg-amber-500/20"
                      >
                        <span class="h-1.5 w-1.5 rounded-full bg-amber-500 dark:bg-amber-400"></span>
                        <span>{i18n.t('upstreams.noUsersBound')}</span>
                      </button>
                    {/if}
                  </div>
                  <p class="mt-0.5 max-w-[260px] truncate font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                    {row.upstream.base_url}
                  </p>
                </td>
                <td class="px-4 py-3 whitespace-nowrap">
                  <StatusBadge status={row.health?.status || 'unknown'} />
                </td>
                <td class="px-4 py-3 whitespace-nowrap" onclick={(e) => e.stopPropagation()}>
                  <button
                    type="button"
                    class="inline-flex"
                    title={row.upstream.proxy_fallback_reason || row.upstream.direct_fail_reason || ''}
                    onclick={() => openDrawer(row.upstream.id, 'transport')}
                  >
                    <StatusBadge
                      status={directRedirectBadgeStatus(directRedirectKind(row.upstream))}
                    />
                  </button>
                </td>
                <td class="px-4 py-3" onclick={(e) => e.stopPropagation()}>
                  <div class="flex flex-wrap items-center gap-1.5">
                    <button
                      type="button"
                      role="switch"
                      aria-checked={row.upstream.search_enabled}
                      title={i18n.t('upstreams.roleSearchTitle')}
                      disabled={Boolean(rolePending[searchKey])}
                      onclick={() =>
                        handleRoleUpdate(
                          row,
                          { search_enabled: !row.upstream.search_enabled },
                          searchKey
                        )}
                      class="inline-flex cursor-pointer items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium leading-4 whitespace-nowrap transition-colors disabled:opacity-60 {row.upstream.search_enabled
                        ? 'border-emerald-500/25 bg-emerald-500/10 text-emerald-700 hover:bg-emerald-500/18 dark:border-emerald-500/22 dark:bg-emerald-500/12 dark:text-emerald-300 dark:hover:bg-emerald-500/20'
                        : 'border-zinc-300/80 bg-zinc-100/70 text-zinc-500 hover:bg-zinc-200/70 dark:border-zinc-700 dark:bg-zinc-800/60 dark:text-zinc-400 dark:hover:bg-zinc-800'}"
                    >
                      {#if rolePending[searchKey]}
                        <Loader2 class="h-3 w-3 animate-spin" />
                      {:else}
                        <Search class="h-3 w-3" />
                      {/if}
                      <span>{i18n.t('upstreams.roleSearch')}</span>
                    </button>

                    <button
                      type="button"
                      role="switch"
                      aria-checked={row.upstream.playback_enabled}
                      title={i18n.t('upstreams.rolePlaybackTitle')}
                      disabled={Boolean(rolePending[playKey])}
                      onclick={() =>
                        handleRoleUpdate(
                          row,
                          { playback_enabled: !row.upstream.playback_enabled },
                          playKey
                        )}
                      class="inline-flex cursor-pointer items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium leading-4 whitespace-nowrap transition-colors disabled:opacity-60 {row.upstream.playback_enabled
                        ? 'border-sky-500/25 bg-sky-500/10 text-sky-700 hover:bg-sky-500/18 dark:border-sky-500/22 dark:bg-sky-500/12 dark:text-sky-300 dark:hover:bg-sky-500/20'
                        : 'border-zinc-300/80 bg-zinc-100/70 text-zinc-500 hover:bg-zinc-200/70 dark:border-zinc-700 dark:bg-zinc-800/60 dark:text-zinc-400 dark:hover:bg-zinc-800'}"
                    >
                      {#if rolePending[playKey]}
                        <Loader2 class="h-3 w-3 animate-spin" />
                      {:else}
                        <Play class="h-3 w-3" />
                      {/if}
                      <span>{i18n.t('upstreams.rolePlayback')}</span>
                    </button>

                    {#if !row.upstream.primary_catalog && row.upstream.enabled}
                      <button
                        type="button"
                        disabled={Boolean(rolePending[primaryKey])}
                        onclick={() =>
                          handleRoleUpdate(row, { primary_catalog: true }, primaryKey)}
                        class="inline-flex cursor-pointer items-center gap-1 rounded-full border border-zinc-300/80 bg-white/80 px-2.5 py-0.5 text-[11px] font-medium leading-4 whitespace-nowrap text-zinc-700 transition-colors hover:border-indigo-400/50 hover:bg-indigo-500/8 hover:text-indigo-700 disabled:opacity-60 dark:border-zinc-700 dark:bg-zinc-900/70 dark:text-zinc-300 dark:hover:border-indigo-400/40 dark:hover:bg-indigo-400/12 dark:hover:text-indigo-300"
                      >
                        {#if rolePending[primaryKey]}
                          <Loader2 class="h-3 w-3 animate-spin" />
                          <span>{i18n.t('upstreams.settingPrimary')}</span>
                        {:else}
                          <Star class="h-3 w-3" />
                          <span>{i18n.t('upstreams.setPrimaryBtn')}</span>
                        {/if}
                      </button>
                    {/if}
                  </div>
                </td>
                <td class="tnum px-4 py-3 whitespace-nowrap">
                  <div class="font-mono text-zinc-700 dark:text-zinc-300">
                    {apiLat ? `${apiLat} ms` : '—'}
                  </div>
                  {#if mediaTtfb > 0}
                    <div class="mt-0.5 font-mono text-[10px] text-zinc-500 dark:text-zinc-400">
                      {i18n.t('upstreams.mediaTtfb', { ms: mediaTtfb })}
                    </div>
                  {/if}
                </td>
                <td class="px-4 py-3 whitespace-nowrap" onclick={(e) => e.stopPropagation()}>
                  <button
                    type="button"
                    class="group flex cursor-pointer flex-col items-start text-left"
                    onclick={() => openDrawer(row.upstream.id, 'accounts')}
                  >
                    <StatusBadge status={accAuth.status} label={accAuth.label} />
                    {#if accAuth.detail}
                      <span class="mt-0.5 max-w-[140px] truncate text-[11px] text-zinc-500 group-hover:text-zinc-800 dark:text-zinc-400 dark:group-hover:text-zinc-200">
                        {accAuth.detail}
                      </span>
                    {/if}
                  </button>
                </td>
                <td
                  class="px-4 py-3 text-right whitespace-nowrap"
                  onclick={(e) => e.stopPropagation()}
                >
                  <div class="inline-flex items-center gap-1">
                    <button
                      type="button"
                      class="btn-ghost px-2 py-1 text-xs"
                      onclick={() => openDrawer(row.upstream.id, 'diagnostics')}
                    >
                      <Activity class="h-3.5 w-3.5" />
                      <span>{i18n.t('common.test')}</span>
                    </button>
                    <button
                      type="button"
                      class="btn-secondary px-2.5 py-1 text-xs"
                      onclick={() => openDrawer(row.upstream.id, 'settings')}
                    >
                      <SlidersHorizontal class="h-3.5 w-3.5" />
                      <span>{i18n.t('drawer.tabSettings')}</span>
                    </button>
                  </div>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    {/if}
  </div>
</div>

<!-- Add Upstream Modal -->
<Modal
  open={createOpen}
  title={i18n.t('upstreams.modalTitle')}
  subtitle={i18n.t('upstreams.modalSubtitle')}
  maxWidth="max-w-xl"
  onClose={() => (createOpen = false)}
>
  <form id="create-upstream-form" onsubmit={handleCreate} class="space-y-4">
    {#if createError}
      <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300">
        {createError}
      </div>
    {/if}

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-3">
      <div class="sm:col-span-2">
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-up-name">
          {i18n.t('upstreams.displayName')}
        </label>
        <input
          id="new-up-name"
          class="input-field"
          bind:value={formName}
          placeholder={i18n.t('upstreams.displayNamePlaceholder')}
          required
        />
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-up-prio">
          {i18n.t('upstreams.priority')}
        </label>
        <input
          id="new-up-prio"
          type="number"
          class="input-field tnum"
          bind:value={formPriority}
        />
      </div>
    </div>

    <div>
      <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-up-url">
        {i18n.t('upstreams.baseUrl')}
      </label>
      <input
        id="new-up-url"
        type="url"
        class="input-field font-mono"
        bind:value={formBaseUrl}
        placeholder="https://emby.example.com"
        required
      />
    </div>

    <!-- Server Roles -->
    <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3 dark:border-zinc-800 dark:bg-zinc-900/50">
      <p class="mb-2 text-[11px] font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
        {i18n.t('upstreams.rolesSection')}
      </p>
      <div class="flex flex-wrap items-center gap-x-5 gap-y-2 text-xs text-zinc-700 dark:text-zinc-300">
        <label class="flex items-center gap-2">
          <input type="checkbox" bind:checked={formPrimaryCatalog} class="rounded border-zinc-300" />
          <span>{i18n.t('upstreams.primaryCatalogBadge')}</span>
        </label>
        <label class="flex items-center gap-2">
          <input type="checkbox" bind:checked={formSearchEnabled} class="rounded border-zinc-300" />
          <span>{i18n.t('upstreams.roleSearchLabel')}</span>
        </label>
        <label class="flex items-center gap-2">
          <input type="checkbox" bind:checked={formPlaybackEnabled} class="rounded border-zinc-300" />
          <span>{i18n.t('upstreams.rolePlaybackLabel')}</span>
        </label>
      </div>
    </div>

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-ip-mode">
          {i18n.t('upstreams.clientIpMode')}
        </label>
        <select id="new-ip-mode" class="input-field" bind:value={formIpMode}>
          <option value="standard">{i18n.t('upstreams.ipModeStandard')}</option>
          <option value="trusted_forward">{i18n.t('upstreams.ipModeTrusted')}</option>
        </select>
      </div>
      <div class="flex items-end pb-1">
        <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
          <input
            type="checkbox"
            bind:checked={formForwardRealIp}
            disabled={formIpMode !== 'trusted_forward'}
            class="rounded border-zinc-300"
          />
          <span>{i18n.t('upstreams.forwardIpHeaders')}</span>
        </label>
      </div>
    </div>

    {#if formIpMode === 'trusted_forward' && formForwardRealIp}
      <div class="flex items-start gap-2 rounded-lg border border-amber-500/25 bg-amber-500/8 px-3 py-2 text-xs text-amber-800 dark:text-amber-300">
        <AlertTriangle class="mt-0.5 h-3.5 w-3.5 shrink-0" />
        <span>
          {i18n.t('upstreams.unverifiedWarn')}
        </span>
      </div>
    {/if}

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-cidrs">
          {i18n.t('upstreams.allowedCidrs')}
        </label>
        <textarea
          id="new-cidrs"
          rows="2"
          class="input-field font-mono text-xs"
          bind:value={formCidrsText}
          placeholder="192.168.1.0/24"
        ></textarea>
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-proxy">
          {i18n.t('upstreams.outboundProxy')}
        </label>
        <input
          id="new-proxy"
          class="input-field font-mono"
          bind:value={formOutboundProxy}
          placeholder="http:// / socks5://"
        />
        <label class="mt-2.5 flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
          <input type="checkbox" bind:checked={formEnabled} class="rounded border-zinc-300" />
          <span>{i18n.t('upstreams.enabledImmediately')}</span>
        </label>
      </div>
    </div>

    <div class="grid grid-cols-3 gap-2.5">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-ms">
          {i18n.t('upstreams.maxSessions')}
        </label>
        <input id="new-ms" type="number" min="0" class="input-field tnum" bind:value={formMaxSessions} />
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-md">
          {i18n.t('upstreams.maxDevices')}
        </label>
        <input id="new-md" type="number" min="0" class="input-field tnum" bind:value={formMaxDevices} />
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="new-mod">
          {i18n.t('upstreams.maxOnline')}
        </label>
        <input id="new-mod" type="number" min="0" class="input-field tnum" bind:value={formMaxOnlineDevices} />
      </div>
    </div>

    <!-- Optional Initial Account -->
    <div class="rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/50">
      <label class="flex items-center gap-2 text-xs font-medium text-zinc-800 dark:text-zinc-200">
        <input type="checkbox" bind:checked={includeAccount} class="rounded border-zinc-300" />
        <span>{i18n.t('upstreams.attachAccount')}</span>
      </label>

      {#if includeAccount}
        <div class="mt-3 grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div>
            <label class="mb-1 block text-xs text-zinc-600 dark:text-zinc-400" for="init-acc-label">
              {i18n.t('upstreams.accountLabel')}
            </label>
            <input id="init-acc-label" class="input-field" bind:value={accLabel} />
          </div>
          <div>
            <label class="mb-1 block text-xs text-zinc-600 dark:text-zinc-400" for="init-acc-mode">
              {i18n.t('upstreams.authMode')}
            </label>
            <select id="init-acc-mode" class="input-field" bind:value={accAuthMode}>
              <option value="personal">{i18n.t('authMode.personal')}</option>
              <option value="user_binding">{i18n.t('authMode.user_binding')}</option>
              <option value="authorized_shared">{i18n.t('authMode.authorized_shared')}</option>
            </select>
          </div>
          <div>
            <label class="mb-1 block text-xs text-zinc-600 dark:text-zinc-400" for="init-acc-user">
              {i18n.t('upstreams.upstreamUsername')}
            </label>
            <input id="init-acc-user" class="input-field" bind:value={accUsername} placeholder="emby_user" />
          </div>
          <div>
            <label class="mb-1 block text-xs text-zinc-600 dark:text-zinc-400" for="init-acc-pass">
              {i18n.t('upstreams.upstreamPassword')}
            </label>
            <input
              id="init-acc-pass"
              type="password"
              class="input-field"
              bind:value={accPassword}
              autocomplete="new-password"
              placeholder="••••••••"
            />
          </div>
          <div>
            <label class="mb-1 block text-xs text-zinc-600 dark:text-zinc-400" for="init-acc-token">
              {i18n.t('upstreams.orAccessToken')}
            </label>
            <input
              id="init-acc-token"
              type="password"
              class="input-field font-mono"
              bind:value={accAccessToken}
              autocomplete="off"
              placeholder={i18n.t('upstreams.optionalTokenPlaceholder')}
            />
          </div>
          <div>
            <label class="mb-1 block text-xs text-zinc-600 dark:text-zinc-400" for="init-acc-uid">
              {i18n.t('upstreams.upstreamUserId')}
            </label>
            <input id="init-acc-uid" class="input-field font-mono" bind:value={accUpstreamUserId} />
          </div>
        </div>

        <label class="mt-3 flex items-center gap-2 border-t border-zinc-200/70 pt-3 text-xs text-zinc-700 dark:border-zinc-800 dark:text-zinc-300">
          <input type="checkbox" bind:checked={grantCurrentAdmin} class="rounded border-zinc-300" />
          <span>{i18n.t('upstreams.grantCurrentAdmin')}</span>
        </label>
      {/if}
    </div>
  </form>

  {#snippet footer()}
    <button type="button" class="btn-secondary" onclick={() => (createOpen = false)}>
      {i18n.t('common.cancel')}
    </button>
    <button type="submit" form="create-upstream-form" class="btn-primary" disabled={creating}>
      {#if creating}
        <Loader2 class="h-3.5 w-3.5 animate-spin" />
        <span>{i18n.t('upstreams.creating')}</span>
      {:else}
        <span>{i18n.t('upstreams.createBtn')}</span>
      {/if}
    </button>
  {/snippet}
</Modal>

<!-- Slide-over Diagnostics / Config / Accounts Drawer -->
<UpstreamDrawer
  item={selectedItem}
  {users}
  initialTab={drawerTab}
  isCurrentAdminBound={selectedItem ? currentAdminBoundUpstreams.has(selectedItem.upstream.id) : false}
  boundUsersCount={selectedItem ? (boundUsersCountByUpstream[selectedItem.upstream.id] ?? 0) : 0}
  {usersLoaded}
  onClose={() => (selectedId = null)}
  onUpdated={() => loadUpstreams(true)}
  onDeleted={() => loadUpstreams(true)}
/>

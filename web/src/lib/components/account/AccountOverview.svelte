<script lang="ts">
  import {
    AlertCircle,
    ChevronRight,
    Film,
    Globe,
    Laptop,
    Monitor,
    RefreshCw,
    Shield,
    Smartphone,
    Tablet,
    Tv
  } from 'lucide-svelte';
  import { api } from '$lib/api';
  import { formatDateTime, formatRelativeTime, normalizeSession } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import {
    detectDeviceCategory,
    getMediaDisplayTitle,
    getUserInitials,
    normalizeAuthorizedUpstream,
    toMediaWatchItem
  } from '$lib/media';
  import { accountStore } from '$lib/stores/account.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type { Device, MediaWatchItem } from '$lib/types';
  import AccountStats from './AccountStats.svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import ConnectionAddress from './ConnectionAddress.svelte';
  import ContinueWatchingCard from './ContinueWatchingCard.svelte';
  import MediaSkeleton from './MediaSkeleton.svelte';

  const RESUME_FETCH_LIMIT = 12;
  const RESUME_DISPLAY_LIMIT = 9;

  let resumeItems = $state<MediaWatchItem[]>([]);
  let resumeLoading = $state(true);
  let resumeRefreshing = $state(false);
  let resumeError = $state<string | null>(null);

  let busyItemId = $state<string | null>(null);
  let pendingDeleteItem = $state<MediaWatchItem | null>(null);
  let deletingItem = $state(false);

  let resumeFetchSeq = 0;

  async function fetchResumeItems(silent = false): Promise<void> {
    const seq = ++resumeFetchSeq;
    if (silent && resumeItems.length > 0) {
      resumeRefreshing = true;
    } else if (!silent) {
      resumeLoading = true;
    }
    resumeError = null;

    try {
      const res = await api.getAccountWatchHistory({
        tab: 'resume',
        limit: RESUME_FETCH_LIMIT
      });
      if (seq !== resumeFetchSeq) return;
      resumeItems = (res.items ?? []).map((raw) => toMediaWatchItem(raw, 'account'));
      accountStore.updateWatchSummary(res.summary);
    } catch (err) {
      if (seq !== resumeFetchSeq) return;
      resumeError = err instanceof Error ? err.message : i18n.t('watch.errorFallback');
    } finally {
      if (seq === resumeFetchSeq) {
        resumeLoading = false;
        resumeRefreshing = false;
      }
    }
  }

  $effect(() => {
    const userId = auth.user?.id;
    if (!auth.isAuthenticated || !userId) return;
    void accountStore.ensureLoaded(userId);
    void fetchResumeItems(false);
  });

  async function handleRefresh(): Promise<void> {
    await Promise.all([accountStore.loadSummary(true), fetchResumeItems(true)]);
  }

  async function handleToggleFavorite(item: MediaWatchItem): Promise<void> {
    busyItemId = item.gatewayItemId;
    const nextFav = !item.isFavorite;
    try {
      await api.setAccountWatchFavorite(item.gatewayItemId, nextFav);
      toast.success(
        nextFav ? i18n.t('watch.toastFavorited') : i18n.t('watch.toastUnfavorited')
      );
      await fetchResumeItems(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

  async function handleTogglePlayed(item: MediaWatchItem): Promise<void> {
    busyItemId = item.gatewayItemId;
    const nextPlayed = !item.played;
    try {
      await api.setAccountWatchPlayed(item.gatewayItemId, nextPlayed);
      toast.success(nextPlayed ? i18n.t('watch.toastPlayed') : i18n.t('watch.toastUnplayed'));
      await fetchResumeItems(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      busyItemId = null;
    }
  }

  function handleRequestDelete(item: MediaWatchItem): void {
    pendingDeleteItem = item;
  }

  async function confirmDeleteItem(): Promise<void> {
    const target = pendingDeleteItem;
    if (!target) return;
    deletingItem = true;
    busyItemId = target.gatewayItemId;
    try {
      await api.deleteAccountWatchHistory(target.gatewayItemId);
      toast.success(i18n.t('watch.toastDeleted'));
      pendingDeleteItem = null;
      await fetchResumeItems(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('watch.errAction'));
    } finally {
      deletingItem = false;
      busyItemId = null;
    }
  }

  function deviceSeenTimestamp(device: Device): number {
    const iso = device.last_seen_at || device.first_seen_at || '';
    const ts = Date.parse(iso);
    return Number.isNaN(ts) ? 0 : ts;
  }

  const user = $derived(accountStore.summary?.user ?? auth.user);
  const endpointUrl = $derived(
    accountStore.summary?.emby_endpoint ||
      accountStore.summary?.public_url ||
      auth.embyEndpoint ||
      auth.publicUrl ||
      ''
  );
  const activeSessions = $derived(
    (accountStore.summary?.active_sessions ?? []).map(normalizeSession)
  );
  const activeDeviceIds = $derived(new Set(activeSessions.map((s) => s.device_id).filter(Boolean)));
  const devices = $derived(accountStore.summary?.devices ?? []);
  const authorizedUpstreams = $derived(
    (accountStore.summary?.authorized_upstreams ?? []).map(normalizeAuthorizedUpstream)
  );

  const recentDevices = $derived(
    [...devices].sort((a, b) => deviceSeenTimestamp(b) - deviceSeenTimestamp(a)).slice(0, 3)
  );

  const visibleResumeItems = $derived(resumeItems.slice(0, RESUME_DISPLAY_LIMIT));

  const resumeCount = $derived(accountStore.watchSummary?.resume_count ?? resumeItems.length);
  const favoritesCount = $derived(accountStore.watchSummary?.favorites_count ?? 0);
  const devicesCount = $derived(devices.length);
  const upstreamsCount = $derived(authorizedUpstreams.length);

  const isRefreshing = $derived(accountStore.refreshing || resumeRefreshing);
  const initials = $derived(getUserInitials(user?.display_name, user?.username));
  const primarySession = $derived(activeSessions[0] ?? null);
</script>

<div class="space-y-8 sm:space-y-10">
  <!-- 1. Top Identity Header -->
  <header class="flex flex-wrap items-center justify-between gap-4">
    <div class="flex min-w-0 items-center gap-3.5 sm:gap-4">
      <div
        class="flex h-12 w-12 shrink-0 items-center justify-center rounded-2xl bg-[var(--ps-accent)] text-[15px] font-semibold tracking-tight text-[var(--ps-accent-fg)] shadow-xs select-none"
        aria-hidden="true"
      >
        {initials}
      </div>

      <div class="min-w-0">
        <h1
          class="truncate text-2xl font-semibold tracking-[-0.02em] text-[var(--ps-text-primary)] sm:text-[26px]"
        >
          {user?.display_name || user?.username || i18n.t('common.account')}
        </h1>

        <div
          class="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[13px] text-[var(--ps-text-secondary)]"
        >
          {#if user?.username}
            <span class="font-mono">@{user.username}</span>
          {/if}
          {#if user}
            <span class="text-[var(--ps-text-tertiary)]" aria-hidden="true">·</span>
            <span class="inline-flex items-center gap-1.5">
              <span
                class="h-1.5 w-1.5 rounded-full {user.enabled ? 'bg-emerald-500' : 'bg-rose-500'}"
                aria-hidden="true"
              ></span>
              <span>{user.enabled ? i18n.t('common.enabled') : i18n.t('common.disabled')}</span>
            </span>
          {/if}
        </div>
      </div>
    </div>

    <div class="flex shrink-0 items-center gap-2">
      <button
        type="button"
        class="ps-btn-secondary ps-focus"
        disabled={accountStore.loading || isRefreshing}
        onclick={handleRefresh}
        aria-label={i18n.t('common.refresh')}
      >
        <RefreshCw class="h-3.5 w-3.5 {isRefreshing ? 'animate-spin' : ''}" />
        <span class="hidden sm:inline">{i18n.t('common.refresh')}</span>
      </button>

      {#if auth.isAdmin}
        <a href="/admin" class="ps-btn-secondary ps-focus">
          <Shield class="h-3.5 w-3.5 text-[var(--ps-text-secondary)]" />
          <span>{i18n.t('nav.adminConsole')}</span>
        </a>
      {/if}
    </div>
  </header>

  {#if accountStore.error && !accountStore.summary}
    <div
      class="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-rose-500/25 bg-rose-500/[0.06] px-4 py-3 text-[13px] text-rose-700 dark:border-rose-400/25 dark:text-rose-300"
      role="alert"
    >
      <div class="flex min-w-0 items-center gap-2.5">
        <AlertCircle class="h-4 w-4 shrink-0" />
        <span class="min-w-0 truncate">{accountStore.error}</span>
      </div>
      <button
        type="button"
        class="ps-btn-secondary ps-focus h-8 px-3 text-[12px]"
        onclick={() => {
          void accountStore.loadSummary(false);
          void fetchResumeItems(false);
        }}
      >
        {i18n.t('common.retry')}
      </button>
    </div>
  {/if}

  <!-- 2. Lightweight Typographic Stats Strip -->
  <AccountStats
    {resumeCount}
    {favoritesCount}
    {devicesCount}
    {upstreamsCount}
    loadingStats={resumeLoading && !accountStore.watchSummary}
  />

  <!-- 3. Active Session Subtle Notice (shown ONLY when active sessions exist) -->
  {#if activeSessions.length > 0 && primarySession}
    <div
      class="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-xl border border-emerald-500/20 bg-emerald-500/[0.045] px-3.5 py-2.5 dark:border-emerald-400/20 dark:bg-emerald-400/[0.06]"
    >
      <div class="flex min-w-0 items-center gap-2.5 text-[13px]">
        <span class="relative flex h-2 w-2 shrink-0" aria-hidden="true">
          <span
            class="absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-75"
          ></span>
          <span class="relative inline-flex h-2 w-2 rounded-full bg-emerald-500"></span>
        </span>

        <span class="tnum shrink-0 font-medium text-emerald-700 dark:text-emerald-300">
          {activeSessions.length === 1
            ? i18n.t('ps.activeSessionBanner', { count: activeSessions.length })
            : i18n.t('ps.activeSessionBannerMany', { count: activeSessions.length })}
        </span>

        {#if primarySession.item_title}
          <span class="hidden text-[var(--ps-text-tertiary)] sm:inline" aria-hidden="true">·</span>
          <span
            class="min-w-0 truncate font-medium text-[var(--ps-text-primary)]"
            title={primarySession.item_title}
          >
            {primarySession.item_title}
          </span>
        {/if}

        {#if primarySession.device_name || primarySession.client_name}
          <span
            class="hidden truncate text-[var(--ps-text-secondary)] md:inline"
            title={primarySession.device_name || primarySession.client_name}
          >
            · {primarySession.device_name || primarySession.client_name}
          </span>
        {/if}
      </div>

      <a
        href="/account/devices"
        class="group ps-focus inline-flex shrink-0 items-center gap-0.5 rounded-md text-[12px] font-medium text-emerald-700 transition-colors hover:text-emerald-900 dark:text-emerald-300 dark:hover:text-emerald-200"
      >
        <span>{i18n.t('ps.viewSessions')}</span>
        <ChevronRight class="h-3.5 w-3.5 transition-transform group-hover:translate-x-0.5" />
      </a>
    </div>
  {/if}

  <!-- 4. Continue Watching Shelf / 16:9 Grid -->
  <section aria-labelledby="continue-watching-heading" class="space-y-4">
    <div class="flex items-baseline justify-between gap-4">
      <h2
        id="continue-watching-heading"
        class="text-[17px] font-semibold tracking-[-0.015em] text-[var(--ps-text-primary)] sm:text-[18px]"
      >
        {i18n.t('ps.continueWatchingTitle')}
      </h2>

      <a
        href="/account/history"
        class="group ps-focus inline-flex shrink-0 items-center gap-0.5 rounded-md text-[13px] font-medium text-[var(--ps-text-secondary)] transition-colors hover:text-[var(--ps-text-primary)]"
      >
        <span>{i18n.t('ps.viewAllHistory')}</span>
        <ChevronRight class="h-3.5 w-3.5 transition-transform group-hover:translate-x-0.5" />
      </a>
    </div>

    {#if resumeLoading && resumeItems.length === 0}
      <MediaSkeleton variant="continue-row" count={3} />
    {:else if resumeError && resumeItems.length === 0}
      <div
        class="flex flex-col items-center justify-center gap-2 rounded-2xl border border-[var(--ps-border)] bg-[var(--ps-surface)] px-5 py-10 text-center"
      >
        <AlertCircle class="h-5 w-5 text-[var(--ps-text-tertiary)]" />
        <p class="text-[14px] font-medium text-[var(--ps-text-primary)]">
          {i18n.t('watch.errorTitle')}
        </p>
        <p class="max-w-sm text-[12px] text-[var(--ps-text-secondary)]">{resumeError}</p>
        <button
          type="button"
          class="ps-btn-secondary ps-focus mt-2 h-8 px-3 text-[12px]"
          onclick={() => fetchResumeItems(false)}
        >
          {i18n.t('common.retry')}
        </button>
      </div>
    {:else if visibleResumeItems.length === 0}
      <div
        class="flex flex-col items-center justify-center gap-1.5 rounded-2xl border border-dashed border-[var(--ps-border)] px-5 py-10 text-center"
      >
        <Film class="h-5 w-5 stroke-[1.6] text-[var(--ps-text-tertiary)]" />
        <p class="mt-1 text-[14px] font-medium text-[var(--ps-text-primary)]">
          {i18n.t('watch.emptyResumeTitle')}
        </p>
        <p class="max-w-md text-[12px] text-[var(--ps-text-secondary)]">
          {i18n.t('watch.emptyResumeDesc')}
        </p>
      </div>
    {:else}
      <!-- Horizontal snap shelf on mobile; clean 2-col / 3-col 16:9 grid on sm+/lg+ -->
      <div
        class="ps-no-scrollbar -mx-4 flex snap-x snap-mandatory gap-4 overflow-x-auto px-4 pb-2 sm:mx-0 sm:grid sm:grid-cols-2 sm:gap-5 sm:overflow-visible sm:px-0 sm:pb-0 lg:grid-cols-3"
      >
        {#each visibleResumeItems as item (item.gatewayItemId)}
          <div class="w-[78vw] max-w-[300px] shrink-0 snap-start sm:w-auto sm:max-w-none sm:shrink">
            <ContinueWatchingCard
              {item}
              busy={busyItemId === item.gatewayItemId}
              onTogglePlayed={handleTogglePlayed}
              onToggleFavorite={handleToggleFavorite}
              onRequestDelete={handleRequestDelete}
            />
          </div>
        {/each}
      </div>
    {/if}
  </section>

  <!-- 5. Bottom Utility Area: Connection Address + Recent Active Devices -->
  <section class="space-y-6 pt-1">
    <ConnectionAddress {endpointUrl} username={user?.username ?? ''} />

    <div class="space-y-3">
      <div class="flex items-baseline justify-between gap-4">
        <h2
          class="text-[15px] font-semibold tracking-[-0.01em] text-[var(--ps-text-primary)]"
        >
          {i18n.t('ps.recentDevicesTitle')}
        </h2>

        <a
          href="/account/devices"
          class="group ps-focus inline-flex shrink-0 items-center gap-0.5 rounded-md text-[13px] font-medium text-[var(--ps-text-secondary)] transition-colors hover:text-[var(--ps-text-primary)]"
        >
          <span>{i18n.t('ps.manageDevices')}</span>
          <ChevronRight class="h-3.5 w-3.5 transition-transform group-hover:translate-x-0.5" />
        </a>
      </div>

      {#if accountStore.loading && !accountStore.summary}
        <MediaSkeleton variant="settings" count={3} />
      {:else if recentDevices.length === 0}
        <div
          class="flex flex-col items-center justify-center gap-1 rounded-2xl border border-dashed border-[var(--ps-border)] px-5 py-7 text-center"
        >
          <Monitor class="h-4.5 w-4.5 stroke-[1.6] text-[var(--ps-text-tertiary)]" />
          <p class="mt-1 text-[13px] font-medium text-[var(--ps-text-primary)]">
            {i18n.t('account.noDevicesTitle')}
          </p>
          <p class="max-w-sm text-[12px] text-[var(--ps-text-secondary)]">
            {i18n.t('account.noDevicesDesc')}
          </p>
        </div>
      {:else}
        <div class="ps-settings-group">
          {#each recentDevices as device (device.id)}
            {@const category = detectDeviceCategory(device)}
            {@const isPlaying = activeDeviceIds.has(device.id)}
            {@const clientLine =
              [device.client_name, device.client_version].filter(Boolean).join(' ') ||
              i18n.t('common.embyClient')}
            <div class="ps-settings-row flex items-center justify-between gap-3 px-4 py-3">
              <div class="flex min-w-0 items-center gap-3">
                <div
                  class="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl bg-[var(--ps-surface-subtle)] text-[var(--ps-text-secondary)]"
                  aria-hidden="true"
                >
                  {#if category === 'tv'}
                    <Tv class="h-4 w-4" />
                  {:else if category === 'mobile'}
                    <Smartphone class="h-4 w-4" />
                  {:else if category === 'tablet'}
                    <Tablet class="h-4 w-4" />
                  {:else if category === 'desktop'}
                    <Laptop class="h-4 w-4" />
                  {:else if category === 'web'}
                    <Globe class="h-4 w-4" />
                  {:else}
                    <Monitor class="h-4 w-4" />
                  {/if}
                </div>

                <div class="min-w-0">
                  <p
                    class="truncate text-[13.5px] font-medium text-[var(--ps-text-primary)]"
                    title={device.device_name || i18n.t('common.unnamedDevice')}
                  >
                    {device.device_name || i18n.t('common.unnamedDevice')}
                  </p>
                  <p
                    class="truncate text-[12px] text-[var(--ps-text-secondary)]"
                    title={clientLine}
                  >
                    {clientLine}
                  </p>
                </div>
              </div>

              <div class="flex shrink-0 items-center gap-2.5">
                <span
                  class="tnum text-[12px] text-[var(--ps-text-tertiary)]"
                  title={formatDateTime(device.last_seen_at)}
                >
                  {formatRelativeTime(device.last_seen_at)}
                </span>

                {#if device.is_blocked}
                  <span
                    class="h-2 w-2 rounded-full bg-rose-500"
                    title={i18n.t('status.blocked')}
                    aria-label={i18n.t('status.blocked')}
                  ></span>
                {:else if isPlaying}
                  <span
                    class="relative flex h-2 w-2"
                    title={i18n.t('ps.activeNow')}
                    aria-label={i18n.t('ps.activeNow')}
                  >
                    <span
                      class="absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-75"
                    ></span>
                    <span class="relative inline-flex h-2 w-2 rounded-full bg-emerald-500"></span>
                  </span>
                {:else}
                  <span
                    class="h-2 w-2 rounded-full bg-emerald-500/70"
                    title={i18n.t('status.allowed')}
                    aria-label={i18n.t('status.allowed')}
                  ></span>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </div>
  </section>
</div>

<ConfirmDialog
  open={pendingDeleteItem !== null}
  title={i18n.t('ps.confirmDeleteTitle')}
  description={pendingDeleteItem
    ? i18n.t('ps.confirmDeleteDesc', { title: getMediaDisplayTitle(pendingDeleteItem) })
    : ''}
  confirmLabel={i18n.t('ps.confirmDeleteAction')}
  cancelLabel={i18n.t('common.cancel')}
  destructive
  busy={deletingItem}
  onConfirm={confirmDeleteItem}
  onCancel={() => {
    if (!deletingItem) pendingDeleteItem = null;
  }}
/>

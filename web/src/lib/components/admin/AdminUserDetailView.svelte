<script lang="ts">
  import { untrack } from 'svelte';
  import {
    ArrowLeft,
    Clock,
    MonitorSmartphone,
    Play,
    RefreshCw,
    Server,
    Shield
  } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import WatchArchiveView from '$lib/components/account/WatchArchiveView.svelte';
  import { api } from '$lib/api';
  import { formatAuthMode, formatRelativeTime } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { getUserInitials } from '$lib/media';
  import type { UpstreamListItem, UserListItem, UserStateSummary } from '$lib/types';

  let { userId }: { userId: string } = $props();

  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let userItem = $state<UserListItem | null>(null);
  let upstreams = $state<UpstreamListItem[]>([]);
  let loadSeq = 0;

  const upstreamNameMap = $derived.by(() => {
    const map = new Map<string, string>();
    for (const item of upstreams) {
      map.set(item.upstream.id, item.upstream.name);
    }
    return map;
  });

  function upstreamName(id: string): string {
    return upstreamNameMap.get(id) ?? id;
  }

  async function loadData(silent: boolean, targetUserId: string) {
    const seq = ++loadSeq;

    if (!targetUserId) {
      userItem = null;
      errorMsg = null;
      loading = false;
      refreshing = false;
      return;
    }

    if (silent) {
      refreshing = true;
    } else {
      loading = true;
      if (userItem && userItem.user.id !== targetUserId) {
        userItem = null;
      }
    }
    errorMsg = null;

    try {
      const [uRes, upRes] = await Promise.all([api.listUsers(), api.listUpstreams()]);
      if (seq !== loadSeq) return;
      upstreams = upRes.items ?? [];
      userItem = (uRes.items ?? []).find((item) => item.user.id === targetUserId) ?? null;
    } catch (err) {
      if (seq !== loadSeq) return;
      errorMsg = err instanceof Error ? err.message : i18n.t('users.errorFallback');
    } finally {
      if (seq === loadSeq) {
        loading = false;
        refreshing = false;
      }
    }
  }

  $effect(() => {
    const targetId = userId;
    untrack(() => {
      void loadData(false, targetId);
    });
  });

  function handleSummaryChange(summary: UserStateSummary) {
    if (!userItem) return;
    const prev = userItem.state_summary;
    if (
      prev &&
      prev.history_count === summary.history_count &&
      prev.played_count === summary.played_count &&
      prev.resume_count === summary.resume_count &&
      prev.favorites_count === summary.favorites_count &&
      prev.last_played_at === summary.last_played_at
    ) {
      return;
    }
    userItem = { ...userItem, state_summary: summary };
  }
</script>

<div class="space-y-6">
  <!-- Breadcrumb / back link -->
  <div class="flex items-center justify-between gap-3">
    <a
      href="/admin/users"
      class="ps-focus -ml-1 inline-flex items-center gap-1.5 rounded-lg px-1.5 py-1 text-xs font-medium text-[var(--ps-text-secondary)] transition-colors hover:text-[var(--ps-text-primary)]"
    >
      <ArrowLeft class="h-3.5 w-3.5" />
      <span>{i18n.t('adminUsers.backToUsers')}</span>
    </a>
  </div>

  {#if loading && !userItem}
    <div class="ps-surface">
      <StatePanel
        state="loading"
        title={i18n.t('users.loadingTitle')}
        description={i18n.t('users.loadingDesc')}
      />
    </div>
  {:else if errorMsg && !userItem}
    <div class="ps-surface">
      <StatePanel
        state="error"
        title={i18n.t('users.errorTitle')}
        description={errorMsg}
        onRetry={() => loadData(false, userId)}
      />
    </div>
  {:else if !userItem}
    <div class="ps-surface">
      <StatePanel
        state="empty"
        title={i18n.t('adminUsers.detailNotFoundTitle')}
        description={i18n.t('adminUsers.detailNotFoundDesc')}
      >
        {#snippet action()}
          <a href="/admin/users" class="ps-btn-secondary ps-focus">
            <ArrowLeft class="h-3.5 w-3.5" />
            <span>{i18n.t('adminUsers.backToUsers')}</span>
          </a>
        {/snippet}
      </StatePanel>
    </div>
  {:else}
    {@const activeUser = userItem}
    {@const displayName = activeUser.user.display_name || activeUser.user.username}
    {@const initials = getUserInitials(activeUser.user.display_name, activeUser.user.username)}
    {@const permissions = activeUser.permissions ?? []}

    {#if errorMsg}
      <div
        class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-4 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300"
      >
        {errorMsg}
      </div>
    {/if}

    <!-- Editorial User Header Card -->
    <section class="ps-surface p-5 sm:p-6">
      <div class="flex flex-wrap items-start justify-between gap-4">
        <div class="flex min-w-0 items-center gap-4">
          <div
            class="flex h-12 w-12 shrink-0 items-center justify-center rounded-2xl border border-zinc-200/80 bg-zinc-950 text-sm font-semibold tracking-tight text-zinc-50 dark:border-white/10 dark:bg-zinc-100 dark:text-zinc-950"
            aria-hidden="true"
          >
            {initials}
          </div>

          <div class="min-w-0">
            <div class="flex flex-wrap items-center gap-2">
              <h2 class="truncate text-lg font-semibold tracking-tight text-[var(--ps-text-primary)]">
                {displayName}
              </h2>
              <StatusBadge status={activeUser.user.role} showDot={false} />
              <StatusBadge status={activeUser.user.enabled ? 'enabled' : 'disabled'} />
              {#if activeUser.oidc_identity}
                <span
                  class="inline-flex items-center gap-1 rounded-full border border-sky-500/25 bg-sky-500/10 px-2 py-0.5 text-[11px] font-medium text-sky-700 dark:text-sky-300"
                  title="{activeUser.oidc_identity.issuer} · {activeUser.oidc_identity.display_email || activeUser.oidc_identity.preferred_username || activeUser.oidc_identity.subject}"
                >
                  {i18n.t('users.oidcLinked')}
                </span>
              {/if}
            </div>

            <div class="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-[var(--ps-text-secondary)]">
              <span class="font-mono">@{activeUser.user.username}</span>
              <span aria-hidden="true" class="text-[var(--ps-text-tertiary)]">·</span>
              <span>{i18n.t('adminUsers.detailSubtitle')}</span>
            </div>
          </div>
        </div>

        <div class="flex shrink-0 items-center gap-2">
          <button
            type="button"
            class="ps-btn-secondary ps-focus h-8 px-3 text-xs"
            disabled={loading || refreshing}
            onclick={() => loadData(true, activeUser.user.id)}
          >
            <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
            <span>{i18n.t('common.refresh')}</span>
          </button>
        </div>
      </div>

      <!-- Compact Metadata Strip -->
      <div class="tnum mt-5 flex flex-col gap-3 border-t border-[var(--ps-border)] pt-4">
        <div class="flex flex-wrap items-center gap-x-5 gap-y-2 text-xs">
          <span class="inline-flex items-center gap-1.5 text-[var(--ps-text-secondary)]">
            <Shield class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
            <span>{i18n.t('ps.secFieldAuthMode')}:</span>
            <span class="font-medium text-[var(--ps-text-primary)]">
              {formatAuthMode(activeUser.user.auth_mode)}
            </span>
          </span>

          <span class="inline-flex items-center gap-1.5 text-[var(--ps-text-secondary)]">
            <Play class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
            <span class="font-medium text-[var(--ps-text-primary)]">
              {activeUser.user.max_concurrent_sessions > 0
                ? i18n.t('users.quotaSessions', { count: activeUser.user.max_concurrent_sessions })
                : `${i18n.t('ps.secQuotaSessions')}: ${i18n.t('ps.quotaValueUnlimited')}`}
            </span>
          </span>

          <span class="inline-flex items-center gap-1.5 text-[var(--ps-text-secondary)]">
            <MonitorSmartphone class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
            <span class="font-medium text-[var(--ps-text-primary)]">
              {activeUser.user.max_devices > 0
                ? i18n.t('users.quotaDevices', { count: activeUser.user.max_devices })
                : `${i18n.t('ps.secQuotaDevices')}: ${i18n.t('ps.quotaValueUnlimited')}`}
            </span>
          </span>

          {#if activeUser.state_summary}
            <span class="inline-flex items-center gap-1.5 text-[var(--ps-text-secondary)]">
              <Clock class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
              <span>
                {#if activeUser.state_summary.last_played_at}
                  {i18n.t('users.stateLastPlayed', {
                    time: formatRelativeTime(activeUser.state_summary.last_played_at)
                  })}
                {:else}
                  {i18n.t('users.stateNeverPlayed')}
                {/if}
              </span>
            </span>
          {/if}
        </div>

        <div class="flex flex-wrap items-center gap-1.5 text-xs">
          <span class="mr-1 inline-flex items-center gap-1.5 text-[var(--ps-text-secondary)]">
            <Server class="h-3.5 w-3.5 shrink-0 text-[var(--ps-text-tertiary)]" />
            <span>{i18n.t('adminUsers.authorizedSourcesCount', { count: permissions.length })}</span>
          </span>

          {#if permissions.length === 0}
            <span class="text-[11px] text-[var(--ps-text-tertiary)]">{i18n.t('common.none')}</span>
          {:else}
            {#each permissions as perm (perm.id)}
              <span
                class="inline-flex items-center gap-1 rounded-md border border-[var(--ps-border)] bg-[var(--ps-surface-subtle)] px-2 py-0.5 text-[11px] font-medium text-[var(--ps-text-primary)] {!perm.enabled
                  ? 'opacity-60'
                  : ''}"
              >
                <span>{upstreamName(perm.upstream_id)}</span>
                {#if !perm.enabled}
                  <span class="text-[var(--ps-text-tertiary)]">({i18n.t('common.off')})</span>
                {:else if !perm.can_playback}
                  <span class="text-[var(--ps-text-tertiary)]">({i18n.t('common.readOnly')})</span>
                {/if}
              </span>
            {/each}
          {/if}
        </div>
      </div>
    </section>

    <!-- Full-Width Shared Watch Archive -->
    <section aria-label={i18n.t('users.watchHistory')}>
      {#key activeUser.user.id}
        <WatchArchiveView
          mode="admin"
          userId={activeUser.user.id}
          includeFavoritesTab={true}
          compactLayout={false}
          showHeader={false}
          onSummaryChange={handleSummaryChange}
        />
      {/key}
    </section>
  {/if}
</div>

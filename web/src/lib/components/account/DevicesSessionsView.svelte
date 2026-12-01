<script lang="ts">
  import { onMount } from 'svelte';
  import { RefreshCw } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import AccountHeader from './AccountHeader.svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import DeviceList from './DeviceList.svelte';
  import MediaSkeleton from './MediaSkeleton.svelte';
  import SessionCard from './SessionCard.svelte';
  import UpstreamAccessList from './UpstreamAccessList.svelte';
  import { normalizeSession } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { normalizeAuthorizedUpstream } from '$lib/media';
  import { accountStore } from '$lib/stores/account.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import type { SessionView } from '$lib/types';

  let pendingTerminate = $state<SessionView | null>(null);

  onMount(() => {
    if (!accountStore.summary && !accountStore.loading) {
      void accountStore.ensureLoaded(auth.user?.id);
    }
  });

  const activeSessions = $derived(
    (accountStore.summary?.active_sessions ?? []).map((s) => normalizeSession(s))
  );

  const devices = $derived(accountStore.summary?.devices ?? []);

  const authorizedUpstreams = $derived(
    (accountStore.summary?.authorized_upstreams ?? []).map((u) => normalizeAuthorizedUpstream(u))
  );

  const activeSessionCountByDevice = $derived.by(() => {
    const counts: Record<string, number> = {};
    for (const sess of activeSessions) {
      if (!sess.device_id) continue;
      counts[sess.device_id] = (counts[sess.device_id] ?? 0) + 1;
    }
    return counts;
  });

  const isConfirmBusy = $derived(
    pendingTerminate !== null && accountStore.terminatingSessionId === pendingTerminate.id
  );

  async function handleConfirmTerminate() {
    if (!pendingTerminate) return;
    const target = pendingTerminate;
    await accountStore.terminateSession(target.id);
    pendingTerminate = null;
  }

  function handleCancelTerminate() {
    if (isConfirmBusy) return;
    pendingTerminate = null;
  }
</script>

<div>
  <AccountHeader
    title={i18n.t('ps.devicesTitle')}
    subtitle={i18n.t('ps.devicesSubtitle')}
  >
    {#snippet actions()}
      <button
        type="button"
        class="ps-btn-secondary ps-focus"
        disabled={accountStore.refreshing || accountStore.loading}
        onclick={() => accountStore.loadSummary(true)}
      >
        <RefreshCw class="h-3.5 w-3.5 {accountStore.refreshing ? 'animate-spin' : ''}" />
        <span>{i18n.t('common.refresh')}</span>
      </button>
    {/snippet}
  </AccountHeader>

  {#if accountStore.loading && !accountStore.summary}
    <MediaSkeleton variant="settings" count={5} />
  {:else if accountStore.error && !accountStore.summary}
    <div class="ps-settings-group">
      <StatePanel
        state="error"
        title={i18n.t('account.errorTitle')}
        description={accountStore.error}
        onRetry={() => accountStore.loadSummary(false)}
      />
    </div>
  {:else if accountStore.summary}
    <div class="space-y-8">
      <!-- 1. Active Playback Sessions -->
      <section aria-labelledby="ps-active-sessions-heading">
        <div class="mb-2.5 flex items-baseline justify-between gap-2 px-1">
          <div class="flex items-baseline gap-2">
            <h2
              id="ps-active-sessions-heading"
              class="text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
            >
              {i18n.t('ps.sectionActiveSessions')}
            </h2>
            <span class="tnum text-[12px] text-[var(--ps-text-tertiary)]">
              {activeSessions.length}
            </span>
          </div>
        </div>

        <div class="ps-settings-group">
          {#if activeSessions.length === 0}
            <StatePanel
              state="empty"
              compact
              title={i18n.t('account.noActiveSessionsTitle')}
              description={i18n.t('account.noActiveSessionsDesc')}
            />
          {:else}
            {#each activeSessions as sess (sess.id)}
              <SessionCard
                session={sess}
                terminating={accountStore.terminatingSessionId === sess.id}
                onRequestTerminate={(target) => (pendingTerminate = target)}
              />
            {/each}
          {/if}
        </div>
      </section>

      <!-- 2. Connected Devices -->
      <DeviceList
        {devices}
        maxDevices={accountStore.summary.user.max_devices}
        {activeSessionCountByDevice}
      />

      <!-- 3. Authorized Sources -->
      <section id="upstreams" class="scroll-mt-20" aria-labelledby="ps-upstreams-heading">
        <div class="mb-2.5 flex items-baseline justify-between gap-2 px-1">
          <div class="flex items-baseline gap-2">
            <h2
              id="ps-upstreams-heading"
              class="text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
            >
              {i18n.t('ps.sectionUpstreams')}
            </h2>
            <span class="tnum text-[12px] text-[var(--ps-text-tertiary)]">
              {authorizedUpstreams.length}
            </span>
          </div>
        </div>

        <UpstreamAccessList upstreams={authorizedUpstreams} />
      </section>
    </div>
  {/if}
</div>

<ConfirmDialog
  open={pendingTerminate !== null}
  title={i18n.t('ps.sessionTerminateConfirmTitle')}
  description={pendingTerminate
    ? i18n.t('ps.sessionTerminateConfirmDesc', {
        title: pendingTerminate.item_title || pendingTerminate.virtual_item_id,
        device: pendingTerminate.device_name || pendingTerminate.device_id
      })
    : ''}
  confirmLabel={i18n.t('ps.sessionTerminateConfirmAction')}
  cancelLabel={i18n.t('common.cancel')}
  destructive={true}
  busy={isConfirmBusy}
  onConfirm={handleConfirmTerminate}
  onCancel={handleCancelTerminate}
/>

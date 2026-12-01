<script lang="ts">
  import { onMount } from 'svelte';
  import {
    ArrowUpRight,
    History,
    KeyRound,
    Link2,
    Loader2,
    Pencil,
    Plus,
    RefreshCw,
    Trash2
  } from 'lucide-svelte';
  import Modal from '$lib/components/Modal.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import UserHistoryDrawer from '$lib/components/admin/UserHistoryDrawer.svelte';
  import { api } from '$lib/api';
  import { formatAuthMode, formatRelativeTime } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    AuthMode,
    UpstreamListItem,
    User,
    UserListItem,
    UserRole,
    UserStateSummary
  } from '$lib/types';

  let loading = $state(true);
  let refreshing = $state(false);
  let errorMsg = $state<string | null>(null);
  let userItems = $state<UserListItem[]>([]);
  let upstreams = $state<UpstreamListItem[]>([]);

  // Create / Edit User modal
  let userModalOpen = $state(false);
  let editingUser = $state<User | null>(null);
  let savingUser = $state(false);
  let userFormError = $state<string | null>(null);

  let formUsername = $state('');
  let formDisplayName = $state('');
  let formPassword = $state('');
  let formRole = $state<UserRole>('user');
  let formAuthMode = $state<AuthMode>('user_binding');
  let formEnabled = $state(true);
  let formMaxSessions = $state(2);
  let formMaxDevices = $state(5);

  // Permissions modal
  let permModalUserId = $state<string | null>(null);
  let permUpstreamId = $state('');
  let permAccountId = $state('');
  let permAccessMode = $state<AuthMode>('user_binding');
  let permCanPlayback = $state(true);
  let permEnabled = $state(true);
  let savingPerm = $state(false);
  let permError = $state<string | null>(null);

  // Revoke tokens inline confirm
  let revokingUserId = $state<string | null>(null);
  let unbindingOIDCUserId = $state<string | null>(null);
  let confirmUnbindOIDCUserId = $state<string | null>(null);

  // Watch history modal
  let historyModalUserId = $state<string | null>(null);

  const permUserItem = $derived(
    permModalUserId ? (userItems.find((u) => u.user.id === permModalUserId) ?? null) : null
  );
  const historyUserItem = $derived(
    historyModalUserId ? (userItems.find((u) => u.user.id === historyModalUserId) ?? null) : null
  );

  function handleUserSummaryUpdate(uid: string, summary: UserStateSummary) {
    const existing = userItems.find((row) => row.user.id === uid)?.state_summary;
    if (
      existing &&
      existing.history_count === summary.history_count &&
      existing.played_count === summary.played_count &&
      existing.resume_count === summary.resume_count &&
      existing.favorites_count === summary.favorites_count &&
      existing.last_played_at === summary.last_played_at
    ) {
      return;
    }
    userItems = userItems.map((row) =>
      row.user.id === uid ? { ...row, state_summary: summary } : row
    );
  }

  const selectedUpstreamAccounts = $derived.by(() => {
    const up = upstreams.find((u) => u.upstream.id === permUpstreamId);
    return up?.accounts ?? [];
  });

  function upstreamName(id: string): string {
    return upstreams.find((u) => u.upstream.id === id)?.upstream.name ?? id;
  }

  function accountLabel(upstreamId: string, accountId: string): string {
    const up = upstreams.find((u) => u.upstream.id === upstreamId);
    const acc = up?.accounts.find((a) => a.id === accountId);
    return acc?.label || acc?.upstream_username || accountId;
  }

  async function loadData(silent = false) {
    if (silent) {
      refreshing = true;
    } else {
      loading = true;
    }
    errorMsg = null;
    try {
      const [uRes, upRes] = await Promise.all([api.listUsers(), api.listUpstreams()]);
      userItems = uRes.items ?? [];
      upstreams = upRes.items ?? [];
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('users.errorFallback');
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  onMount(() => {
    void loadData(false);
  });

  function openCreateUser() {
    editingUser = null;
    formUsername = '';
    formDisplayName = '';
    formPassword = '';
    formRole = 'user';
    formAuthMode = 'user_binding';
    formEnabled = true;
    formMaxSessions = 2;
    formMaxDevices = 5;
    userFormError = null;
    userModalOpen = true;
  }

  function openEditUser(u: User) {
    editingUser = u;
    formUsername = u.username;
    formDisplayName = u.display_name || '';
    formPassword = '';
    formRole = u.role || 'user';
    formAuthMode = u.auth_mode || 'user_binding';
    formEnabled = u.enabled;
    formMaxSessions = u.max_concurrent_sessions ?? 2;
    formMaxDevices = u.max_devices ?? 5;
    userFormError = null;
    userModalOpen = true;
  }

  async function handleSaveUser(e: SubmitEvent) {
    e.preventDefault();
    userFormError = null;

    if (!editingUser && (!formUsername.trim() || formPassword.length < 8)) {
      userFormError = i18n.t('users.errCreateValidation');
      return;
    }

    savingUser = true;
    try {
      if (editingUser) {
        await api.updateUser(editingUser.id, {
          username: formUsername.trim(),
          display_name: formDisplayName.trim() || formUsername.trim(),
          password: formPassword.trim() ? formPassword : undefined,
          role: formRole,
          auth_mode: formAuthMode,
          enabled: formEnabled,
          max_concurrent_sessions: Number(formMaxSessions),
          max_devices: Number(formMaxDevices)
        });
        toast.success(i18n.t('users.toastUpdated', { username: formUsername.trim() }));
      } else {
        await api.createUser({
          username: formUsername.trim(),
          display_name: formDisplayName.trim() || formUsername.trim(),
          password: formPassword,
          role: formRole,
          auth_mode: formAuthMode,
          enabled: formEnabled,
          max_concurrent_sessions: Number(formMaxSessions),
          max_devices: Number(formMaxDevices)
        });
        toast.success(i18n.t('users.toastCreated', { username: formUsername.trim() }));
      }
      userModalOpen = false;
      await loadData(true);
    } catch (err) {
      userFormError = err instanceof Error ? err.message : i18n.t('users.errSave');
    } finally {
      savingUser = false;
    }
  }

  function openPermissions(userId: string) {
    permModalUserId = userId;
    permError = null;
    const firstUp = upstreams[0];
    permUpstreamId = firstUp?.upstream.id ?? '';
    permAccountId = firstUp?.accounts[0]?.id ?? '';
    permAccessMode = 'user_binding';
    permCanPlayback = true;
    permEnabled = true;
  }

  function handlePermUpstreamChange(nextId: string) {
    permUpstreamId = nextId;
    const up = upstreams.find((u) => u.upstream.id === nextId);
    permAccountId = up?.accounts[0]?.id ?? '';
  }

  async function handleBindPermission(e: SubmitEvent) {
    e.preventDefault();
    if (!permModalUserId || !permUpstreamId || !permAccountId) {
      permError = i18n.t('users.errSelectBinding');
      return;
    }
    savingPerm = true;
    permError = null;
    try {
      await api.putUserPermission(permModalUserId, {
        upstream_id: permUpstreamId,
        upstream_account_id: permAccountId,
        access_mode: permAccessMode,
        can_playback: permCanPlayback,
        enabled: permEnabled
      });
      toast.success(i18n.t('users.toastBindingSaved'));
      await loadData(true);
    } catch (err) {
      permError = err instanceof Error ? err.message : i18n.t('users.errBindingSave');
    } finally {
      savingPerm = false;
    }
  }

  async function handleRemovePermission(userId: string, upstreamId: string) {
    try {
      await api.deleteUserPermission(userId, upstreamId);
      toast.success(i18n.t('users.toastBindingRemoved'));
      await loadData(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('users.errBindingRemove'));
    }
  }

  async function handleRevokeTokens(u: User) {
    revokingUserId = u.id;
    try {
      const res = await api.revokeUserTokens(u.id);
      toast.success(
        res.revoked === 1
          ? i18n.t('users.toastTokensRevokedOne', { username: u.username })
          : i18n.t('users.toastTokensRevoked', { count: res.revoked, username: u.username })
      );
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('users.errRevokeTokens'));
    } finally {
      revokingUserId = null;
    }
  }

  async function handleAdminUnbindOIDC(u: User) {
    if (confirmUnbindOIDCUserId !== u.id) {
      confirmUnbindOIDCUserId = u.id;
      return;
    }
    unbindingOIDCUserId = u.id;
    try {
      const res = await api.adminUnbindUserOIDC(u.id);
      confirmUnbindOIDCUserId = null;
      toast.success(
        i18n.t('users.oidcToastUnbound', {
          username: u.username,
          revoked: res.revoked_tokens
        })
      );
      await loadData(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('users.oidcErrUnbind'));
    } finally {
      unbindingOIDCUserId = null;
    }
  }
</script>

<div class="space-y-5">
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div>
      <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
        {i18n.t('users.title')}
      </h2>
      <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
        {i18n.t('users.subtitle')}
      </p>
    </div>

    <div class="flex items-center gap-2">
      <button
        type="button"
        class="btn-secondary"
        disabled={loading || refreshing}
        onclick={() => loadData(true)}
      >
        <RefreshCw class="h-3.5 w-3.5 {refreshing ? 'animate-spin' : ''}" />
        <span>{i18n.t('common.refresh')}</span>
      </button>
      <button type="button" class="btn-primary" onclick={openCreateUser}>
        <Plus class="h-3.5 w-3.5" />
        <span>{i18n.t('users.newUser')}</span>
      </button>
    </div>
  </div>

  <div class="surface-card overflow-hidden">
    {#if loading && userItems.length === 0}
      <StatePanel
        state="loading"
        title={i18n.t('users.loadingTitle')}
        description={i18n.t('users.loadingDesc')}
      />
    {:else if errorMsg && userItems.length === 0}
      <StatePanel
        state="error"
        title={i18n.t('users.errorTitle')}
        description={errorMsg}
        onRetry={() => loadData(false)}
      />
    {:else if userItems.length === 0}
      <StatePanel
        state="empty"
        title={i18n.t('users.emptyTitle')}
        description={i18n.t('users.emptyDesc')}
      >
        {#snippet action()}
          <button type="button" class="btn-primary" onclick={openCreateUser}>
            <Plus class="h-3.5 w-3.5" />
            <span>{i18n.t('users.createUser')}</span>
          </button>
        {/snippet}
      </StatePanel>
    {:else}
      <div class="overflow-x-auto">
        <table class="w-full text-left text-xs">
          <thead class="border-b border-zinc-200/70 bg-zinc-50/70 text-[11px] font-medium text-zinc-500 dark:border-zinc-800 dark:bg-zinc-900/40 dark:text-zinc-400">
            <tr>
              <th class="px-4 py-2.5">{i18n.t('users.colUser')}</th>
              <th class="px-4 py-2.5">{i18n.t('users.colRoleMode')}</th>
              <th class="px-4 py-2.5">{i18n.t('users.colStatus')}</th>
              <th class="px-4 py-2.5">{i18n.t('users.colQuotas')}</th>
              <th class="px-4 py-2.5">{i18n.t('users.colState')}</th>
              <th class="px-4 py-2.5">{i18n.t('users.colBindings')}</th>
              <th class="px-4 py-2.5 text-right">{i18n.t('users.colActions')}</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-zinc-200/60 dark:divide-zinc-800/80">
            {#each userItems as row (row.user.id)}
              <tr class="hover:bg-zinc-50/70 dark:hover:bg-zinc-900/40">
                <td class="px-4 py-3">
                  <a
                    href="/admin/users/{encodeURIComponent(row.user.id)}"
                    class="group inline-flex max-w-full flex-col text-left"
                  >
                    <span class="inline-flex items-center gap-1 font-medium text-zinc-950 transition-colors group-hover:underline dark:text-zinc-50">
                      <span class="truncate">{row.user.display_name || row.user.username}</span>
                      <ArrowUpRight class="h-3 w-3 shrink-0 text-zinc-400 opacity-0 transition-opacity group-hover:opacity-100 dark:text-zinc-500" />
                    </span>
                    <span class="font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                      @{row.user.username}
                    </span>
                  </a>
                </td>
                <td class="px-4 py-3">
                  <div class="flex flex-wrap items-center gap-1.5">
                    <StatusBadge status={row.user.role} showDot={false} />
                    <span class="text-[11px] text-zinc-500 dark:text-zinc-400">
                      {formatAuthMode(row.user.auth_mode)}
                    </span>
                  </div>
                </td>
                <td class="px-4 py-3">
                  <div class="flex flex-wrap items-center gap-1.5">
                    <StatusBadge status={row.user.enabled ? 'enabled' : 'disabled'} />
                    {#if row.oidc_identity}
                      <span
                        class="inline-flex items-center gap-1 rounded-full border border-sky-500/25 bg-sky-500/10 px-2 py-0.5 text-[10px] font-medium text-sky-700 dark:text-sky-300"
                        title="{row.oidc_identity.issuer} · {row.oidc_identity.display_email || row.oidc_identity.preferred_username || row.oidc_identity.subject}"
                      >
                        {i18n.t('users.oidcLinked')}
                      </span>
                    {/if}
                  </div>
                </td>
                <td class="tnum px-4 py-3 font-mono text-[11px] text-zinc-700 dark:text-zinc-300">
                  <div>{i18n.t('users.quotaSessions', { count: row.user.max_concurrent_sessions })}</div>
                  <div class="text-zinc-500 dark:text-zinc-400">
                    {i18n.t('users.quotaDevices', { count: row.user.max_devices })}
                  </div>
                </td>
                <td class="tnum px-4 py-3 text-[11px] text-zinc-700 dark:text-zinc-300">
                  {#if row.state_summary}
                    <div>
                      {i18n.t('users.stateCounts', {
                        history: row.state_summary.history_count,
                        played: row.state_summary.played_count,
                        resume: row.state_summary.resume_count,
                        favorites: row.state_summary.favorites_count
                      })}
                    </div>
                    <div class="text-zinc-500 dark:text-zinc-400">
                      {#if row.state_summary.last_played_at}
                        {i18n.t('users.stateLastPlayed', {
                          time: formatRelativeTime(row.state_summary.last_played_at)
                        })}
                      {:else}
                        {i18n.t('users.stateNeverPlayed')}
                      {/if}
                    </div>
                  {:else}
                    <span class="text-zinc-400 dark:text-zinc-500">—</span>
                  {/if}
                </td>
                <td class="px-4 py-3">
                  {#if !row.permissions || row.permissions.length === 0}
                    <span class="text-[11px] text-zinc-400 dark:text-zinc-500">
                      {i18n.t('common.none')}
                    </span>
                  {:else}
                    <div class="flex flex-wrap gap-1.5">
                      {#each row.permissions as perm (perm.id)}
                        <span
                          class="inline-flex items-center gap-1 rounded-md border border-zinc-200/80 bg-zinc-50 px-2 py-0.5 text-[11px] text-zinc-700 dark:border-zinc-800 dark:bg-zinc-900 dark:text-zinc-300"
                        >
                          <span>{upstreamName(perm.upstream_id)}</span>
                          {#if !perm.enabled}
                            <span class="text-zinc-400">({i18n.t('common.off')})</span>
                          {/if}
                        </span>
                      {/each}
                    </div>
                  {/if}
                </td>
                <td class="px-4 py-3 text-right">
                  <div class="inline-flex flex-wrap items-center justify-end gap-1">
                    <button
                      type="button"
                      class="btn-secondary px-2 py-1 text-xs"
                      onclick={() => (historyModalUserId = row.user.id)}
                    >
                      <History class="h-3.5 w-3.5" />
                      <span>{i18n.t('users.watchHistory')}</span>
                    </button>
                    <a
                      href="/admin/users/{encodeURIComponent(row.user.id)}"
                      class="btn-ghost px-2 py-1 text-xs"
                    >
                      <ArrowUpRight class="h-3.5 w-3.5" />
                      <span>{i18n.t('adminUsers.openDetail')}</span>
                    </a>
                    <button
                      type="button"
                      class="btn-secondary px-2 py-1 text-xs"
                      onclick={() => openPermissions(row.user.id)}
                    >
                      <Link2 class="h-3.5 w-3.5" />
                      <span>{i18n.t('users.bindings')}</span>
                    </button>
                    <button
                      type="button"
                      class="btn-ghost px-2 py-1 text-xs"
                      onclick={() => openEditUser(row.user)}
                    >
                      <Pencil class="h-3.5 w-3.5" />
                      <span>{i18n.t('common.edit')}</span>
                    </button>
                    {#if row.oidc_identity}
                      <button
                        type="button"
                        class="btn-secondary px-2 py-1 text-xs"
                        disabled={unbindingOIDCUserId === row.user.id}
                        onclick={() => handleAdminUnbindOIDC(row.user)}
                      >
                        <span>
                          {confirmUnbindOIDCUserId === row.user.id
                            ? i18n.t('users.oidcUnbindConfirm')
                            : i18n.t('users.oidcUnbindBtn')}
                        </span>
                      </button>
                    {/if}
                    <button
                      type="button"
                      class="btn-danger px-2 py-1 text-xs"
                      disabled={revokingUserId === row.user.id}
                      onclick={() => handleRevokeTokens(row.user)}
                      title={i18n.t('users.revokeTitle')}
                    >
                      <KeyRound class="h-3.5 w-3.5" />
                      <span>
                        {revokingUserId === row.user.id
                          ? i18n.t('users.revoking')
                          : i18n.t('users.revokeTokens')}
                      </span>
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

<!-- Create / Edit User Modal -->
<Modal
  open={userModalOpen}
  title={editingUser
    ? i18n.t('users.editModalTitle', { username: editingUser.username })
    : i18n.t('users.createModalTitle')}
  subtitle={editingUser ? i18n.t('users.editModalSubtitle') : i18n.t('users.createModalSubtitle')}
  onClose={() => (userModalOpen = false)}
>
  <form id="user-form" onsubmit={handleSaveUser} class="space-y-3.5">
    {#if userFormError}
      <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300">
        {userFormError}
      </div>
    {/if}

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-username">
          {i18n.t('users.username')}
        </label>
        <input
          id="u-username"
          class="input-field"
          bind:value={formUsername}
          disabled={editingUser !== null}
          required
        />
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-display">
          {i18n.t('users.displayName')}
        </label>
        <input id="u-display" class="input-field" bind:value={formDisplayName} />
      </div>
    </div>

    <div>
      <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-pass">
        {i18n.t('users.password')} {editingUser ? i18n.t('users.passwordKeep') : i18n.t('users.passwordMin')}
      </label>
      <input
        id="u-pass"
        type="password"
        class="input-field"
        bind:value={formPassword}
        autocomplete="new-password"
        required={!editingUser}
      />
    </div>

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-role">
          {i18n.t('users.role')}
        </label>
        <select id="u-role" class="input-field" bind:value={formRole}>
          <option value="user">{i18n.t('users.roleUser')}</option>
          <option value="admin">{i18n.t('users.roleAdmin')}</option>
        </select>
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-authmode">
          {i18n.t('users.defaultAuthMode')}
        </label>
        <select id="u-authmode" class="input-field" bind:value={formAuthMode}>
          <option value="personal">{i18n.t('authMode.personal')}</option>
          <option value="user_binding">{i18n.t('authMode.user_binding')}</option>
          <option value="authorized_shared">{i18n.t('authMode.authorized_shared')}</option>
        </select>
      </div>
    </div>

    <div class="grid grid-cols-2 gap-3">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-max-sess">
          {i18n.t('users.maxSessions')}
        </label>
        <input
          id="u-max-sess"
          type="number"
          min="0"
          class="input-field tnum"
          bind:value={formMaxSessions}
        />
      </div>
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="u-max-dev">
          {i18n.t('users.maxDevices')}
        </label>
        <input
          id="u-max-dev"
          type="number"
          min="0"
          class="input-field tnum"
          bind:value={formMaxDevices}
        />
      </div>
    </div>

    <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
      <input type="checkbox" bind:checked={formEnabled} class="rounded border-zinc-300" />
      <span>{i18n.t('users.accountEnabled')}</span>
    </label>
  </form>

  {#snippet footer()}
    <button type="button" class="btn-secondary" onclick={() => (userModalOpen = false)}>
      {i18n.t('common.cancel')}
    </button>
    <button type="submit" form="user-form" class="btn-primary" disabled={savingUser}>
      {#if savingUser}
        <Loader2 class="h-3.5 w-3.5 animate-spin" />
      {/if}
      <span>{editingUser ? i18n.t('common.saveChanges') : i18n.t('users.createUser')}</span>
    </button>
  {/snippet}
</Modal>

<!-- User Upstream Permissions Modal -->
<Modal
  open={permUserItem !== null}
  title={permUserItem
    ? i18n.t('users.permModalTitle', { username: permUserItem.user.username })
    : i18n.t('users.permModalTitleFallback')}
  subtitle={i18n.t('users.permModalSubtitle')}
  maxWidth="max-w-xl"
  onClose={() => (permModalUserId = null)}
>
  {#if permUserItem}
    <div class="space-y-4">
      <!-- Current Bindings -->
      <div>
        <p class="mb-2 text-xs font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
          {i18n.t('users.currentBindings')}
        </p>
        {#if !permUserItem.permissions || permUserItem.permissions.length === 0}
          <div class="rounded-xl border border-dashed border-zinc-300 p-4 text-center text-xs text-zinc-500 dark:border-zinc-800 dark:text-zinc-400">
            {i18n.t('users.noBindings')}
          </div>
        {:else}
          <div class="divide-y divide-zinc-200/70 rounded-xl border border-zinc-200/80 dark:divide-zinc-800 dark:border-zinc-800">
            {#each permUserItem.permissions as perm (perm.id)}
              <div class="flex items-center justify-between gap-3 px-3.5 py-2.5 text-xs">
                <div class="min-w-0">
                  <div class="flex flex-wrap items-center gap-1.5">
                    <span class="font-medium text-zinc-900 dark:text-zinc-100">
                      {upstreamName(perm.upstream_id)}
                    </span>
                    <StatusBadge status={perm.enabled ? 'enabled' : 'disabled'} showDot={false} />
                  </div>
                  <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                    {i18n.t('users.bindingMeta', {
                      account: accountLabel(perm.upstream_id, perm.upstream_account_id),
                      mode: formatAuthMode(perm.access_mode),
                      playback: perm.can_playback ? i18n.t('common.allowed') : i18n.t('common.blocked')
                    })}
                  </p>
                </div>
                <button
                  type="button"
                  class="btn-danger px-2 py-1"
                  onclick={() => handleRemovePermission(permUserItem.user.id, perm.upstream_id)}
                  title={i18n.t('users.removeBindingTitle')}
                >
                  <Trash2 class="h-3.5 w-3.5" />
                </button>
              </div>
            {/each}
          </div>
        {/if}
      </div>

      <!-- Add / Update Binding Form -->
      <form onsubmit={handleBindPermission} class="surface-card space-y-3 p-4">
        <p class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
          {i18n.t('users.addOrUpdateBinding')}
        </p>

        {#if permError}
          <div class="rounded-lg border border-rose-500/25 bg-rose-500/8 px-3 py-2 text-xs break-words text-rose-700 dark:text-rose-300">
            {permError}
          </div>
        {/if}

        {#if upstreams.length === 0}
          <p class="text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('users.noUpstreamsForBinding')}
          </p>
        {:else}
          <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="p-up">
                {i18n.t('users.upstreamServer')}
              </label>
              <select
                id="p-up"
                class="input-field"
                value={permUpstreamId}
                onchange={(e) => handlePermUpstreamChange(e.currentTarget.value)}
              >
                {#each upstreams as up (up.upstream.id)}
                  <option value={up.upstream.id}>{up.upstream.name}</option>
                {/each}
              </select>
            </div>

            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="p-acc">
                {i18n.t('users.upstreamAccount')}
              </label>
              <select id="p-acc" class="input-field" bind:value={permAccountId}>
                {#if selectedUpstreamAccounts.length === 0}
                  <option value="">{i18n.t('users.noAccountsOnUpstream')}</option>
                {:else}
                  {#each selectedUpstreamAccounts as acc (acc.id)}
                    <option value={acc.id}>
                      {acc.label || acc.upstream_username} ({acc.upstream_username || i18n.t('common.token')})
                    </option>
                  {/each}
                {/if}
              </select>
            </div>
          </div>

          <div class="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="p-mode">
                {i18n.t('users.accessMode')}
              </label>
              <select id="p-mode" class="input-field" bind:value={permAccessMode}>
                <option value="personal">{i18n.t('authMode.personal')}</option>
                <option value="user_binding">{i18n.t('authMode.user_binding')}</option>
                <option value="authorized_shared">{i18n.t('authMode.authorized_shared')}</option>
              </select>
            </div>
            <div class="flex items-end pb-1">
              <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
                <input type="checkbox" bind:checked={permCanPlayback} class="rounded border-zinc-300" />
                <span>{i18n.t('users.allowPlayback')}</span>
              </label>
            </div>
            <div class="flex items-end pb-1">
              <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
                <input type="checkbox" bind:checked={permEnabled} class="rounded border-zinc-300" />
                <span>{i18n.t('common.enabled')}</span>
              </label>
            </div>
          </div>

          <div class="flex justify-end pt-1">
            <button
              type="submit"
              class="btn-primary"
              disabled={savingPerm || !permUpstreamId || !permAccountId}
            >
              {#if savingPerm}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
              {/if}
              <span>{i18n.t('users.saveBinding')}</span>
            </button>
          </div>
        {/if}
      </form>
    </div>
  {/if}
</Modal>

<!-- Watch History & Favorites Drawer -->
<UserHistoryDrawer
  open={historyUserItem !== null}
  userItem={historyUserItem}
  onClose={() => (historyModalUserId = null)}
  onSummaryChange={handleUserSummaryUpdate}
/>

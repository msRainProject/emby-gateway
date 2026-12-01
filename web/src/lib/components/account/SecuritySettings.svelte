<script lang="ts">
  import { onMount } from 'svelte';
  import { ChevronRight, LogOut } from 'lucide-svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import AccountHeader from './AccountHeader.svelte';
  import IdentityBinding from './IdentityBinding.svelte';
  import MediaSkeleton from './MediaSkeleton.svelte';
  import PasswordDialog from './PasswordDialog.svelte';
  import { formatAuthMode, formatDateTime, formatQuotaScope } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { accountStore } from '$lib/stores/account.svelte';
  import { auth } from '$lib/stores/auth.svelte';

  let signingOut = $state(false);

  onMount(() => {
    void (async () => {
      if (!accountStore.summary && !accountStore.loading) {
        await accountStore.ensureLoaded(auth.user?.id);
      }
      await accountStore.processOIDCBindCallback();
    })();
  });

  const summary = $derived(accountStore.summary);
  const user = $derived(summary?.user ?? null);
  const activeSessionCount = $derived(summary?.active_sessions?.length ?? 0);
  const deviceCount = $derived(summary?.devices?.length ?? 0);
  const showSSOSection = $derived(accountStore.oidcEnabled || accountStore.oidcIdentity !== null);

  async function handleSignOut() {
    if (signingOut) return;
    signingOut = true;
    try {
      await auth.logout();
    } finally {
      signingOut = false;
    }
  }
</script>

<div class="mx-auto w-full max-w-[760px]">
  <AccountHeader
    title={i18n.t('ps.securityTitle')}
    subtitle={i18n.t('ps.securitySubtitle')}
  />

  {#if accountStore.loading && !summary}
    <MediaSkeleton variant="settings" count={5} />
  {:else if accountStore.error && !summary}
    <div class="ps-settings-group">
      <StatePanel
        state="error"
        title={i18n.t('account.errorTitle')}
        description={accountStore.error}
        onRetry={() => accountStore.loadSummary(false)}
      />
    </div>
  {:else if user}
    <div class="space-y-8">
      <!-- 1. Account Information -->
      <section aria-labelledby="ps-sec-profile-heading">
        <h2
          id="ps-sec-profile-heading"
          class="mb-2.5 px-1 text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
        >
          {i18n.t('ps.secSectionProfile')}
        </h2>

        <dl class="ps-settings-group">
          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secFieldDisplayName')}
            </dt>
            <dd class="min-w-0 truncate text-[13px] font-medium text-[var(--ps-text-primary)]">
              {user.display_name || user.username}
            </dd>
          </div>

          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secFieldUsername')}
            </dt>
            <dd class="min-w-0 truncate font-mono text-[13px] text-[var(--ps-text-primary)]">
              @{user.username}
            </dd>
          </div>

          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secFieldRole')}
            </dt>
            <dd class="text-[13px] font-medium text-[var(--ps-text-primary)]">
              {user.role === 'admin' ? i18n.t('status.admin') : i18n.t('status.user')}
            </dd>
          </div>

          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secFieldStatus')}
            </dt>
            <dd
              class="inline-flex items-center gap-1.5 text-[13px] font-medium {user.enabled
                ? 'text-emerald-600 dark:text-emerald-400'
                : 'text-rose-600 dark:text-rose-400'}"
            >
              <span
                class="h-1.5 w-1.5 rounded-full {user.enabled
                  ? 'bg-emerald-500 dark:bg-emerald-400'
                  : 'bg-rose-500 dark:bg-rose-400'}"
              ></span>
              <span>
                {user.enabled ? i18n.t('status.accountActive') : i18n.t('status.disabled')}
              </span>
            </dd>
          </div>

          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secFieldAuthMode')}
            </dt>
            <dd class="text-[13px] font-medium text-[var(--ps-text-primary)]">
              {formatAuthMode(user.auth_mode)}
            </dd>
          </div>

          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secFieldExpires')}
            </dt>
            <dd class="tnum text-[13px] font-medium text-[var(--ps-text-primary)]">
              {user.expires_at ? formatDateTime(user.expires_at) : i18n.t('ps.secNeverExpires')}
            </dd>
          </div>
        </dl>
      </section>

      <!-- 2. Identity SSO -->
      {#if showSSOSection}
        <section aria-labelledby="ps-sec-sso-heading">
          <h2
            id="ps-sec-sso-heading"
            class="mb-2.5 px-1 text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
          >
            {i18n.t('ps.secSectionSSO')}
          </h2>
          <IdentityBinding />
        </section>
      {/if}

      <!-- 3. Emby Client Password -->
      <section aria-labelledby="ps-sec-password-heading">
        <h2
          id="ps-sec-password-heading"
          class="mb-2.5 px-1 text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
        >
          {i18n.t('ps.secSectionPassword')}
        </h2>
        <PasswordDialog role={user.role} />
      </section>

      <!-- 4. Sign-in & Playback Sessions -->
      <section aria-labelledby="ps-sec-sessions-heading">
        <h2
          id="ps-sec-sessions-heading"
          class="mb-2.5 px-1 text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
        >
          {i18n.t('ps.secSectionSessions')}
        </h2>

        <div class="ps-settings-group">
          <div
            class="ps-settings-row flex flex-col gap-3 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:px-5"
          >
            <div class="min-w-0 flex-1">
              <p class="text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
                {i18n.t('ps.secSessionsRowTitle')}
              </p>
              <p class="tnum mt-0.5 text-[12px] text-[var(--ps-text-secondary)]">
                {i18n.t('ps.secSessionsRowDesc', { count: activeSessionCount })}
              </p>
            </div>
            <div class="flex shrink-0 items-center justify-end">
              <a href="/account/devices" class="ps-btn-secondary ps-focus">
                <span>{i18n.t('ps.viewSessions')}</span>
                <ChevronRight class="h-3.5 w-3.5 text-[var(--ps-text-tertiary)]" />
              </a>
            </div>
          </div>

          <div
            class="ps-settings-row flex flex-col gap-3 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:px-5"
          >
            <div class="min-w-0 flex-1">
              <p class="text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
                {i18n.t('ps.secSignOutRowTitle')}
              </p>
              <p class="mt-0.5 text-[12px] text-[var(--ps-text-secondary)]">
                {i18n.t('ps.secSignOutRowDesc')}
              </p>
            </div>
            <div class="flex shrink-0 items-center justify-end">
              <button
                type="button"
                class="ps-btn-secondary ps-focus"
                disabled={signingOut}
                onclick={handleSignOut}
              >
                <LogOut class="h-3.5 w-3.5" />
                <span>{i18n.t('nav.signOut')}</span>
              </button>
            </div>
          </div>
        </div>
      </section>

      <!-- 5. Device Access & Quotas -->
      <section aria-labelledby="ps-sec-access-heading">
        <h2
          id="ps-sec-access-heading"
          class="mb-2.5 px-1 text-[12px] font-medium uppercase tracking-[0.04em] text-[var(--ps-text-secondary)]"
        >
          {i18n.t('ps.secSectionAccess')}
        </h2>

        <dl class="ps-settings-group">
          <div class="ps-settings-row flex items-center justify-between gap-4 px-4 py-3.5 sm:px-5">
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secQuotaSessions')}
            </dt>
            <dd class="tnum text-[13px] font-medium text-[var(--ps-text-primary)]">
              {user.max_concurrent_sessions > 0
                ? i18n.t('ps.quotaSessionsCount', { count: user.max_concurrent_sessions })
                : i18n.t('ps.quotaValueUnlimited')}
            </dd>
          </div>

          <div
            class="ps-settings-row flex flex-wrap items-center justify-between gap-3 px-4 py-3.5 sm:px-5"
          >
            <dt class="text-[13px] text-[var(--ps-text-secondary)]">
              {i18n.t('ps.secQuotaDevices')}
            </dt>
            <dd class="flex items-center gap-3">
              <span class="tnum text-[13px] font-medium text-[var(--ps-text-primary)]">
                {user.max_devices > 0
                  ? i18n.t('ps.quotaDevicesCount', { used: deviceCount, max: user.max_devices })
                  : i18n.t('ps.quotaValueUnlimited')}
              </span>
              <a href="/account/devices" class="ps-btn-ghost ps-focus text-[12px]">
                <span>{i18n.t('ps.manageDevices')}</span>
                <ChevronRight class="h-3.5 w-3.5" />
              </a>
            </dd>
          </div>
        </dl>

        <p class="tnum mt-2 px-1 text-[12px] text-[var(--ps-text-tertiary)]">
          {i18n.t('ps.secQuotaScopeNote', { scope: formatQuotaScope('local_tracked') })}
        </p>
      </section>
    </div>
  {/if}
</div>

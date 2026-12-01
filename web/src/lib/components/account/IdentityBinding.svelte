<script lang="ts">
  import { ChevronDown, KeyRound, Link2, Loader2, Unlink } from 'lucide-svelte';
  import ConfirmDialog from './ConfirmDialog.svelte';
  import { api, ApiError } from '$lib/api';
  import { formatDateTime, formatRelativeTime } from '$lib/format';
  import { i18n } from '$lib/i18n/index.svelte';
  import { createClientPKCE, oidcErrorMessage, saveBindVerifier } from '$lib/oidc';
  import { accountStore } from '$lib/stores/account.svelte';
  import { toast } from '$lib/stores/toast.svelte';

  let bindOpen = $state(false);
  let bindPassword = $state('');
  let bindStarting = $state(false);
  let localError = $state<string | null>(null);
  let detailsOpen = $state(false);
  let confirmUnbindOpen = $state(false);
  let unbinding = $state(false);

  const oidcEnabled = $derived(accountStore.oidcEnabled);
  const providerName = $derived(accountStore.oidcProviderName || 'Identity');
  const identity = $derived(accountStore.oidcIdentity);
  const visible = $derived(oidcEnabled || identity !== null);
  const activeError = $derived(localError || accountStore.oidcBindError);

  function shortSubject(sub: string): string {
    if (sub.length <= 16) return sub;
    return `${sub.slice(0, 8)}…${sub.slice(-6)}`;
  }

  const accountPrimaryLabel = $derived.by(() => {
    if (!identity) return '';
    return (
      identity.display_name ||
      identity.preferred_username ||
      identity.display_email ||
      shortSubject(identity.subject)
    );
  });

  const accountSecondaryEmail = $derived.by(() => {
    if (!identity?.display_email) return '';
    if (identity.display_email === accountPrimaryLabel) return '';
    return identity.display_email;
  });

  function openBindForm() {
    localError = null;
    accountStore.oidcBindError = null;
    bindPassword = '';
    bindOpen = true;
  }

  function closeBindForm() {
    if (bindStarting) return;
    bindOpen = false;
    bindPassword = '';
    localError = null;
  }

  async function handleStartBind(e: SubmitEvent) {
    e.preventDefault();
    if (bindStarting) return;
    localError = null;
    accountStore.oidcBindError = null;

    if (!bindPassword) {
      localError = i18n.t('oidc.err.invalidPassword');
      return;
    }

    bindStarting = true;
    try {
      const { verifier, challenge } = await createClientPKCE();
      const res = await api.startAccountOIDCBind({
        current_password: bindPassword,
        client_challenge: challenge,
        return_to: '/account/security'
      });
      saveBindVerifier(verifier);
      window.location.assign(res.authorize_url);
    } catch (err) {
      bindStarting = false;
      if (err instanceof ApiError) {
        localError = oidcErrorMessage(err.code, err.message);
      } else {
        localError = err instanceof Error ? err.message : i18n.t('account.oidcErrBind');
      }
    }
  }

  async function handleConfirmUnbind() {
    if (!identity || unbinding) return;
    unbinding = true;
    localError = null;
    accountStore.oidcBindError = null;
    try {
      await api.deleteAccountOIDC(identity.id);
      accountStore.updateOIDCIdentity(null);
      confirmUnbindOpen = false;
      detailsOpen = false;
      toast.success(i18n.t('account.oidcToastUnbound', { provider: providerName }));
    } catch (err) {
      localError = err instanceof Error ? err.message : i18n.t('account.oidcErrUnbind');
      toast.error(localError);
    } finally {
      unbinding = false;
    }
  }
</script>

{#if visible}
  <div class="ps-settings-group">
    <!-- Primary Provider Row -->
    <div
      class="ps-settings-row flex flex-col gap-3 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:px-5"
    >
      <div class="flex min-w-0 flex-1 items-start gap-3.5">
        <div
          class="flex h-9 w-9 shrink-0 items-center justify-center rounded-[10px] bg-[var(--ps-surface-subtle)] text-[var(--ps-text-secondary)]"
          aria-hidden="true"
        >
          <KeyRound class="h-4 w-4" />
        </div>

        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center gap-x-2.5 gap-y-0.5">
            <p class="truncate text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
              {providerName}
            </p>
            <span
              class="inline-flex items-center gap-1.5 text-[12px] font-medium whitespace-nowrap {identity
                ? 'text-emerald-600 dark:text-emerald-400'
                : 'text-[var(--ps-text-tertiary)]'}"
            >
              <span
                class="h-1.5 w-1.5 rounded-full {identity
                  ? 'bg-emerald-500 dark:bg-emerald-400'
                  : 'bg-zinc-400 dark:bg-zinc-500'}"
              ></span>
              <span>
                {identity
                  ? i18n.t('account.oidcLinkedBadge')
                  : i18n.t('account.oidcUnlinkedBadge')}
              </span>
            </span>
          </div>

          {#if identity}
            <p class="mt-0.5 truncate text-[13px] text-[var(--ps-text-secondary)]">
              <span>{accountPrimaryLabel}</span>
              {#if accountSecondaryEmail}
                <span aria-hidden="true" class="mx-1.5 text-[var(--ps-text-tertiary)]">·</span>
                <span class="font-mono text-[12px] text-[var(--ps-text-tertiary)]">
                  {accountSecondaryEmail}
                </span>
              {/if}
            </p>
          {:else}
            <p class="mt-0.5 text-[12px] leading-relaxed text-[var(--ps-text-secondary)]">
              {i18n.t('account.oidcSubtitle', { provider: providerName })}
            </p>
          {/if}
        </div>
      </div>

      <div class="flex shrink-0 items-center justify-end pl-[50px] sm:pl-0">
        {#if identity}
          <button
            type="button"
            class="btn-danger ps-focus"
            disabled={unbinding || accountStore.oidcCompleting}
            onclick={() => (confirmUnbindOpen = true)}
          >
            <Unlink class="h-3.5 w-3.5" />
            <span>{i18n.t('account.oidcUnbindBtn')}</span>
          </button>
        {:else if oidcEnabled && !bindOpen}
          <button
            type="button"
            class="ps-btn-secondary ps-focus"
            disabled={accountStore.oidcCompleting}
            onclick={openBindForm}
          >
            <Link2 class="h-3.5 w-3.5" />
            <span>{i18n.t('account.oidcBindBtn', { provider: providerName })}</span>
          </button>
        {/if}
      </div>
    </div>

    <!-- Completing Callback Banner -->
    {#if accountStore.oidcCompleting}
      <div
        class="ps-settings-row flex items-center gap-2.5 bg-[var(--ps-surface-subtle)]/50 px-4 py-3 text-[12px] text-[var(--ps-text-secondary)] sm:px-5"
      >
        <Loader2 class="h-3.5 w-3.5 shrink-0 animate-spin" />
        <span>{i18n.t('account.oidcCompletingBind', { provider: providerName })}</span>
      </div>
    {/if}

    <!-- Error Notice -->
    {#if activeError}
      <div
        role="alert"
        class="ps-settings-row bg-rose-500/[0.06] px-4 py-3 text-[12px] break-words text-rose-700 sm:px-5 dark:bg-rose-500/[0.09] dark:text-rose-300"
      >
        {activeError}
      </div>
    {/if}

    <!-- Disabled-by-Admin Preservation Notice -->
    {#if !oidcEnabled && identity}
      <div
        class="ps-settings-row bg-amber-500/[0.06] px-4 py-3 text-[12px] leading-relaxed text-amber-800 sm:px-5 dark:bg-amber-500/[0.09] dark:text-amber-300"
      >
        {i18n.t('account.oidcDisabledNotice')}
      </div>
    {/if}

    <!-- Inline Step-Up Password Confirmation for Binding -->
    {#if !identity && oidcEnabled && bindOpen}
      <form
        onsubmit={handleStartBind}
        class="ps-settings-row space-y-3.5 bg-[var(--ps-surface-subtle)]/40 px-4 py-4 sm:px-5"
      >
        <div>
          <p class="text-[13px] font-medium text-[var(--ps-text-primary)]">
            {i18n.t('account.oidcBindConfirmTitle', { provider: providerName })}
          </p>
          <p class="mt-0.5 text-[12px] leading-relaxed text-[var(--ps-text-secondary)]">
            {i18n.t('account.oidcBindConfirmDesc', { provider: providerName })}
          </p>
        </div>

        <div>
          <input
            type="password"
            class="ps-input"
            bind:value={bindPassword}
            autocomplete="current-password"
            placeholder={i18n.t('account.oidcCurrentPasswordPlaceholder')}
            aria-label={i18n.t('account.oidcCurrentPasswordPlaceholder')}
            disabled={bindStarting}
            required
          />
        </div>

        <div class="flex flex-wrap items-center justify-end gap-2">
          <button
            type="button"
            class="ps-btn-secondary ps-focus"
            disabled={bindStarting}
            onclick={closeBindForm}
          >
            {i18n.t('common.cancel')}
          </button>
          <button
            type="submit"
            class="ps-btn-primary ps-focus"
            disabled={bindStarting || !bindPassword}
          >
            {#if bindStarting}
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
              <span>{i18n.t('account.oidcBinding')}</span>
            {:else}
              <Link2 class="h-3.5 w-3.5" />
              <span>{i18n.t('account.oidcContinueBind', { provider: providerName })}</span>
            {/if}
          </button>
        </div>
      </form>
    {/if}

    <!-- Collapsible Technical Details (collapsed by default) -->
    {#if identity}
      <div class="ps-settings-row">
        <button
          type="button"
          class="ps-focus flex w-full items-center justify-between gap-3 px-4 py-3 text-left text-[12px] font-medium text-[var(--ps-text-secondary)] transition-colors hover:bg-[var(--ps-surface-subtle)]/60 hover:text-[var(--ps-text-primary)] sm:px-5"
          aria-expanded={detailsOpen}
          aria-controls="ps-oidc-technical-details"
          onclick={() => (detailsOpen = !detailsOpen)}
        >
          <span>{i18n.t('ps.secSSOTechnicalDetails')}</span>
          <ChevronDown
            class="h-4 w-4 shrink-0 text-[var(--ps-text-tertiary)] transition-transform duration-150 {detailsOpen
              ? 'rotate-180'
              : ''}"
          />
        </button>

        {#if detailsOpen}
          <dl
            id="ps-oidc-technical-details"
            class="grid grid-cols-1 gap-x-6 gap-y-3 border-t border-[var(--ps-border)] bg-[var(--ps-surface-subtle)]/35 px-4 py-3.5 text-[12px] sm:grid-cols-2 sm:px-5"
          >
            <div class="min-w-0">
              <dt class="text-[11px] text-[var(--ps-text-tertiary)]">
                {i18n.t('ps.secSSOFieldIssuer')}
              </dt>
              <dd
                class="mt-0.5 break-all font-mono text-[12px] text-[var(--ps-text-secondary)]"
              >
                {identity.issuer}
              </dd>
            </div>

            <div class="min-w-0">
              <dt class="text-[11px] text-[var(--ps-text-tertiary)]">
                {i18n.t('ps.secSSOFieldSubject')}
              </dt>
              <dd
                class="mt-0.5 break-all font-mono text-[12px] text-[var(--ps-text-secondary)]"
                title={identity.subject}
              >
                {identity.subject}
              </dd>
            </div>

            <div class="min-w-0">
              <dt class="text-[11px] text-[var(--ps-text-tertiary)]">
                {i18n.t('ps.secSSOFieldLinkedAt')}
              </dt>
              <dd
                class="tnum mt-0.5 text-[var(--ps-text-secondary)]"
                title={formatDateTime(identity.created_at)}
              >
                {formatDateTime(identity.created_at)}
                <span class="ml-1 text-[11px] text-[var(--ps-text-tertiary)]">
                  ({formatRelativeTime(identity.created_at)})
                </span>
              </dd>
            </div>

            <div class="min-w-0">
              <dt class="text-[11px] text-[var(--ps-text-tertiary)]">
                {i18n.t('ps.secSSOFieldLastUsed')}
              </dt>
              <dd
                class="tnum mt-0.5 text-[var(--ps-text-secondary)]"
                title={identity.last_used_at ? formatDateTime(identity.last_used_at) : ''}
              >
                {#if identity.last_used_at}
                  {formatDateTime(identity.last_used_at)}
                  <span class="ml-1 text-[11px] text-[var(--ps-text-tertiary)]">
                    ({formatRelativeTime(identity.last_used_at)})
                  </span>
                {:else}
                  {i18n.t('time.never')}
                {/if}
              </dd>
            </div>
          </dl>
        {/if}
      </div>
    {/if}
  </div>

  <ConfirmDialog
    open={confirmUnbindOpen}
    title={i18n.t('ps.secSSOUnbindTitle', { provider: providerName })}
    description={i18n.t('ps.secSSOUnbindDesc', { provider: providerName })}
    confirmLabel={unbinding ? i18n.t('account.oidcUnbinding') : i18n.t('account.oidcUnbindBtn')}
    cancelLabel={i18n.t('common.cancel')}
    destructive={true}
    busy={unbinding}
    onConfirm={handleConfirmUnbind}
    onCancel={() => {
      if (!unbinding) confirmUnbindOpen = false;
    }}
  />
{/if}

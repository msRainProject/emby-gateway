<script lang="ts">
  import { Loader2, Lock } from 'lucide-svelte';
  import { api, setStoredAuth } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type { UserRole } from '$lib/types';

  let {
    role = 'user'
  }: {
    role?: UserRole;
  } = $props();

  let expanded = $state(false);
  let currentPassword = $state('');
  let newPassword = $state('');
  let confirmPassword = $state('');
  let submitting = $state(false);
  let errorMsg = $state<string | null>(null);

  const minLen = $derived(role === 'admin' ? 10 : 8);

  function openForm() {
    errorMsg = null;
    currentPassword = '';
    newPassword = '';
    confirmPassword = '';
    expanded = true;
  }

  function collapseForm() {
    if (submitting) return;
    expanded = false;
    errorMsg = null;
    currentPassword = '';
    newPassword = '';
    confirmPassword = '';
  }

  async function handleSubmit(e: SubmitEvent) {
    e.preventDefault();
    if (submitting) return;
    errorMsg = null;

    if (newPassword.length < minLen) {
      errorMsg = i18n.t('account.passwordErrTooShort', { min: minLen });
      return;
    }

    if (newPassword !== confirmPassword) {
      errorMsg = i18n.t('account.passwordErrMismatch');
      return;
    }

    submitting = true;
    try {
      const res = await api.changeAccountPassword(currentPassword, newPassword);
      setStoredAuth(res.token, res.csrf_token);
      toast.success(i18n.t('account.passwordToastUpdated', { revoked: res.revoked_tokens }));
      currentPassword = '';
      newPassword = '';
      confirmPassword = '';
      errorMsg = null;
      expanded = false;
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('account.passwordErrUpdate');
    } finally {
      submitting = false;
    }
  }
</script>

<div class="ps-settings-group">
  <!-- Default Collapsed Settings Row -->
  <div
    class="ps-settings-row flex flex-col gap-3 px-4 py-4 sm:flex-row sm:items-center sm:justify-between sm:gap-4 sm:px-5"
  >
    <div class="flex min-w-0 flex-1 items-start gap-3.5">
      <div
        class="flex h-9 w-9 shrink-0 items-center justify-center rounded-[10px] bg-[var(--ps-surface-subtle)] text-[var(--ps-text-secondary)]"
        aria-hidden="true"
      >
        <Lock class="h-4 w-4" />
      </div>

      <div class="min-w-0 flex-1">
        <p class="text-[14px] font-medium leading-snug text-[var(--ps-text-primary)]">
          {i18n.t('ps.secPasswordRowTitle')}
        </p>
        <p class="mt-0.5 text-[12px] leading-relaxed text-[var(--ps-text-secondary)]">
          {i18n.t('ps.secPasswordRowDesc')}
        </p>
      </div>
    </div>

    {#if !expanded}
      <div class="flex shrink-0 items-center justify-end pl-[50px] sm:pl-0">
        <button
          type="button"
          class="ps-btn-secondary ps-focus"
          aria-expanded={expanded}
          aria-controls="ps-password-form"
          onclick={openForm}
        >
          {i18n.t('ps.secPasswordChangeBtn')}
        </button>
      </div>
    {/if}
  </div>

  <!-- Collapsible Password Update Panel -->
  {#if expanded}
    <form
      id="ps-password-form"
      onsubmit={handleSubmit}
      class="ps-settings-row space-y-4 bg-[var(--ps-surface-subtle)]/35 px-4 py-4 sm:px-5"
    >
      {#if errorMsg}
        <div
          role="alert"
          class="rounded-[10px] border border-rose-500/20 bg-rose-500/[0.07] px-3.5 py-2.5 text-[12px] break-words text-rose-700 dark:text-rose-300"
        >
          {errorMsg}
        </div>
      {/if}

      <div>
        <label
          for="ps-pw-current"
          class="mb-1.5 block text-[12px] font-medium text-[var(--ps-text-secondary)]"
        >
          {i18n.t('account.passwordCurrent')}
        </label>
        <input
          id="ps-pw-current"
          type="password"
          class="ps-input"
          bind:value={currentPassword}
          autocomplete="current-password"
          disabled={submitting}
          required
        />
      </div>

      <div class="grid grid-cols-1 gap-3.5 sm:grid-cols-2">
        <div>
          <label
            for="ps-pw-new"
            class="mb-1.5 block text-[12px] font-medium text-[var(--ps-text-secondary)]"
          >
            {i18n.t('account.passwordNew')}
          </label>
          <input
            id="ps-pw-new"
            type="password"
            class="ps-input"
            bind:value={newPassword}
            autocomplete="new-password"
            placeholder={i18n.t('account.passwordMinHint', { min: minLen })}
            disabled={submitting}
            required
          />
        </div>

        <div>
          <label
            for="ps-pw-confirm"
            class="mb-1.5 block text-[12px] font-medium text-[var(--ps-text-secondary)]"
          >
            {i18n.t('account.passwordConfirm')}
          </label>
          <input
            id="ps-pw-confirm"
            type="password"
            class="ps-input"
            bind:value={confirmPassword}
            autocomplete="new-password"
            disabled={submitting}
            required
          />
        </div>
      </div>

      <div class="flex flex-wrap items-center justify-end gap-2 pt-1">
        <button
          type="button"
          class="ps-btn-secondary ps-focus"
          disabled={submitting}
          onclick={collapseForm}
        >
          {i18n.t('common.cancel')}
        </button>

        <button
          type="submit"
          class="ps-btn-primary ps-focus"
          disabled={submitting || !currentPassword || !newPassword || !confirmPassword}
        >
          {#if submitting}
            <Loader2 class="h-3.5 w-3.5 animate-spin" />
            <span>{i18n.t('account.passwordSubmitting')}</span>
          {:else}
            <span>{i18n.t('account.passwordSubmit')}</span>
          {/if}
        </button>
      </div>
    </form>
  {/if}
</div>

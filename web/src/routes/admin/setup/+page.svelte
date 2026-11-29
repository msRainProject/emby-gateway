<script lang="ts">
  import { goto } from '$app/navigation';
  import { KeyRound, Loader2, ShieldCheck } from 'lucide-svelte';
  import LanguageSwitcher from '$lib/components/LanguageSwitcher.svelte';
  import ThemeSwitcher from '$lib/components/ThemeSwitcher.svelte';
  import { api } from '$lib/api';
  import { i18n } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';

  let setupToken = $state('');
  let username = $state('admin');
  let displayName = $state('');
  let password = $state('');
  let confirmPassword = $state('');
  let submitting = $state(false);
  let errorMsg = $state<string | null>(null);

  const passwordValid = $derived(password.length >= 10);
  const passwordsMatch = $derived(password === confirmPassword);

  async function handleSubmit(e: SubmitEvent) {
    e.preventDefault();
    errorMsg = null;

    if (!setupToken.trim()) {
      errorMsg = i18n.t('setup.errTokenRequired');
      return;
    }
    if (!username.trim()) {
      errorMsg = i18n.t('setup.errUsernameRequired');
      return;
    }
    if (password.length < 10) {
      errorMsg = i18n.t('setup.errPasswordLength');
      return;
    }
    if (password !== confirmPassword) {
      errorMsg = i18n.t('setup.passwordMismatch');
      return;
    }

    submitting = true;
    try {
      const res = await api.setupAdmin({
        setup_token: setupToken.trim(),
        username: username.trim(),
        password,
        display_name: displayName.trim() || i18n.t('setup.displayNamePlaceholder') || username.trim()
      });
      await auth.applyAuth(res);
      toast.success(i18n.t('setup.toastSuccess'));
      await goto('/admin', { replaceState: true });
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('setup.errFailed');
    } finally {
      submitting = false;
    }
  }
</script>

<div class="relative flex min-h-screen flex-col items-center justify-center px-4 py-10">
  <div class="fixed top-4 right-4 z-10 flex items-center gap-2">
    <LanguageSwitcher />
    <ThemeSwitcher compact />
  </div>

  <div class="w-full max-w-md">
    <div class="mb-6 flex items-center gap-3">
      <div
        class="flex h-9 w-9 items-center justify-center rounded-xl bg-zinc-950 text-sm font-semibold text-zinc-50 dark:bg-zinc-100 dark:text-zinc-950"
      >
        R
      </div>
      <div>
        <h1 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {i18n.t('setup.title', { name: auth.serverName || 'Relay' })}
        </h1>
        <p class="text-xs text-zinc-500 dark:text-zinc-400">
          {i18n.t('setup.subtitle')} {auth.version ? `· v${auth.version}` : ''}
        </p>
      </div>
    </div>

    <div class="glass-surface rounded-2xl p-6">
      <div class="mb-5 flex items-start gap-2.5 rounded-xl border border-zinc-200/80 bg-zinc-50/80 p-3 text-xs text-zinc-600 dark:border-zinc-800 dark:bg-zinc-900/60 dark:text-zinc-400">
        <KeyRound class="mt-0.5 h-4 w-4 shrink-0 text-zinc-500" />
        <p class="leading-relaxed">
          {i18n.t('setup.notice')}
        </p>
      </div>

      {#if errorMsg}
        <div
          role="alert"
          class="mb-4 rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300"
        >
          {errorMsg}
        </div>
      {/if}

      <form onsubmit={handleSubmit} class="space-y-4">
        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="setup-token">
            {i18n.t('setup.tokenLabel')}
          </label>
          <input
            id="setup-token"
            type="password"
            class="input-field font-mono"
            bind:value={setupToken}
            placeholder={i18n.t('setup.tokenPlaceholder')}
            autocomplete="off"
            required
          />
        </div>

        <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div>
            <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="setup-username">
              {i18n.t('setup.usernameLabel')}
            </label>
            <input
              id="setup-username"
              type="text"
              class="input-field"
              bind:value={username}
              autocomplete="username"
              required
            />
          </div>
          <div>
            <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="setup-display">
              {i18n.t('setup.displayNameLabel')}
            </label>
            <input
              id="setup-display"
              type="text"
              class="input-field"
              bind:value={displayName}
              placeholder={i18n.t('setup.displayNamePlaceholder')}
            />
          </div>
        </div>

        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="setup-password">
            {i18n.t('setup.passwordLabel')}
          </label>
          <input
            id="setup-password"
            type="password"
            class="input-field"
            bind:value={password}
            autocomplete="new-password"
            minlength="10"
            required
          />
          <p class="mt-1 text-[11px] {password.length === 0 ? 'text-zinc-500 dark:text-zinc-400' : passwordValid ? 'text-emerald-600 dark:text-emerald-400' : 'text-amber-600 dark:text-amber-400'}">
            {password.length === 0
              ? i18n.t('setup.passwordHintEmpty')
              : passwordValid
                ? i18n.t('setup.passwordHintOk', { count: password.length })
                : 10 - password.length === 1
                  ? i18n.t('setup.passwordHintMoreOne')
                  : i18n.t('setup.passwordHintMore', { count: 10 - password.length })}
          </p>
        </div>

        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="setup-confirm">
            {i18n.t('setup.confirmPasswordLabel')}
          </label>
          <input
            id="setup-confirm"
            type="password"
            class="input-field"
            bind:value={confirmPassword}
            autocomplete="new-password"
            required
          />
          {#if confirmPassword && !passwordsMatch}
            <p class="mt-1 text-[11px] text-rose-600 dark:text-rose-400">
              {i18n.t('setup.passwordMismatch')}
            </p>
          {/if}
        </div>

        <button
          type="submit"
          class="btn-primary mt-2 w-full py-2.5"
          disabled={submitting || !passwordValid || !passwordsMatch}
        >
          {#if submitting}
            <Loader2 class="h-4 w-4 animate-spin" />
            <span>{i18n.t('setup.submitting')}</span>
          {:else}
            <ShieldCheck class="h-4 w-4" />
            <span>{i18n.t('setup.submit')}</span>
          {/if}
        </button>
      </form>
    </div>
  </div>
</div>

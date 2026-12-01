import { api, ApiError } from '$lib/api';
import { i18n } from '$lib/i18n/index.svelte';
import { clearMediaImageCache } from '$lib/media';
import { consumeBindVerifier, oidcErrorMessage } from '$lib/oidc';
import { toast } from '$lib/stores/toast.svelte';
import type {
  AccountSummaryResponse,
  UserOIDCIdentity,
  UserStateSummary
} from '$lib/types';

class AccountStore {
  summary = $state<AccountSummaryResponse | null>(null);
  watchSummary = $state<UserStateSummary | null>(null);
  loading = $state(false);
  refreshing = $state(false);
  error = $state<string | null>(null);

  oidcCompleting = $state(false);
  oidcBindError = $state<string | null>(null);
  terminatingSessionId = $state<string | null>(null);

  private loadedUserId: string | null = null;
  private inflightSummary: Promise<void> | null = null;

  get oidcEnabled(): boolean {
    return Boolean(this.summary?.oidc_enabled);
  }

  get oidcProviderName(): string {
    return this.summary?.oidc_provider_name || 'Identity';
  }

  get oidcIdentity(): UserOIDCIdentity | null {
    return this.summary?.oidc_identity ?? null;
  }

  async ensureLoaded(userId?: string | null): Promise<void> {
    if (userId && this.loadedUserId && this.loadedUserId !== userId) {
      this.reset();
    }
    if (this.summary && (!userId || this.loadedUserId === userId)) {
      return;
    }
    await this.loadSummary(false);
  }

  async loadSummary(silent = false): Promise<void> {
    if (this.inflightSummary) return this.inflightSummary;
    if (silent && this.summary) {
      this.refreshing = true;
    } else {
      this.loading = true;
    }
    this.error = null;

    this.inflightSummary = (async () => {
      try {
        const loaded = await api.getAccountSummary();
        this.summary = loaded;
        this.loadedUserId = loaded.user?.id ?? null;
      } catch (err) {
        this.error = err instanceof Error ? err.message : i18n.t('account.errorFallback');
      } finally {
        this.loading = false;
        this.refreshing = false;
        this.inflightSummary = null;
      }
    })();

    return this.inflightSummary;
  }

  async loadWatchSummary(): Promise<void> {
    try {
      const res = await api.getAccountWatchHistory({ tab: 'history', limit: 1, offset: 0 });
      this.watchSummary = res.summary;
    } catch {
      // Non-fatal: overview/history views handle their own errors explicitly
    }
  }

  updateWatchSummary(next: UserStateSummary): void {
    this.watchSummary = next;
  }

  updateOIDCIdentity(identity: UserOIDCIdentity | null): void {
    if (this.summary) {
      this.summary = {
        ...this.summary,
        oidc_identity: identity
      };
    }
  }

  async terminateSession(sessionId: string): Promise<boolean> {
    this.terminatingSessionId = sessionId;
    try {
      await api.terminateAccountSession(sessionId);
      toast.success(i18n.t('account.toastSessionTerminated'));
      await this.loadSummary(true);
      return true;
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('sessions.errTerminate'));
      return false;
    } finally {
      this.terminatingSessionId = null;
    }
  }

  async processOIDCBindCallback(): Promise<'none' | 'bound' | 'error'> {
    if (typeof window === 'undefined') return 'none';

    const url = new URL(window.location.href);
    const oidcErr = url.searchParams.get('oidc_error');
    const rawHash = window.location.hash.replace(/^#/, '');
    const hashParams = new URLSearchParams(rawHash);
    const bindCode = (hashParams.get('oidc_bind_code') ?? '').trim();

    if (!oidcErr && !bindCode) return 'none';

    url.searchParams.delete('oidc_error');
    const cleaned =
      url.pathname + (url.searchParams.toString() ? `?${url.searchParams.toString()}` : '');
    window.history.replaceState({}, '', cleaned);

    if (oidcErr) {
      this.oidcBindError = oidcErrorMessage(oidcErr);
      toast.error(this.oidcBindError);
      return 'error';
    }

    this.oidcCompleting = true;
    this.oidcBindError = null;
    const verifier = consumeBindVerifier();
    try {
      const bound = await api.completeAccountOIDCBind(bindCode, verifier);
      this.updateOIDCIdentity(bound);
      toast.success(
        i18n.t('account.oidcToastBound', { provider: this.oidcProviderName || 'Identity' })
      );
      return 'bound';
    } catch (err) {
      if (err instanceof ApiError) {
        this.oidcBindError = oidcErrorMessage(err.code, err.message);
      } else {
        this.oidcBindError = err instanceof Error ? err.message : i18n.t('account.oidcErrBind');
      }
      toast.error(this.oidcBindError);
      return 'error';
    } finally {
      this.oidcCompleting = false;
    }
  }

  reset(): void {
    this.summary = null;
    this.watchSummary = null;
    this.loading = false;
    this.refreshing = false;
    this.error = null;
    this.oidcCompleting = false;
    this.oidcBindError = null;
    this.loadedUserId = null;
    clearMediaImageCache();
  }
}

export const accountStore = new AccountStore();

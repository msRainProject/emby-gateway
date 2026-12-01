import { goto } from '$app/navigation';
import {
  api,
  ApiError,
  clearStoredAuth,
  getStoredToken,
  setStoredAuth,
  setUnauthorizedHandler
} from '$lib/api';
import { i18n } from '$lib/i18n/index.svelte';
import { clearMediaImageCache } from '$lib/media';
import { accountStore } from '$lib/stores/account.svelte';
import type { AuthResponse, User } from '$lib/types';

class AuthStore {
  initialized = $state(false);
  loading = $state(false);
  setupRequired = $state(false);
  serverName = $state('Relay');
  version = $state('');
  publicUrl = $state('');
  embyEndpoint = $state('');
  user = $state<User | null>(null);
  bootError = $state<string | null>(null);

  private inflight: Promise<void> | null = null;

  constructor() {
    setUnauthorizedHandler(() => {
      clearStoredAuth();
      accountStore.reset();
      clearMediaImageCache();
      this.user = null;
      if (typeof window !== 'undefined') {
        const path = window.location.pathname;
        if (
          path !== '/admin/login' &&
          path !== '/admin/setup' &&
          path !== '/admin/oidc/callback'
        ) {
          void goto('/admin/login', { replaceState: true });
        }
      }
    });
  }

  get isAuthenticated(): boolean {
    return this.user !== null;
  }

  get isAdmin(): boolean {
    return this.user?.role === 'admin';
  }

  async bootstrap(force = false): Promise<void> {
    if (this.initialized && !force) return;
    if (this.inflight) return this.inflight;

    this.loading = true;
    this.bootError = null;

    this.inflight = (async () => {
      try {
        const status = await api.getSetupStatus();
        this.setupRequired = Boolean(status.setup_required);
        if (status.server_name) this.serverName = status.server_name;
        if (status.version) this.version = status.version;

        if (this.setupRequired) {
          this.user = null;
          clearStoredAuth();
          return;
        }

        const token = getStoredToken();
        if (!token) {
          this.user = null;
          return;
        }

        try {
          const me = await api.getMe();
          this.user = me.user;
          this.publicUrl = me.public_url || '';
          this.embyEndpoint = me.emby_endpoint || '';
          if (me.server_name) this.serverName = me.server_name;
          if (me.version) this.version = me.version;
        } catch (err) {
          if (err instanceof ApiError && (err.status === 401 || err.status === 403)) {
            clearStoredAuth();
            this.user = null;
          } else {
            throw err;
          }
        }
      } catch (err) {
        this.bootError =
          err instanceof Error ? err.message : i18n.t('boot.initFailed');
      } finally {
        this.initialized = true;
        this.loading = false;
        this.inflight = null;
      }
    })();

    return this.inflight;
  }

  async applyAuth(res: AuthResponse): Promise<void> {
    setStoredAuth(res.token, res.csrf_token);
    this.user = res.user;
    this.setupRequired = false;
    this.initialized = true;
    this.bootError = null;

    try {
      const me = await api.getMe();
      this.user = me.user;
      this.publicUrl = me.public_url || '';
      this.embyEndpoint = me.emby_endpoint || '';
      if (me.server_name) this.serverName = me.server_name;
      if (me.version) this.version = me.version;
    } catch {
      // Non-fatal: login response already hydrated user
    }
  }

  async logout(): Promise<void> {
    try {
      await api.logout();
    } catch {
      // Ignore network/already-revoked logout errors
    } finally {
      clearStoredAuth();
      accountStore.reset();
      clearMediaImageCache();
      this.user = null;
      await goto('/admin/login', { replaceState: true });
    }
  }
}

export const auth = new AuthStore();

import { i18n } from './i18n/index.svelte';
import type {
  AccountChangePasswordResponse,
  AccountSummaryResponse,
  AggregatedMediaItemView,
  AggregatedMediaResponse,
  AuditLog,
  AuthMeResponse,
  AuthResponse,
  CreateUserPayload,
  CreateVirtualLibraryPayload,
  DeviceListItem,
  DiscoverResult,
  LibrariesAdminOverview,
  LibraryMappingItemPayload,
  LiveStatsEvent,
  OIDCAccountStatusResponse,
  OIDCExchangeResponse,
  OIDCOptionsResponse,
  OIDCProbeReport,
  OIDCStartBindResponse,
  OIDCTokenAuthMethod,
  OverviewResponse,
  SearchDiagnosticReport,
  SessionView,
  SetupAdminRequest,
  SetupStatusResponse,
  SystemSettings,
  UpdateSettingsPayload,
  UpdateUserPayload,
  UpdateVirtualLibraryPayload,
  UpstreamAccountPayload,
  UpstreamAccountView,
  UpstreamLibraryDetail,
  UpstreamListItem,
  UpstreamPayload,
  UpstreamRolesPayload,
  UpstreamTestResult,
  UpstreamTransportCheck,
  UpstreamTransportTestResponse,
  UserListItem,
  UserOIDCIdentity,
  UserPermissionPayload,
  VirtualLibraryOverview,
  WatchHistoryResponse,
  WatchHistoryTab
} from './types';

export const TOKEN_KEY = 'relay_token';
export const CSRF_KEY = 'relay_csrf_token';

export class ApiError extends Error {
  status: number;
  code?: string;
  details?: unknown;

  constructor(status: number, message: string, code?: string, details?: unknown) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.details = details;
  }
}

export function getStoredToken(): string | null {
  if (typeof localStorage === 'undefined') return null;
  return localStorage.getItem(TOKEN_KEY);
}

export function setStoredAuth(token: string, csrfToken?: string): void {
  if (typeof localStorage === 'undefined') return;
  localStorage.setItem(TOKEN_KEY, token);
  if (csrfToken) {
    localStorage.setItem(CSRF_KEY, csrfToken);
  }
}

export function clearStoredAuth(): void {
  if (typeof localStorage === 'undefined') return;
  localStorage.removeItem(TOKEN_KEY);
  localStorage.removeItem(CSRF_KEY);
}

function getStoredCsrf(): string | null {
  if (typeof localStorage === 'undefined') return null;
  return localStorage.getItem(CSRF_KEY);
}

let onUnauthorizedCallback: (() => void) | null = null;

export function setUnauthorizedHandler(fn: () => void): void {
  onUnauthorizedCallback = fn;
}

async function request<T>(
  path: string,
  options: {
    method?: string;
    body?: unknown;
    auth?: boolean;
    signal?: AbortSignal;
  } = {}
): Promise<T> {
  const method = options.method ?? 'GET';
  const headers: Record<string, string> = {
    Accept: 'application/json'
  };

  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }

  const useAuth = options.auth ?? true;
  if (useAuth) {
    const token = getStoredToken();
    if (token) {
      headers['Authorization'] = `Bearer ${token}`;
    }
    if (method !== 'GET' && method !== 'HEAD') {
      const csrf = getStoredCsrf();
      if (csrf) {
        headers['X-CSRF-Token'] = csrf;
      }
    }
  }

  let res: Response;
  try {
    res = await fetch(`/api/v1${path}`, {
      method,
      headers,
      body: options.body !== undefined ? JSON.stringify(options.body) : undefined,
      signal: options.signal
    });
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') {
      throw err;
    }
    throw new ApiError(0, i18n.t('api.unreachable'));
  }

  if (res.status === 204) {
    return undefined as T;
  }

  const contentType = res.headers.get('content-type') || '';
  const isJson = contentType.includes('application/json');
  const payload = isJson ? await res.json().catch(() => null) : await res.text().catch(() => '');

  if (!res.ok) {
    const fallbackMsg = i18n.t('api.requestFailed', { status: res.status });
    const msg =
      (payload && typeof payload === 'object' && ('error' in payload || 'message' in payload)
        ? String((payload as Record<string, unknown>).error ?? (payload as Record<string, unknown>).message)
        : typeof payload === 'string' && payload.trim()
          ? payload.trim()
          : fallbackMsg) || fallbackMsg;

    const code =
      payload && typeof payload === 'object' && 'code' in payload
        ? String((payload as Record<string, unknown>).code)
        : undefined;

    if (res.status === 401 && useAuth && onUnauthorizedCallback) {
      onUnauthorizedCallback();
    }

    throw new ApiError(res.status, msg, code, payload);
  }

  return payload as T;
}

export const api = {
  // Setup & Auth
  getSetupStatus: () => request<SetupStatusResponse>('/setup/status', { auth: false }),
  setupAdmin: (body: SetupAdminRequest) =>
    request<AuthResponse>('/setup/admin', { method: 'POST', body, auth: false }),
  login: (username: string, password: string) =>
    request<AuthResponse>('/auth/login', {
      method: 'POST',
      body: { username, password },
      auth: false
    }),
  getOIDCOptions: () => request<OIDCOptionsResponse>('/auth/oidc/options', { auth: false }),
  exchangeOIDCLogin: (code: string, clientVerifier: string) =>
    request<OIDCExchangeResponse>('/auth/oidc/exchange', {
      method: 'POST',
      body: { code, client_verifier: clientVerifier },
      auth: false
    }),
  logout: () => request<void>('/auth/logout', { method: 'POST' }),
  getMe: () => request<AuthMeResponse>('/auth/me'),

  // Overview
  getOverview: (signal?: AbortSignal) => request<OverviewResponse>('/overview', { signal }),

  // Upstreams
  listUpstreams: () => request<{ items: UpstreamListItem[] }>('/upstreams'),
  createUpstream: (body: UpstreamPayload) =>
    request<UpstreamListItem>('/upstreams', { method: 'POST', body }),
  updateUpstream: (id: string, body: UpstreamPayload) =>
    request<UpstreamListItem>(`/upstreams/${encodeURIComponent(id)}`, { method: 'PUT', body }),
  updateUpstreamRoles: (id: string, body: UpstreamRolesPayload) =>
    request<UpstreamListItem>(`/upstreams/${encodeURIComponent(id)}/roles`, {
      method: 'PUT',
      body
    }),
  deleteUpstream: (id: string) =>
    request<void>(`/upstreams/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  saveUpstreamAccount: (upstreamId: string, body: UpstreamAccountPayload) =>
    request<UpstreamAccountView>(`/upstreams/${encodeURIComponent(upstreamId)}/accounts`, {
      method: 'POST',
      body
    }),
  testUpstream: (id: string) =>
    request<UpstreamTestResult>(`/upstreams/${encodeURIComponent(id)}/test`, {
      method: 'POST'
    }),
  testUpstreamTransport: (
    id: string,
    body?: { item_id?: string; item_title?: string; client_ua?: string }
  ) =>
    request<UpstreamTransportTestResponse>(
      `/upstreams/${encodeURIComponent(id)}/transport/test`,
      { method: 'POST', body: body ?? {} }
    ),
  listUpstreamTransportChecks: (id: string, limit = 10) =>
    request<{ items: UpstreamTransportCheck[] }>(
      `/upstreams/${encodeURIComponent(id)}/transport/checks?limit=${limit}`
    ),
  listUpstreamLibraries: (id: string) =>
    request<{ libraries: UpstreamLibraryDetail[] }>(`/upstreams/${encodeURIComponent(id)}/libraries`),
  discoverUpstreamLibraries: (id: string) =>
    request<{ result: DiscoverResult; libraries: UpstreamLibraryDetail[] }>(
      `/upstreams/${encodeURIComponent(id)}/libraries/discover`,
      { method: 'POST' }
    ),

  // Virtual Libraries & Mapping
  listVirtualLibraries: () => request<LibrariesAdminOverview>('/libraries'),
  createVirtualLibrary: (body: CreateVirtualLibraryPayload) =>
    request<VirtualLibraryOverview>('/libraries', { method: 'POST', body }),
  updateVirtualLibrary: (id: string, body: UpdateVirtualLibraryPayload) =>
    request<VirtualLibraryOverview>(`/libraries/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body
    }),
  deleteVirtualLibrary: (id: string) =>
    request<{ deleted: boolean; id: string }>(`/libraries/${encodeURIComponent(id)}`, {
      method: 'DELETE'
    }),
  reorderVirtualLibraries: (orderedIds: string[]) =>
    request<{ status: string }>('/libraries/reorder', {
      method: 'PUT',
      body: { ordered_ids: orderedIds }
    }),
  updateLibraryMappings: (mappings: LibraryMappingItemPayload[]) =>
    request<{ updated: number }>('/libraries/mappings', {
      method: 'PUT',
      body: { mappings }
    }),
  discoverAllLibraries: () =>
    request<{ results: DiscoverResult[] }>('/libraries/discover-all', { method: 'POST' }),
  syncVirtualLibrary: (id: string, mode: 'full' | 'incremental' = 'full') =>
    request<{ virtual_library_id: string; mode: string; queued: number }>(
      `/libraries/${encodeURIComponent(id)}/sync`,
      { method: 'POST', body: { mode } }
    ),
  syncAllLibraries: (mode: 'full' | 'incremental' = 'full') =>
    request<{ mode: string; queued: number }>('/libraries/sync-all', {
      method: 'POST',
      body: { mode }
    }),
  listAggregatedMedia: (params?: {
    q?: string;
    virtual_library_id?: string;
    item_type?: string;
    multi_only?: boolean;
    limit?: number;
    offset?: number;
  }) => {
    const sp = new URLSearchParams();
    if (params?.q) sp.set('q', params.q);
    if (params?.virtual_library_id) sp.set('virtual_library_id', params.virtual_library_id);
    if (params?.item_type) sp.set('item_type', params.item_type);
    if (params?.multi_only !== undefined) sp.set('multi_only', params.multi_only ? 'true' : 'false');
    if (params?.limit) sp.set('limit', String(params.limit));
    if (params?.offset) sp.set('offset', String(params.offset));
    const qs = sp.toString();
    return request<AggregatedMediaResponse>(`/libraries/media${qs ? `?${qs}` : ''}`);
  },
  probeAggregatedMedia: (id: string) =>
    request<{
      item: AggregatedMediaItemView;
      probe_summary?: { attempted: number; succeeded: number; failed: number };
    }>(`/libraries/media/${encodeURIComponent(id)}/probe`, { method: 'POST' }),
  fetchAggregatedMediaPoster: async (
    id: string,
    maxWidth = 360,
    signal?: AbortSignal
  ): Promise<string | null> => {
    const token = getStoredToken();
    if (!token) return null;
    try {
      const res = await fetch(
        `/api/v1/libraries/media/${encodeURIComponent(id)}/poster?maxWidth=${maxWidth}`,
        {
          headers: { Authorization: `Bearer ${token}` },
          signal
        }
      );
      if (!res.ok) return null;
      const blob = await res.blob();
      if (!blob || blob.size === 0) return null;
      return URL.createObjectURL(blob);
    } catch {
      return null;
    }
  },

  // Users & Permissions
  listUsers: () => request<{ items: UserListItem[] }>('/users'),
  createUser: (body: CreateUserPayload) =>
    request<UserListItem>('/users', { method: 'POST', body }),
  updateUser: (id: string, body: UpdateUserPayload) =>
    request<UserListItem>(`/users/${encodeURIComponent(id)}`, { method: 'PUT', body }),
  revokeUserTokens: (id: string) =>
    request<{ revoked: number }>(`/users/${encodeURIComponent(id)}/revoke-tokens`, {
      method: 'POST'
    }),
  adminUnbindUserOIDC: (id: string) =>
    request<{ unlinked: boolean; revoked_tokens: number }>(
      `/users/${encodeURIComponent(id)}/oidc`,
      { method: 'DELETE' }
    ),
  putUserPermission: (userId: string, body: UserPermissionPayload) =>
    request<unknown>(`/users/${encodeURIComponent(userId)}/permissions`, {
      method: 'PUT',
      body
    }),
  deleteUserPermission: (userId: string, upstreamId: string) =>
    request<void>(
      `/users/${encodeURIComponent(userId)}/permissions/${encodeURIComponent(upstreamId)}`,
      { method: 'DELETE' }
    ),
  getUserWatchHistory: (
    userId: string,
    params?: { tab?: WatchHistoryTab; limit?: number; offset?: number; q?: string }
  ) => {
    const sp = new URLSearchParams();
    if (params?.tab) sp.set('tab', params.tab);
    if (params?.limit) sp.set('limit', String(params.limit));
    if (params?.offset) sp.set('offset', String(params.offset));
    if (params?.q) sp.set('q', params.q);
    const qs = sp.toString();
    return request<WatchHistoryResponse>(
      `/users/${encodeURIComponent(userId)}/watch-history${qs ? `?${qs}` : ''}`
    );
  },
  setUserWatchPlayed: (userId: string, itemId: string, played: boolean) =>
    request<Record<string, unknown>>(
      `/users/${encodeURIComponent(userId)}/watch-history/${encodeURIComponent(itemId)}/played`,
      { method: 'PUT', body: { played } }
    ),
  setUserWatchFavorite: (userId: string, itemId: string, favorite: boolean) =>
    request<Record<string, unknown>>(
      `/users/${encodeURIComponent(userId)}/watch-history/${encodeURIComponent(itemId)}/favorite`,
      { method: 'PUT', body: { favorite } }
    ),
  deleteUserWatchHistory: (userId: string, itemId: string) =>
    request<void>(
      `/users/${encodeURIComponent(userId)}/watch-history/${encodeURIComponent(itemId)}`,
      { method: 'DELETE' }
    ),
  fetchUserWatchPoster: async (
    userId: string,
    itemId: string,
    maxWidth = 400,
    signal?: AbortSignal
  ): Promise<string | null> => {
    const token = getStoredToken();
    if (!token) return null;
    try {
      const res = await fetch(
        `/api/v1/users/${encodeURIComponent(userId)}/watch-history/${encodeURIComponent(itemId)}/poster?maxWidth=${maxWidth}`,
        { headers: { Authorization: `Bearer ${token}` }, signal }
      );
      if (!res.ok) return null;
      const blob = await res.blob();
      if (!blob || blob.size === 0) return null;
      return URL.createObjectURL(blob);
    } catch {
      return null;
    }
  },
  fetchUserWatchBackdrop: async (
    userId: string,
    itemId: string,
    maxWidth = 720,
    signal?: AbortSignal
  ): Promise<string | null> => {
    const token = getStoredToken();
    if (!token) return null;
    try {
      const res = await fetch(
        `/api/v1/users/${encodeURIComponent(userId)}/watch-history/${encodeURIComponent(itemId)}/poster?maxWidth=${maxWidth}&type=backdrop`,
        { headers: { Authorization: `Bearer ${token}` }, signal }
      );
      if (!res.ok) return null;
      const blob = await res.blob();
      if (!blob || blob.size === 0) return null;
      return URL.createObjectURL(blob);
    } catch {
      return null;
    }
  },

  // Devices
  listDevices: () => request<{ items: DeviceListItem[] }>('/devices'),
  setDeviceBlocked: (id: string, blocked: boolean) =>
    request<unknown>(`/devices/${encodeURIComponent(id)}/block`, {
      method: 'PUT',
      body: { blocked }
    }),

  // Sessions
  listSessions: (active = true) =>
    request<{ items: SessionView[]; quota_scope: string }>(
      `/sessions?active=${active ? 'true' : 'false'}`
    ),
  terminateSession: (id: string) =>
    request<void>(`/sessions/${encodeURIComponent(id)}/terminate`, { method: 'POST' }),

  // Logs
  listLogs: (category = '', limit = 100) => {
    const params = new URLSearchParams();
    if (category && category !== 'all') params.set('category', category);
    params.set('limit', String(limit));
    return request<{ items: AuditLog[] }>(`/logs?${params.toString()}`);
  },

  // Settings & Search Diagnostics
  getSettings: () => request<SystemSettings>('/settings'),
  updateSettings: (body: UpdateSettingsPayload) =>
    request<SystemSettings>('/settings', { method: 'PUT', body }),
  testOIDCSettings: (body?: {
    oidc_issuer?: string;
    oidc_client_id?: string;
    oidc_client_secret?: string;
    oidc_clear_client_secret?: boolean;
    oidc_token_auth_method?: OIDCTokenAuthMethod;
  }) => request<OIDCProbeReport>('/settings/oidc/test', { method: 'POST', body: body ?? {} }),
  diagnoseSearch: (body: {
    query: string;
    mode?: 'items' | 'hints';
    item_types?: string[];
    virtual_library_id?: string;
    limit?: number;
    bypass_cache?: boolean;
  }) => request<SearchDiagnosticReport>('/search/diagnose', { method: 'POST', body }),

  // Self-service User Account Portal
  getAccountSummary: () => request<AccountSummaryResponse>('/account/summary'),
  terminateAccountSession: (id: string) =>
    request<void>(`/account/sessions/${encodeURIComponent(id)}/terminate`, { method: 'POST' }),
  changeAccountPassword: (currentPassword: string, newPassword: string) =>
    request<AccountChangePasswordResponse>('/account/password', {
      method: 'POST',
      body: { current_password: currentPassword, new_password: newPassword }
    }),
  getAccountOIDC: () => request<OIDCAccountStatusResponse>('/account/oidc'),
  startAccountOIDCBind: (body: {
    current_password: string;
    client_challenge: string;
    return_to?: string;
  }) => request<OIDCStartBindResponse>('/account/oidc/bind/start', { method: 'POST', body }),
  completeAccountOIDCBind: (code: string, clientVerifier: string) =>
    request<UserOIDCIdentity>('/account/oidc/bind/complete', {
      method: 'POST',
      body: { code, client_verifier: clientVerifier }
    }),
  deleteAccountOIDC: (id: string) =>
    request<void>(`/account/oidc/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  getAccountWatchHistory: (params?: {
    tab?: WatchHistoryTab;
    limit?: number;
    offset?: number;
    q?: string;
  }) => {
    const sp = new URLSearchParams();
    if (params?.tab) sp.set('tab', params.tab);
    if (params?.limit) sp.set('limit', String(params.limit));
    if (params?.offset) sp.set('offset', String(params.offset));
    if (params?.q) sp.set('q', params.q);
    const qs = sp.toString();
    return request<WatchHistoryResponse>(`/account/watch-history${qs ? `?${qs}` : ''}`);
  },
  setAccountWatchPlayed: (itemId: string, played: boolean) =>
    request<Record<string, unknown>>(
      `/account/watch-history/${encodeURIComponent(itemId)}/played`,
      { method: 'PUT', body: { played } }
    ),
  setAccountWatchFavorite: (itemId: string, favorite: boolean) =>
    request<Record<string, unknown>>(
      `/account/watch-history/${encodeURIComponent(itemId)}/favorite`,
      { method: 'PUT', body: { favorite } }
    ),
  deleteAccountWatchHistory: (itemId: string) =>
    request<void>(`/account/watch-history/${encodeURIComponent(itemId)}`, { method: 'DELETE' }),
  fetchAccountWatchPoster: async (
    itemId: string,
    maxWidth = 400,
    signal?: AbortSignal
  ): Promise<string | null> => {
    const token = getStoredToken();
    if (!token) return null;
    try {
      const res = await fetch(
        `/api/v1/account/watch-history/${encodeURIComponent(itemId)}/poster?maxWidth=${maxWidth}`,
        { headers: { Authorization: `Bearer ${token}` }, signal }
      );
      if (!res.ok) return null;
      const blob = await res.blob();
      if (!blob || blob.size === 0) return null;
      return URL.createObjectURL(blob);
    } catch {
      return null;
    }
  },
  fetchAccountWatchBackdrop: async (
    itemId: string,
    maxWidth = 720,
    signal?: AbortSignal
  ): Promise<string | null> => {
    const token = getStoredToken();
    if (!token) return null;
    try {
      const res = await fetch(
        `/api/v1/account/watch-history/${encodeURIComponent(itemId)}/poster?maxWidth=${maxWidth}&type=backdrop`,
        { headers: { Authorization: `Bearer ${token}` }, signal }
      );
      if (!res.ok) return null;
      const blob = await res.blob();
      if (!blob || blob.size === 0) return null;
      return URL.createObjectURL(blob);
    } catch {
      return null;
    }
  }
};

export interface StatsSubscription {
  close: () => void;
}

export function subscribeLiveStats(
  onStats: (ev: LiveStatsEvent) => void,
  onStatus?: (state: 'connecting' | 'open' | 'error') => void
): StatsSubscription {
  const token = getStoredToken();
  if (!token || typeof EventSource === 'undefined') {
    onStatus?.('error');
    return { close: () => {} };
  }

  let closed = false;
  let es: EventSource | null = null;
  const controller = new AbortController();

  onStatus?.('connecting');
  void (async () => {
    try {
      const headers: Record<string, string> = {
        Accept: 'application/json',
        Authorization: `Bearer ${token}`
      };
      const csrf = getStoredCsrf();
      if (csrf) {
        headers['X-CSRF-Token'] = csrf;
      }
      const res = await fetch('/api/v1/events/ticket', {
        method: 'POST',
        headers,
        signal: controller.signal
      });
      if (!res.ok || closed) {
        if (!closed) onStatus?.('error');
        return;
      }
      const data = (await res.json()) as { ticket?: string };
      if (!data.ticket || closed) {
        if (!closed) onStatus?.('error');
        return;
      }
      const url = `/api/v1/events?ticket=${encodeURIComponent(data.ticket)}`;
      es = new EventSource(url);

      es.onopen = () => {
        if (!closed) onStatus?.('open');
      };

      es.addEventListener('stats', (event: MessageEvent) => {
        if (closed) return;
        try {
          const parsed = JSON.parse(event.data) as LiveStatsEvent;
          onStats(parsed);
          onStatus?.('open');
        } catch {
          // Ignore malformed SSE payload
        }
      });

      es.onerror = () => {
        if (!closed) onStatus?.('error');
      };
    } catch {
      if (!closed) onStatus?.('error');
    }
  })();

  return {
    close: () => {
      closed = true;
      controller.abort();
      es?.close();
      es = null;
    }
  };
}

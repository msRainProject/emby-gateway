export type UserRole = 'admin' | 'user';
export type AuthMode = 'personal' | 'user_binding' | 'authorized_shared';
export type ClientIPMode = 'standard' | 'trusted_forward';
export type IPForwardStatus = 'not_applicable' | 'unverified' | 'verified' | 'rejected';
export type UpstreamHealthStatus = 'unknown' | 'online' | 'degraded' | 'offline';
export type AccountStatus = 'active' | 'auth_failed' | 'token_expired' | 'disabled';
export type DeviceAuthStatus = 'pending' | 'authorized' | 'unauthorized' | 'revoked';
export type SessionState =
  | 'reserved'
  | 'active'
  | 'paused'
  | 'stopped'
  | 'expired'
  | 'terminated'
  | 'interrupted';
export type AuditCategory =
  | 'system'
  | 'upstream_api'
  | 'auth'
  | 'playback'
  | 'routing'
  | 'network_error'
  | 'quota_error';
export type AuditLevel = 'info' | 'warn' | 'error';
export type TransportPolicyMode = 'inherit' | 'auto' | 'direct' | 'proxy';
export type TransportDefaultMode = 'auto' | 'direct' | 'proxy';

export type TransportRuntimeMode = 'direct' | 'cdn_redirect' | 'proxy';
export type DirectRedirectStatus = 'supported' | 'unsupported' | 'conditional' | 'unknown' | 'failed';
export type SchedulerDefaultMode = 'balanced' | 'quality_first' | 'speed_first' | 'primary_first';
export type OIDCTokenAuthMethod = 'client_secret_basic' | 'client_secret_post' | 'none';

export interface UserOIDCIdentity {
  id: string;
  user_id: string;
  issuer: string;
  subject: string;
  display_name?: string;
  preferred_username?: string;
  display_email?: string;
  last_used_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface OIDCOptionsResponse {
  enabled: boolean;
  provider_name?: string;
  issuer?: string;
}

export interface OIDCExchangeResponse extends AuthResponse {
  return_to?: string;
}

export interface OIDCAccountStatusResponse {
  enabled: boolean;
  provider_name: string;
  issuer: string;
  identity: UserOIDCIdentity | null;
}

export interface OIDCStartBindResponse {
  authorize_url: string;
  expires_in: number;
}

export interface OIDCProbeReport {
  ok: boolean;
  issuer: string;
  authorization_endpoint?: string;
  token_endpoint?: string;
  userinfo_endpoint?: string;
  jwks_uri?: string;
  pkce_s256_supported: boolean;
  backchannel_logout_supported: boolean;
  token_auth_methods_supported?: string[];
  configured_auth_method_matched: boolean;
  jwks_key_count: number;
  latency_ms: number;
  error?: string;
}

export interface AccountChangePasswordResponse {
  user: User;
  token: string;
  csrf_token: string;
  revoked_tokens: number;
}

export interface User {
  id: string;
  username: string;
  display_name: string;
  role: UserRole;
  auth_mode: AuthMode;
  enabled: boolean;
  expires_at?: string | null;
  max_concurrent_sessions: number;
  max_devices: number;
  bandwidth_limit_bps?: number;
  traffic_limit_bytes?: number;
  created_at?: string;
  updated_at?: string;
}

export interface SetupStatusResponse {
  setup_required: boolean;
  server_name: string;
  version: string;
}

export interface SetupAdminRequest {
  setup_token: string;
  username: string;
  password: string;
  display_name: string;
}

export interface AuthResponse {
  user: User;
  token: string;
  csrf_token?: string;
}

export interface AuthMeResponse {
  user: User;
  public_url: string;
  emby_endpoint: string;
  server_name: string;
  version: string;
}

export interface Upstream {
  id: string;
  name: string;
  base_url: string;
  enabled: boolean;
  priority: number;
  primary_catalog: boolean;
  search_enabled: boolean;
  playback_enabled: boolean;
  client_ip_mode: ClientIPMode;
  forward_real_ip: boolean;
  ip_forward_status: IPForwardStatus;
  ip_forward_verified_at?: string | null;
  last_observed_ip?: string;
  allow_private_cidrs_json?: string;
  allow_private_cidrs?: string[];
  custom_headers_json?: string;
  outbound_proxy_url: string;
  client_identity_json?: string;
  connect_timeout_ms: number;
  request_timeout_ms: number;
  rate_limit_rps?: number;
  max_playback_sessions: number;
  max_devices: number;
  max_online_devices: number;
  bandwidth_limit_bps?: number;
  traffic_limit_bytes?: number;
  library_scope_json?: string;
  allow_auto_schedule?: boolean;
  allow_full_sync?: boolean;
  transport_mode?: TransportPolicyMode;
  allow_direct_redirect?: boolean;
  allow_token_redirect?: boolean;
  direct_redirect_status?: DirectRedirectStatus;
  direct_cdn_detected?: boolean;
  direct_ip_bound?: boolean;
  direct_requires_auth_header?: boolean;
  direct_range_supported?: boolean;
  direct_last_checked_at?: string | null;
  direct_check_expires_at?: string | null;
  direct_last_result?: string;
  direct_fail_reason?: string;
  proxy_fallback_reason?: string;
  last_success_transport_mode?: TransportRuntimeMode | string;
  server_id?: string;
  server_version?: string;
  created_at?: string;
  updated_at?: string;
}

export interface UpstreamHealth {
  id?: string;
  upstream_id?: string;
  status: UpstreamHealthStatus;
  latency_ms: number;
  api_latency_ms?: number;
  media_ttfb_ms?: number;
  playback_success_count?: number;
  playback_failure_count?: number;
  last_check_at?: string | null;
  last_success_at?: string | null;
  last_error_code?: string;
  last_error_message?: string;
  consecutive_failures?: number;
  movie_count?: number;
  series_count?: number;
  range_supported?: boolean;
  updated_at?: string;
}

export interface UpstreamAccountView {
  id: string;
  upstream_id: string;
  label: string;
  auth_mode: AuthMode;
  owner_user_id?: string | null;
  upstream_user_id: string;
  upstream_username: string;
  enabled: boolean;
  max_playback_sessions: number;
  max_devices: number;
  status: AccountStatus;
  last_error: string;
  has_password: boolean;
  has_token: boolean;
  last_auth_at?: string | null;
}

export interface UpstreamListItem {
  upstream: Upstream;
  health: UpstreamHealth;
  accounts: UpstreamAccountView[];
  active_sessions: number;
}

export interface UpstreamPayload {
  name: string;
  base_url: string;
  enabled: boolean;
  priority: number;
  primary_catalog?: boolean;
  search_enabled?: boolean;
  playback_enabled?: boolean;
  client_ip_mode: ClientIPMode;
  forward_real_ip: boolean;
  allow_private_cidrs: string[];
  custom_headers_json?: string;
  outbound_proxy_url: string;
  client_identity_json?: string;
  connect_timeout_ms: number;
  request_timeout_ms: number;
  max_playback_sessions: number;
  max_devices: number;
  max_online_devices: number;
  transport_mode?: TransportPolicyMode;
  allow_direct_redirect?: boolean;
  allow_token_redirect?: boolean;
  // Optional initial account on create
  account?: UpstreamAccountPayload;
  initial_account?: UpstreamAccountPayload;
}

export interface UpstreamRolesPayload {
  primary_catalog?: boolean;
  search_enabled?: boolean;
  playback_enabled?: boolean;
}

export interface UpstreamAccountPayload {
  id?: string;
  label: string;
  auth_mode: AuthMode;
  owner_user_id?: string | null;
  upstream_username: string;
  password?: string;
  access_token?: string;
  upstream_user_id?: string;
  max_playback_sessions: number;
  max_devices: number;
  enabled: boolean;
}

export interface TestStep {
  ok: boolean;
  status?: string;
  message?: string;
  detail?: string;
  error?: string;
  error_category?: string;
  status_code?: number;
  latency_ms?: number;
}

export interface IPForwardDiagnostic {
  mode: string;
  forward_real_ip: boolean;
  verification_status: IPForwardStatus | string;
  client_real_ip: string;
  relay_inbound_ip: string;
  relay_outbound_ip: string;
  forwarded_client_ip: string;
  upstream_observed_ip: string;
  note: string;
}

export interface UpstreamTestResult {
  connection: TestStep;
  auth: TestStep;
  api: TestStep;
  range: TestStep;
  ip_forward: IPForwardDiagnostic;
  error_category: string;
  latency_ms: number;
}

export interface UserPermission {
  id: string;
  user_id: string;
  upstream_id: string;
  upstream_account_id: string;
  access_mode: AuthMode;
  allowed_libraries_json?: string;
  can_playback: boolean;
  can_download?: boolean;
  enabled: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface UserStateSummary {
  history_count: number;
  played_count: number;
  resume_count: number;
  favorites_count: number;
  last_played_at?: string | null;
}

export type WatchHistoryTab = 'history' | 'resume' | 'favorites' | 'played';

export interface WatchHistoryItemView {
  gateway_item_id: string;
  item_type: string;
  title: string;
  original_title?: string;
  series_id?: string;
  series_name?: string;
  season_number?: number;
  episode_number?: number;
  production_year?: number;
  position_ticks: number;
  runtime_ticks: number;
  played_percentage: number;
  played: boolean;
  is_favorite: boolean;
  play_count: number;
  has_history: boolean;
  last_played_at?: string | null;
  favorited_at?: string | null;
  last_upstream_id?: string;
  last_upstream_name?: string;
  has_poster: boolean;
}

export interface WatchHistoryResponse {
  tab: WatchHistoryTab;
  items: WatchHistoryItemView[];
  total: number;
  limit: number;
  offset: number;
  summary: UserStateSummary;
}

export interface UserListItem {
  user: User;
  permissions: UserPermission[];
  state_summary?: UserStateSummary;
  oidc_identity?: UserOIDCIdentity | null;
}

export interface CreateUserPayload {
  username: string;
  display_name: string;
  password: string;
  role: UserRole;
  auth_mode: AuthMode;
  enabled: boolean;
  max_concurrent_sessions: number;
  max_devices: number;
}

export interface UpdateUserPayload {
  username?: string;
  display_name: string;
  password?: string;
  role: UserRole;
  auth_mode: AuthMode;
  enabled: boolean;
  max_concurrent_sessions: number;
  max_devices: number;
}

export interface UserPermissionPayload {
  upstream_id: string;
  upstream_account_id: string;
  access_mode: AuthMode;
  can_playback: boolean;
  enabled: boolean;
}

export interface Device {
  id: string;
  user_id: string;
  username?: string;
  client_device_id: string;
  device_name: string;
  client_name: string;
  client_version: string;
  user_agent: string;
  capabilities_json?: string;
  first_seen_at: string;
  last_seen_at: string;
  last_real_ip: string;
  last_inbound_ip: string;
  is_blocked: boolean;
  created_at?: string;
  updated_at?: string;
}

export interface DeviceAuthorization {
  id: string;
  device_id: string;
  upstream_id: string;
  upstream_account_id: string;
  upstream_device_id: string;
  upstream_client_name: string;
  upstream_device_name: string;
  upstream_client_version: string;
  status: DeviceAuthStatus;
  last_verified_at?: string | null;
  last_error: string;
  created_at?: string;
  updated_at?: string;
}

export interface DeviceListItem {
  device: Device;
  authorizations: DeviceAuthorization[];
}

export interface SessionView {
  id: string;
  user_id: string;
  username?: string;
  device_id: string;
  device_name?: string;
  client_name?: string;
  virtual_item_id: string;
  virtual_media_source_id: string;
  upstream_id: string;
  upstream_name?: string;
  upstream_account_id: string;
  upstream_item_id: string;
  upstream_media_source_id: string;
  upstream_play_session_id?: string;
  stream_container: string;
  item_title: string;
  state: SessionState;
  play_method: string;
  position_ticks: number;
  runtime_ticks: number;
  bitrate: number;
  client_real_ip: string;
  relay_inbound_ip: string;
  relay_outbound_ip: string;
  forwarded_client_ip: string;
  ip_forward_status: IPForwardStatus | string;
  route_reason: string;
  transport_mode?: TransportRuntimeMode | string;
  transport_reason?: string;
  fallback_reason?: string;
  bytes_sent: number;
  http_connections?: number;
  active_http_connections?: number;
  started_at: string;
  last_heartbeat_at: string;
  ended_at?: string | null;
  // Support optional nested shape if backend wraps session
  session?: SessionView;
}

export interface AuditLog {
  id: string;
  category: AuditCategory;
  level: AuditLevel;
  actor_user_id: string;
  upstream_id: string;
  client_ip_masked: string;
  action: string;
  message: string;
  details_json: string;
  created_at: string;
}

export interface OverviewResponse {
  server_name: string;
  version: string;
  uptime_seconds: number;
  upstreams_total: number;
  upstreams_online: number;
  upstreams_degraded: number;
  upstreams_offline: number;
  active_sessions: number;
  active_http_connections: number;
  registered_devices: number;
  online_devices: number;
  current_in_bps: number;
  current_out_bps: number;
  today_bytes_in: number;
  today_bytes_out: number;
  month_bytes_in: number;
  month_bytes_out: number;
  quota_scope: 'local_tracked' | string;
  recent_logs: AuditLog[];
  recent_sessions: SessionView[];
}

export interface LiveStatsEvent {
  active_sessions: number;
  active_http_connections: number;
  current_in_bps: number;
  current_out_bps: number;
  timestamp: string;
}

export interface SystemSettings {
  public_url: string;
  server_name: string;
  trusted_proxies: string[];
  mask_log_ips: boolean;
  transport_default_mode?: TransportDefaultMode;
  transport_disabled_clients?: string[];
  search_max_concurrency?: number;
  search_upstream_timeout_ms?: number;
  search_grace_period_ms?: number;
  search_total_timeout_ms?: number;
  search_cache_ttl_seconds?: number;
  search_max_results_per_upstream?: number;
  search_background_completion?: boolean;
  search_deduplication?: boolean;
  search_full_library_scan?: boolean;
  scheduler_default_mode?: SchedulerDefaultMode;
  oidc_enabled?: boolean;
  oidc_provider_name?: string;
  oidc_issuer?: string;
  oidc_client_id?: string;
  oidc_has_client_secret?: boolean;
  oidc_token_auth_method?: OIDCTokenAuthMethod;
  oidc_scopes?: string;
  oidc_redirect_uri?: string;
  oidc_effective_redirect_uri?: string;
  oidc_backchannel_logout_uri?: string;
}

export interface UpdateSettingsPayload extends SystemSettings {
  oidc_client_secret?: string;
  oidc_clear_client_secret?: boolean;
}

export interface SearchSourceRef {
  upstream_id: string;
  upstream_name: string;
  upstream_item_id: string;
  upstream_library_id?: string;
  edition_tag?: string;
  resolution?: string;
  video_codec?: string;
  hdr_format?: string;
  available: boolean;
  authorized_scope?: string;
  match_method?: string;
  match_reason?: string;
  match_confidence?: number;
}

export interface SearchUpstreamDiagnostic {
  upstream_id: string;
  upstream_name: string;
  upstream_library_id?: string;
  status: 'ok' | 'empty' | 'timeout' | 'error' | 'skipped_cooldown' | 'pending_background' | string;
  latency_ms: number;
  result_count: number;
  reported_total?: number;
  error?: string;
  completed_in_background?: boolean;
}

export interface SearchDiagnosticItem {
  virtual_item_id: string;
  title: string;
  original_title?: string;
  item_type: string;
  production_year?: number;
  tmdb_id?: string;
  imdb_id?: string;
  tvdb_id?: string;
  relevance_score: number;
  source_count: number;
  match_basis: string;
  sources: SearchSourceRef[];
}

export interface SearchDiagnosticReport {
  query: string;
  normalized_query: string;
  mode: string;
  cache_hit: boolean;
  first_response_ms: number;
  total_elapsed_ms: number;
  grace_triggered: boolean;
  background_pending: boolean;
  background_completed: boolean;
  complete: boolean;
  truncated: boolean;
  deduplication_enabled: boolean;
  raw_count: number;
  deduped_count: number;
  multi_source_count: number;
  total_record_count: number;
  fetch_limit_per_source: number;
  upstreams: SearchUpstreamDiagnostic[];
  items: SearchDiagnosticItem[];
  executed_at: string;
}

export interface TransportProbeHop {
  hop: number;
  status_code: number;
  target_scheme: string;
  target_host: string;
  target_path: string;
  query_keys?: string[];
  same_origin: boolean;
  safe_for_client: boolean;
  has_set_cookie: boolean;
  note?: string;
}

export interface TransportDiagnosticReport {
  upstream_id: string;
  upstream_name: string;
  status: DirectRedirectStatus;
  recommended_mode: TransportDefaultMode | string;
  auth_ok: boolean;
  playback_info_ok: boolean;
  tested_item_id: string;
  tested_item_title: string;
  media_source_container?: string;
  has_direct_stream_url: boolean;
  has_direct_play_url: boolean;
  has_transcoding_url: boolean;
  initial_status_code: number;
  redirect_hops: number;
  hops?: TransportProbeHop[];
  has_cdn_redirect: boolean;
  safe_redirect_url: boolean;
  requires_auth_header: boolean;
  contains_long_term_cred: boolean;
  ip_bound_suspected: boolean;
  range_supported: boolean;
  range_status_code: number;
  content_range?: string;
  content_length?: string;
  accept_ranges?: string;
  content_type?: string;
  bytes_read: number;
  server_redirect_ready: boolean;
  client_direct_verified: boolean;
  failure_reason?: string;
  fallback_reason?: string;
  checked_at: string;
  expires_at: string;
}

export interface UpstreamTransportCheck {
  id: string;
  upstream_id: string;
  status: DirectRedirectStatus;
  tested_item_id: string;
  tested_item_title: string;
  initial_status_code: number;
  redirect_hops: number;
  has_cdn_redirect: boolean;
  safe_redirect_url: boolean;
  requires_auth_header: boolean;
  contains_long_term_cred: boolean;
  ip_bound_suspected: boolean;
  range_supported: boolean;
  range_status_code: number;
  recommended_mode: string;
  failure_reason: string;
  fallback_reason: string;
  details_json: string;
  checked_at: string;
  expires_at?: string | null;
}

export interface UpstreamTransportTestResponse {
  report: TransportDiagnosticReport;
  check: UpstreamTransportCheck;
  upstream?: UpstreamListItem | null;
}

export interface AccountAuthorizedUpstream {
  // Supports both flattened summary or nested { upstream, permission, health }
  id?: string;
  upstream_id?: string;
  name?: string;
  upstream_name?: string;
  status?: string;
  health_status?: string;
  access_mode?: string;
  can_playback?: boolean;
  enabled?: boolean;
  latency_ms?: number;
  account_label?: string;
  upstream?: Partial<Upstream>;
  permission?: Partial<UserPermission>;
  health?: Partial<UpstreamHealth>;
  account?: Partial<UpstreamAccountView>;
}

export interface AccountSummaryResponse {
  user: User;
  public_url: string;
  emby_endpoint: string;
  authorized_upstreams: AccountAuthorizedUpstream[];
  devices: Device[];
  active_sessions: SessionView[];
  oidc_enabled?: boolean;
  oidc_provider_name?: string;
  oidc_identity?: UserOIDCIdentity | null;
}

export type LibraryIndexStatus =
  | 'unmapped'
  | 'not_indexed'
  | 'syncing'
  | 'partial'
  | 'indexed'
  | 'failed';

export type LibraryMappingStatus = 'mapped' | 'ignored' | 'unmapped';

export interface LibrarySyncState {
  id: string;
  upstream_id: string;
  upstream_library_id: string;
  status: 'unindexed' | 'syncing' | 'completed' | 'partial' | 'failed' | string;
  sync_mode: 'on_demand' | 'indexed' | string;
  indexed_items: number;
  total_upstream_items: number;
  progress_percent: number;
  last_sync_started_at?: string | null;
  last_sync_completed_at?: string | null;
  last_incremental_at?: string | null;
  last_error: string;
  updated_at?: string;
}

export interface MappedLibraryView {
  upstream_id: string;
  upstream_name: string;
  upstream_library_id: string;
  name: string;
  collection_type: string;
  mapping_source: 'auto' | 'manual' | string;
  confidence: number;
  sync_state?: LibrarySyncState | null;
}

export interface UnmappedLibraryView {
  upstream_id: string;
  upstream_name: string;
  upstream_library_id: string;
  name: string;
  collection_type: string;
  item_count_reported: number;
  suggested_virtual_library_id: string;
  suggested_virtual_library_name?: string;
  suggestion_confidence: number;
  suggestion_reason: string;
  last_seen_at: string;
  sync_state?: LibrarySyncState | null;
}

export interface VirtualLibraryOverview {
  id: string;
  slug: string;
  name: string;
  collection_type: string;
  media_category: string;
  icon: string;
  sort_order: number;
  enabled: boolean;
  hidden: boolean;
  is_system: boolean;
  allowed_user_ids_json: string;
  allowed_user_ids: string[];
  image_tags_json: string;
  mappings: MappedLibraryView[];
  mapped_count: number;
  total_mapped_items: number;
  deduped_items: number;
  index_status: LibraryIndexStatus;
  sync_progress: number;
  last_synced_at?: string | null;
  created_at?: string;
  updated_at?: string;
}

export interface LibrariesAdminOverview {
  virtual_libraries: VirtualLibraryOverview[];
  unmapped_libraries: UnmappedLibraryView[];
  ignored_libraries: MappedLibraryView[];
}

export interface UpstreamLibraryDetail {
  upstream_id: string;
  upstream_library_id: string;
  name: string;
  collection_type: string;
  item_count_reported: number;
  status: LibraryMappingStatus;
  virtual_library_id?: string;
  virtual_library_name?: string;
  mapping_source?: string;
  suggested_virtual_library_id?: string;
  suggested_virtual_library_name?: string;
  suggestion_confidence: number;
  suggestion_reason?: string;
  sync_state?: LibrarySyncState | null;
}

export interface DiscoverResult {
  upstream_id: string;
  upstream_name: string;
  discovered: number;
  auto_mapped: number;
  error?: string;
}

export interface CreateVirtualLibraryPayload {
  name: string;
  collection_type: string;
  media_category: string;
  icon: string;
  enabled: boolean;
  hidden: boolean;
  allowed_user_ids: string[];
}

export interface UpdateVirtualLibraryPayload {
  name?: string;
  collection_type?: string;
  media_category?: string;
  icon?: string;
  enabled?: boolean;
  hidden?: boolean;
  sort_order?: number;
  allowed_user_ids?: string[];
}

export interface LibraryMappingItemPayload {
  upstream_id: string;
  upstream_library_id: string;
  status: LibraryMappingStatus;
  virtual_library_id?: string | null;
}

export type AggregatedSourceStatus =
  | 'auto_primary'
  | 'standby'
  | 'quota_full'
  | 'offline'
  | 'unavailable';

export interface AggregatedMediaSourceSpec {
  id: string;
  container: string;
  video_codec: string;
  audio_codec: string;
  width: number;
  height: number;
  hdr_format: string;
  bitrate: number;
  size_bytes: number;
  edition_tag: string;
  subtitle_count: number;
  quality_label: string;
}

export interface AggregatedUpstreamSourceView {
  upstream_id: string;
  upstream_name: string;
  upstream_item_id: string;
  upstream_library_id: string;
  virtual_library_id: string;
  virtual_library_name: string;
  match_method: string;
  match_confidence: number;
  status: AggregatedSourceStatus;
  status_reason?: string;
  score: number;
  priority: number;
  latency_ms: number;
  health_status: string;
  active_sessions: number;
  max_sessions: number;
  probed: boolean;
  quality_label: string;
  media_sources: AggregatedMediaSourceSpec[];
}

export interface AggregatedMediaItemView {
  id: string;
  item_type: string;
  title: string;
  original_title: string;
  production_year: number;
  tmdb_id: string;
  imdb_id: string;
  tvdb_id: string;
  edition_tag: string;
  has_poster: boolean;
  virtual_library_id: string;
  virtual_library_name: string;
  upstream_count: number;
  source_count: number;
  probed_count: number;
  decision_reason: string;
  sources: AggregatedUpstreamSourceView[];
}

export interface AggregatedMediaResponse {
  items: AggregatedMediaItemView[];
  total: number;
  multi_source_total: number;
  quota_scope: 'local_tracked' | string;
}

// Unified Personal Space Media State Contract (adapted from existing WatchHistoryItemView API)
export type WatchMediaSort = 'recent' | 'title' | 'year' | 'progress';
export type WatchViewMode = 'grid' | 'list';
export type WatchTimelineBucket = 'today' | 'yesterday' | 'this_week' | 'earlier';
export type DeviceCategory = 'tv' | 'mobile' | 'tablet' | 'desktop' | 'web' | 'generic';

export interface MediaWatchItem {
  gatewayItemId: string;
  title: string;
  originalTitle?: string;
  seriesId?: string;
  seriesName?: string;
  seasonNumber?: number;
  episodeNumber?: number;
  year?: number;
  mediaType: string;
  posterUrl: string | null;
  backdropUrl: string | null;
  positionTicks: number;
  runtimeTicks: number;
  playedPercentage: number;
  played: boolean;
  isFavorite: boolean;
  playCount: number;
  hasHistory: boolean;
  lastPlayedAt: string | null;
  favoritedAt: string | null;
  upstreamId?: string;
  upstreamName?: string;
  hasPoster: boolean;
  raw: WatchHistoryItemView;
}

export interface NormalizedAuthorizedUpstream {
  key: string;
  upstreamId: string;
  name: string;
  status: string;
  accessMode: string;
  canPlayback: boolean;
  enabled: boolean;
  latencyMs: number;
  accountLabel: string;
}

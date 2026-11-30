package storage

import "time"

type User struct {
	ID                    string     `json:"id"`
	Username              string     `json:"username"`
	DisplayName           string     `json:"display_name"`
	PasswordHash          string     `json:"-"`
	Role                  string     `json:"role"`
	AuthMode              string     `json:"auth_mode"`
	Enabled               bool       `json:"enabled"`
	ExpiresAt             *time.Time `json:"expires_at,omitempty"`
	MaxConcurrentSessions int        `json:"max_concurrent_sessions"`
	MaxDevices            int        `json:"max_devices"`
	BandwidthLimitBPS     int64      `json:"bandwidth_limit_bps"`
	TrafficLimitBytes     int64      `json:"traffic_limit_bytes"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

type UserToken struct {
	ID             string     `json:"id"`
	UserID         string     `json:"user_id"`
	DeviceID       *string    `json:"device_id,omitempty"`
	TokenHash      string     `json:"-"`
	TokenType      string     `json:"token_type"`
	Label          string     `json:"label"`
	OIDCSessionKey string     `json:"-"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

type UserOIDCIdentity struct {
	ID                string     `json:"id"`
	UserID            string     `json:"user_id"`
	Issuer            string     `json:"issuer"`
	Subject           string     `json:"subject"`
	IssuerSubjectHash string     `json:"-"`
	DisplayName       string     `json:"display_name,omitempty"`
	PreferredUsername string     `json:"preferred_username,omitempty"`
	DisplayEmail      string     `json:"display_email,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type OIDCAuthTransaction struct {
	StateHash          string
	Purpose            string // login | bind_init | bind
	BrowserBindingHash string
	ClientChallenge    string
	NonceHash          string
	PKCEVerifierEnc    string
	UserID             string
	RedirectURI        string
	ReturnTo           string
	ExpiresAt          time.Time
	CreatedAt          time.Time
}

type OIDCExchangeCode struct {
	CodeHash           string
	Purpose            string // login | bind
	BrowserBindingHash string
	ClientChallenge    string
	UserID             string
	Issuer             string
	Subject            string
	DisplayName        string
	PreferredUsername  string
	DisplayEmail       string
	OIDCSessionKey     string
	ReturnTo           string
	ExpiresAt          time.Time
	CreatedAt          time.Time
}

type Device struct {
	ID               string    `json:"id"`
	UserID           string    `json:"user_id"`
	Username         string    `json:"username,omitempty"`
	ClientDeviceID   string    `json:"client_device_id"`
	DeviceName       string    `json:"device_name"`
	ClientName       string    `json:"client_name"`
	ClientVersion    string    `json:"client_version"`
	UserAgent        string    `json:"user_agent"`
	CapabilitiesJSON string    `json:"capabilities_json"`
	FirstSeenAt      time.Time `json:"first_seen_at"`
	LastSeenAt       time.Time `json:"last_seen_at"`
	LastRealIP       string    `json:"last_real_ip"`
	LastInboundIP    string    `json:"last_inbound_ip"`
	IsBlocked        bool      `json:"is_blocked"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// UpstreamRole describes an upstream server's participation in Single Catalog · Multi-Source Playback.
type UpstreamRole struct {
	PrimaryCatalog  bool `json:"primary_catalog"`
	SearchEnabled   bool `json:"search_enabled"`
	PlaybackEnabled bool `json:"playback_enabled"`
}

type Upstream struct {
	ID                       string     `json:"id"`
	Name                     string     `json:"name"`
	BaseURL                  string     `json:"base_url"`
	Enabled                  bool       `json:"enabled"`
	Priority                 int        `json:"priority"`
	PrimaryCatalog           bool       `json:"primary_catalog"`
	SearchEnabled            bool       `json:"search_enabled"`
	PlaybackEnabled          bool       `json:"playback_enabled"`
	RolesExplicit            bool       `json:"-"` // internal flag so zero-value struct defaults search/playback=true unless explicitly set
	ClientIPMode             string     `json:"client_ip_mode"`
	ForwardRealIP         bool       `json:"forward_real_ip"`
	IPForwardStatus       string     `json:"ip_forward_status"`
	IPForwardVerifiedAt   *time.Time `json:"ip_forward_verified_at,omitempty"`
	LastObservedIP        string     `json:"last_observed_ip"`
	AllowPrivateCIDRsJSON string     `json:"allow_private_cidrs_json"`
	CustomHeadersJSON     string     `json:"custom_headers_json"`
	OutboundProxyURL      string     `json:"outbound_proxy_url"`
	ClientIdentityJSON    string     `json:"client_identity_json"`
	ConnectTimeoutMS      int        `json:"connect_timeout_ms"`
	RequestTimeoutMS      int        `json:"request_timeout_ms"`
	RateLimitRPS          float64    `json:"rate_limit_rps"`
	MaxPlaybackSessions   int        `json:"max_playback_sessions"`
	MaxDevices            int        `json:"max_devices"`
	MaxOnlineDevices      int        `json:"max_online_devices"`
	BandwidthLimitBPS     int64      `json:"bandwidth_limit_bps"`
	TrafficLimitBytes     int64      `json:"traffic_limit_bytes"`
	LibraryScopeJSON      string     `json:"library_scope_json"`
	AllowAutoSchedule        bool       `json:"allow_auto_schedule"`
	AllowFullSync            bool       `json:"allow_full_sync"`
	TransportMode            string     `json:"transport_mode"` // inherit | auto | redirect | proxy
	AllowDirectRedirect      bool       `json:"allow_direct_redirect"`
	AllowTokenRedirect       bool       `json:"allow_token_redirect"`
	DirectRedirectStatus     string     `json:"direct_redirect_status"` // supported | unsupported | conditional | unknown | failed
	DirectCDNDetected        bool       `json:"direct_cdn_detected"`
	DirectIPBound            bool       `json:"direct_ip_bound"`
	DirectRequiresAuthHeader bool       `json:"direct_requires_auth_header"`
	DirectRangeSupported     bool       `json:"direct_range_supported"`
	DirectLastCheckedAt      *time.Time `json:"direct_last_checked_at,omitempty"`
	DirectCheckExpiresAt     *time.Time `json:"direct_check_expires_at,omitempty"`
	DirectLastResult         string     `json:"direct_last_result"`
	DirectFailReason         string     `json:"direct_fail_reason"`
	ProxyFallbackReason      string     `json:"proxy_fallback_reason"`
	LastSuccessTransportMode string     `json:"last_success_transport_mode"` // direct | cdn_redirect | proxy
	ServerID                 string     `json:"server_id"`
	ServerVersion            string     `json:"server_version"`
	CreatedAt                time.Time  `json:"created_at"`
	UpdatedAt                time.Time  `json:"updated_at"`
}

func (u Upstream) Role() UpstreamRole {
	return UpstreamRole{
		PrimaryCatalog:  u.PrimaryCatalog,
		SearchEnabled:   u.SearchEnabled,
		PlaybackEnabled: u.PlaybackEnabled,
	}
}

type UpstreamTransportCheck struct {
	ID                   string     `json:"id"`
	UpstreamID           string     `json:"upstream_id"`
	Status               string     `json:"status"` // supported | unsupported | conditional | unknown | failed
	TestedItemID         string     `json:"tested_item_id"`
	TestedItemTitle      string     `json:"tested_item_title"`
	InitialStatusCode    int        `json:"initial_status_code"`
	RedirectHops         int        `json:"redirect_hops"`
	HasCDNRedirect       bool       `json:"has_cdn_redirect"`
	SafeRedirectURL      bool       `json:"safe_redirect_url"`
	RequiresAuthHeader   bool       `json:"requires_auth_header"`
	ContainsLongTermCred bool       `json:"contains_long_term_cred"`
	IPBoundSuspected     bool       `json:"ip_bound_suspected"`
	RangeSupported       bool       `json:"range_supported"`
	RangeStatusCode      int        `json:"range_status_code"`
	RecommendedMode      string     `json:"recommended_mode"`
	FailureReason        string     `json:"failure_reason"`
	FallbackReason       string     `json:"fallback_reason"`
	DetailsJSON          string     `json:"details_json"`
	CheckedAt            time.Time  `json:"checked_at"`
	ExpiresAt            *time.Time `json:"expires_at,omitempty"`
}

type UpstreamEndpoint struct {
	ID            string    `json:"id"`
	UpstreamID    string    `json:"upstream_id"`
	URL           string    `json:"url"`
	IsPrimary     bool      `json:"is_primary"`
	Priority      int       `json:"priority"`
	Enabled       bool      `json:"enabled"`
	LastLatencyMS int       `json:"last_latency_ms"`
	LastStatus    string    `json:"last_status"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type UpstreamAccount struct {
	ID                  string     `json:"id"`
	UpstreamID          string     `json:"upstream_id"`
	Label               string     `json:"label"`
	AuthMode            string     `json:"auth_mode"`
	OwnerUserID         *string    `json:"owner_user_id,omitempty"`
	UpstreamUserID      string     `json:"upstream_user_id"`
	UpstreamUsername    string     `json:"upstream_username"`
	Enabled             bool       `json:"enabled"`
	MaxPlaybackSessions int        `json:"max_playback_sessions"`
	MaxDevices          int        `json:"max_devices"`
	MaxOnlineDevices    int        `json:"max_online_devices"`
	BandwidthLimitBPS   int64      `json:"bandwidth_limit_bps"`
	TrafficLimitBytes   int64      `json:"traffic_limit_bytes"`
	Status              string     `json:"status"`
	LastAuthAt          *time.Time `json:"last_auth_at,omitempty"`
	LastError           string     `json:"last_error"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type UpstreamCredential struct {
	ID                   string     `json:"id"`
	UpstreamAccountID    string     `json:"upstream_account_id"`
	EncryptedPassword    string     `json:"-"`
	EncryptedAccessToken string     `json:"-"`
	KeyVersion           int        `json:"key_version"`
	TokenExpiresAt       *time.Time `json:"token_expires_at,omitempty"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

type UpstreamHealth struct {
	ID                   string     `json:"id"`
	UpstreamID           string     `json:"upstream_id"`
	Status               string     `json:"status"`
	LatencyMS            int        `json:"latency_ms"`
	APILatencyMS         int        `json:"api_latency_ms"`
	MediaTTFBMS          int        `json:"media_ttfb_ms"`
	PlaybackSuccessCount int        `json:"playback_success_count"`
	PlaybackFailureCount int        `json:"playback_failure_count"`
	LastCheckAt          *time.Time `json:"last_check_at,omitempty"`
	LastSuccessAt        *time.Time `json:"last_success_at,omitempty"`
	LastErrorCode        string     `json:"last_error_code"`
	LastErrorMessage     string     `json:"last_error_message"`
	ConsecutiveFailures  int        `json:"consecutive_failures"`
	MovieCount           int        `json:"movie_count"`
	SeriesCount          int        `json:"series_count"`
	RangeSupported       bool       `json:"range_supported"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

type UserPermission struct {
	ID                   string    `json:"id"`
	UserID               string    `json:"user_id"`
	UpstreamID           string    `json:"upstream_id"`
	UpstreamAccountID    string    `json:"upstream_account_id"`
	AccessMode           string    `json:"access_mode"`
	AllowedLibrariesJSON string    `json:"allowed_libraries_json"`
	CanPlayback          bool      `json:"can_playback"`
	CanDownload          bool      `json:"can_download"`
	Enabled              bool      `json:"enabled"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

type AuthorizedUpstream struct {
	Permission UserPermission
	Upstream   Upstream
	Account    UpstreamAccount
	Credential UpstreamCredential
	Health     UpstreamHealth
}

type DeviceAuthorization struct {
	ID                    string     `json:"id"`
	DeviceID              string     `json:"device_id"`
	UpstreamID            string     `json:"upstream_id"`
	UpstreamAccountID     string     `json:"upstream_account_id"`
	UpstreamDeviceID      string     `json:"upstream_device_id"`
	UpstreamClientName    string     `json:"upstream_client_name"`
	UpstreamDeviceName    string     `json:"upstream_device_name"`
	UpstreamClientVersion string     `json:"upstream_client_version"`
	EncryptedAccessToken  string     `json:"-"`
	Status                string     `json:"status"`
	LastVerifiedAt        *time.Time `json:"last_verified_at,omitempty"`
	LastError             string     `json:"last_error"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

type VirtualItem struct {
	ID              string    `json:"id"`
	ItemType        string    `json:"item_type"`
	MediaType       string    `json:"media_type"`
	Title           string    `json:"title"`
	OriginalTitle   string    `json:"original_title"`
	SortName        string    `json:"sort_name"`
	ProductionYear  int       `json:"production_year"`
	RuntimeTicks    int64     `json:"runtime_ticks"`
	DateCreated     string    `json:"date_created"`
	PremiereDate    string    `json:"premiere_date"`
	CommunityRating float64   `json:"community_rating"`
	EditionTag      string    `json:"edition_tag"`
	Overview        string    `json:"overview"`
	ImageTagsJSON   string    `json:"image_tags_json"`
	TMDBID          string    `json:"tmdb_id"`
	IMDbID          string    `json:"imdb_id"`
	TVDBID          string    `json:"tvdb_id"`
	ParentVirtualID string    `json:"parent_virtual_id"`
	SeriesVirtualID string    `json:"series_virtual_id"`
	SeasonVirtualID string    `json:"season_virtual_id"`
	SeasonNumber    int       `json:"season_number"`
	EpisodeNumber   int       `json:"episode_number"`
	MetadataJSON    string    `json:"metadata_json"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

type ItemMapping struct {
	ID                string     `json:"id"`
	VirtualItemID     string     `json:"virtual_item_id"`
	UpstreamID        string     `json:"upstream_id"`
	UpstreamItemID    string     `json:"upstream_item_id"`
	UpstreamLibraryID string     `json:"upstream_library_id"`
	ItemType          string     `json:"item_type"`
	DateCreated       string     `json:"date_created"`
	PremiereDate      string     `json:"premiere_date"`
	SortName          string     `json:"sort_name"`
	ImageTagsJSON     string     `json:"image_tags_json"`
	MatchConfidence   float64    `json:"match_confidence"`
	MatchMethod       string     `json:"match_method"`
	ManualOverride    bool       `json:"manual_override"`
	LastSyncedAt      *time.Time `json:"last_synced_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

type VirtualLibrary struct {
	ID                 string    `json:"id"`
	Slug               string    `json:"slug"`
	Name               string    `json:"name"`
	CollectionType     string    `json:"collection_type"`
	MediaCategory      string    `json:"media_category"`
	Icon               string    `json:"icon"`
	SortOrder          int       `json:"sort_order"`
	Enabled            bool      `json:"enabled"`
	Hidden             bool      `json:"hidden"`
	IsSystem           bool      `json:"is_system"`
	AllowedUserIDsJSON string    `json:"allowed_user_ids_json"`
	ImageTagsJSON      string    `json:"image_tags_json"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

type UpstreamLibrary struct {
	ID                        string    `json:"id"`
	UpstreamID                string    `json:"upstream_id"`
	UpstreamName              string    `json:"upstream_name,omitempty"`
	UpstreamLibraryID         string    `json:"upstream_library_id"`
	Name                      string    `json:"name"`
	CollectionType            string    `json:"collection_type"`
	ItemType                  string    `json:"item_type"`
	SuggestedVirtualLibraryID string    `json:"suggested_virtual_library_id"`
	SuggestionConfidence      float64   `json:"suggestion_confidence"`
	SuggestionReason          string    `json:"suggestion_reason"`
	ItemCountReported         int       `json:"item_count_reported"`
	LastSeenAt                time.Time `json:"last_seen_at"`
	CreatedAt                 time.Time `json:"created_at"`
	UpdatedAt                 time.Time `json:"updated_at"`
}

type LibraryMapping struct {
	ID                string    `json:"id"`
	UpstreamID        string    `json:"upstream_id"`
	UpstreamName      string    `json:"upstream_name,omitempty"`
	UpstreamLibraryID string    `json:"upstream_library_id"`
	UpstreamLibName   string    `json:"upstream_library_name,omitempty"`
	CollectionType    string    `json:"collection_type,omitempty"`
	VirtualLibraryID  *string   `json:"virtual_library_id,omitempty"`
	Status            string    `json:"status"` // mapped | ignored
	MappingSource     string    `json:"mapping_source"` // auto | manual
	Confidence        float64   `json:"confidence"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type LibrarySyncState struct {
	ID                  string     `json:"id"`
	UpstreamID          string     `json:"upstream_id"`
	UpstreamLibraryID   string     `json:"upstream_library_id"`
	Status              string     `json:"status"` // idle | on_demand | syncing | completed | partial | failed
	SyncMode            string     `json:"sync_mode"` // on_demand | indexed
	IndexedItems        int        `json:"indexed_items"`
	TotalUpstreamItems  int        `json:"total_upstream_items"`
	ProgressPercent     float64    `json:"progress_percent"`
	LastSyncStartedAt   *time.Time `json:"last_sync_started_at,omitempty"`
	LastSyncCompletedAt *time.Time `json:"last_sync_completed_at,omitempty"`
	LastIncrementalAt   *time.Time `json:"last_incremental_at,omitempty"`
	LastError           string     `json:"last_error"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

type UpstreamLibraryPair struct {
	UpstreamID        string
	UpstreamLibraryID string
}

type VirtualLibraryItemCounts struct {
	TotalMappedItems int `json:"total_mapped_items"`
	DedupedItems     int `json:"deduped_items"`
}

type IndexedQueryParams struct {
	AllowedPairs   []UpstreamLibraryPair
	ItemTypes      []string
	ExcludeTypes   []string
	UserID         string
	IsFavoriteOnly bool
	SearchTerm     string
	NameStartsWith string
	Years          []int
	VirtualIDs     []string
	SeriesVID      string
	SeasonVID      string
	SortBy         string
	SortDescending bool
	StartIndex     int
	Limit          int
}

type IndexedQueryResult struct {
	Items            []VirtualItem
	TotalRecordCount int
}

type MediaSourceRecord struct {
	ID                    string    `json:"id"`
	VirtualItemID         string    `json:"virtual_item_id"`
	UpstreamID            string    `json:"upstream_id"`
	UpstreamItemID        string    `json:"upstream_item_id"`
	UpstreamMediaSourceID string    `json:"upstream_media_source_id"`
	Container             string    `json:"container"`
	Protocol              string    `json:"protocol"`
	Bitrate               int64     `json:"bitrate"`
	SizeBytes             int64     `json:"size_bytes"`
	Width                 int       `json:"width"`
	Height                int       `json:"height"`
	VideoCodec            string    `json:"video_codec"`
	HDRFormat             string    `json:"hdr_format"`
	AudioCodec            string    `json:"audio_codec"`
	AudioTracks           int       `json:"audio_tracks"`
	SubtitleCount         int       `json:"subtitle_count"`
	SupportsDirectPlay    bool      `json:"supports_direct_play"`
	EditionTag            string    `json:"edition_tag"`
	RawSourceJSON         string    `json:"raw_source_json"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type PlaybackSession struct {
	ID                    string     `json:"id"`
	UserID                string     `json:"user_id"`
	Username              string     `json:"username,omitempty"`
	DeviceID              string     `json:"device_id"`
	DeviceName            string     `json:"device_name,omitempty"`
	ClientName            string     `json:"client_name,omitempty"`
	VirtualItemID         string     `json:"virtual_item_id"`
	VirtualMediaSourceID  string     `json:"virtual_media_source_id"`
	UpstreamID            string     `json:"upstream_id"`
	UpstreamName          string     `json:"upstream_name,omitempty"`
	UpstreamAccountID     string     `json:"upstream_account_id"`
	UpstreamItemID        string     `json:"upstream_item_id"`
	UpstreamMediaSourceID string     `json:"upstream_media_source_id"`
	UpstreamPlaySessionID string     `json:"upstream_play_session_id"`
	StreamContainer       string     `json:"stream_container"`
	ItemTitle             string     `json:"item_title"`
	State                 string     `json:"state"`
	PlayMethod            string     `json:"play_method"`
	PositionTicks         int64      `json:"position_ticks"`
	RuntimeTicks          int64      `json:"runtime_ticks"`
	Bitrate               int64      `json:"bitrate"`
	ClientRealIP          string     `json:"client_real_ip"`
	RelayInboundIP        string     `json:"relay_inbound_ip"`
	RelayOutboundIP       string     `json:"relay_outbound_ip"`
	ForwardedClientIP     string     `json:"forwarded_client_ip"`
	IPForwardStatus       string     `json:"ip_forward_status"`
	RouteReason           string     `json:"route_reason"`
	TransportMode         string     `json:"transport_mode"`   // direct | cdn_redirect | proxy
	TransportReason       string     `json:"transport_reason"`
	FallbackReason        string     `json:"fallback_reason"`
	BytesSent             int64      `json:"bytes_sent"`
	StartedAt             time.Time  `json:"started_at"`
	LastHeartbeatAt       time.Time  `json:"last_heartbeat_at"`
	EndedAt               *time.Time `json:"ended_at,omitempty"`
}

type PlaybackHistory struct {
	ID                   string     `json:"id"`
	UserID               string     `json:"user_id"`
	VirtualItemID        string     `json:"virtual_item_id"`
	PositionTicks        int64      `json:"position_ticks"`
	RuntimeTicks         int64      `json:"runtime_ticks"`
	Played               bool       `json:"played"`
	PlayCount            int        `json:"play_count"`
	LastPlayedAt         time.Time  `json:"last_played_at"`
	LastUpstreamID       string     `json:"last_upstream_id,omitempty"`
	LastMediaSourceID    string     `json:"last_media_source_id,omitempty"`
	LastSessionID        string     `json:"last_session_id,omitempty"`
	LastDeviceID         string     `json:"last_device_id,omitempty"`
	LastEditionTag       string     `json:"last_edition_tag,omitempty"`
	LastEventAt          *time.Time `json:"last_event_at,omitempty"`
	PlayCountedSessionID string     `json:"-"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

type TrafficRecord struct {
	ID                string    `json:"id"`
	BucketStart       time.Time `json:"bucket_start"`
	UserID            string    `json:"user_id"`
	UpstreamID        string    `json:"upstream_id"`
	UpstreamAccountID string    `json:"upstream_account_id"`
	BytesIn           int64     `json:"bytes_in"`
	BytesOut          int64     `json:"bytes_out"`
	RequestsCount     int64     `json:"requests_count"`
	PeakBPS           int64     `json:"peak_bps"`
	CreatedAt         time.Time `json:"created_at"`
}

type AuditLog struct {
	ID             string    `json:"id"`
	Category       string    `json:"category"`
	Level          string    `json:"level"`
	ActorUserID    string    `json:"actor_user_id"`
	UpstreamID     string    `json:"upstream_id"`
	ClientIPMasked string    `json:"client_ip_masked"`
	Action         string    `json:"action"`
	Message        string    `json:"message"`
	DetailsJSON    string    `json:"details_json"`
	CreatedAt      time.Time `json:"created_at"`
}

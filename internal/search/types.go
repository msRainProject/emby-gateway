package search

import (
	"context"
	"net/url"
	"time"

	"relay/internal/config"
	"relay/internal/storage"
)

// Policy holds runtime-tunable parameters for federated search.
type Policy struct {
	Mode                  string `json:"mode"`
	MaxConcurrency        int    `json:"max_concurrency"`
	UpstreamTimeoutMS     int    `json:"upstream_timeout_ms"`
	GracePeriodMS         int    `json:"grace_period_ms"`
	TotalTimeoutMS        int    `json:"total_timeout_ms"`
	CacheTTLSeconds       int    `json:"cache_ttl_seconds"`
	MaxResultsPerUpstream int    `json:"max_results_per_upstream"`
	BackgroundCompletion  bool   `json:"background_completion"`
	Deduplication         bool   `json:"deduplication"`
	FullLibraryScan       bool   `json:"full_library_scan"`
}

// DefaultPolicy returns Relay's recommended federated search defaults.
func DefaultPolicy() Policy {
	return PolicyFromConfig(config.Default().Search)
}

// PolicyFromConfig converts static YAML SearchConfig into a runtime Policy.
func PolicyFromConfig(cfg config.SearchConfig) Policy {
	return NormalizePolicy(Policy{
		Mode:                  cfg.Mode,
		MaxConcurrency:        cfg.MaxConcurrency,
		UpstreamTimeoutMS:     cfg.UpstreamTimeoutMS,
		GracePeriodMS:         cfg.GracePeriodMS,
		TotalTimeoutMS:        cfg.TotalTimeoutMS,
		CacheTTLSeconds:       cfg.CacheTTLSeconds,
		MaxResultsPerUpstream: cfg.MaxResultsPerUpstream,
		BackgroundCompletion:  cfg.BackgroundCompletion,
		Deduplication:         cfg.Deduplication,
		FullLibraryScan:       cfg.FullLibraryScan,
	})
}

// NormalizePolicy clamps all policy bounds to safe runtime ranges.
func NormalizePolicy(p Policy) Policy {
	if p.Mode == "" {
		p.Mode = "federated"
	}
	if p.MaxConcurrency <= 0 {
		p.MaxConcurrency = 8
	}
	if p.MaxConcurrency > 32 {
		p.MaxConcurrency = 32
	}
	if p.UpstreamTimeoutMS <= 0 {
		p.UpstreamTimeoutMS = 5000
	}
	if p.UpstreamTimeoutMS < 500 {
		p.UpstreamTimeoutMS = 500
	}
	if p.UpstreamTimeoutMS > 30000 {
		p.UpstreamTimeoutMS = 30000
	}
	if p.GracePeriodMS < 0 {
		p.GracePeriodMS = 0
	}
	if p.GracePeriodMS > 10000 {
		p.GracePeriodMS = 10000
	}
	if p.TotalTimeoutMS <= 0 {
		p.TotalTimeoutMS = 6000
	}
	if p.TotalTimeoutMS < p.UpstreamTimeoutMS {
		p.TotalTimeoutMS = p.UpstreamTimeoutMS
	}
	if p.TotalTimeoutMS > 30000 {
		p.TotalTimeoutMS = 30000
	}
	if p.CacheTTLSeconds < 0 {
		p.CacheTTLSeconds = 0
	}
	if p.CacheTTLSeconds > 600 {
		p.CacheTTLSeconds = 600
	}
	if p.MaxResultsPerUpstream <= 0 {
		p.MaxResultsPerUpstream = 50
	}
	if p.MaxResultsPerUpstream < 10 {
		p.MaxResultsPerUpstream = 10
	}
	if p.MaxResultsPerUpstream > 200 {
		p.MaxResultsPerUpstream = 200
	}
	return p
}

// Request describes a federated search invocation from Emby API or Admin Diagnostics.
type Request struct {
	UserID             string
	ScopeFingerprint   string // Captures authorized upstreams, accounts, library scopes & mapping epoch
	Query              string
	Mode               string // "items" | "hints"
	ItemTypes          []string
	ExcludeItemTypes   []string
	ParentVirtualLibID string
	SortBy             string
	SortDescending     bool
	StartIndex         int
	Limit              int
	ServerID           string
	ExtraFilterKey     string // Canonicalized extra query params affecting results (Years, Genres, etc.)
	BypassCache              bool
	IncludeDiagnostics       bool
	StripMediaSourcesFromDTO bool
	// DeniedLibraryKeys optionally contains "<upstreamID>:<upstreamLibraryID>" pairs that must
	// never be exposed to this user if encountered in existing SQLite mappings.
	DeniedLibraryKeys map[string]struct{}
	// PostProcessItem overlays per-user playback/favorite UserData on returned DTOs.
	PostProcessItem func(ctx context.Context, item map[string]any, authMode string)
}

// Target represents one authorized upstream search leg executed by the Coordinator.
type Target struct {
	Index             int
	Upstream          storage.Upstream
	Account           storage.UpstreamAccount
	UpstreamLibraryID string // Empty means whole-upstream search (1 request per upstream)
	VirtualLibraryID  string
	AuthorizedScope   string
	Execute           func(ctx context.Context, fetchLimit int) (TargetResponse, error)
}

// TargetResponse captures raw upstream search output before canonical deduplication.
type TargetResponse struct {
	RawItems      []map[string]any
	ReportedTotal int
	QueryUsed     url.Values
}

// SourceReference separates a playable upstream media reference from canonical VirtualMedia.
type SourceReference struct {
	UpstreamID            string  `json:"upstream_id"`
	UpstreamName          string  `json:"upstream_name"`
	UpstreamItemID        string  `json:"upstream_item_id"`
	UpstreamLibraryID     string  `json:"upstream_library_id,omitempty"`
	UpstreamMediaSourceID string  `json:"upstream_media_source_id,omitempty"`
	EditionTag            string  `json:"edition_tag,omitempty"`
	Resolution            string  `json:"resolution,omitempty"`
	VideoCodec            string  `json:"video_codec,omitempty"`
	HDRFormat             string  `json:"hdr_format,omitempty"`
	AudioCodec            string  `json:"audio_codec,omitempty"`
	Available             bool    `json:"available"`
	AuthorizedScope       string  `json:"authorized_scope,omitempty"`
	AuthMode              string  `json:"-"`
	MatchMethod           string  `json:"match_method,omitempty"`
	MatchReason           string  `json:"match_reason,omitempty"`
	MatchConfidence       float64 `json:"match_confidence,omitempty"`
}

// VirtualMedia represents one deduplicated canonical work aggregated across 1..N upstream sources.
type VirtualMedia struct {
	VirtualItemID   string            `json:"virtual_item_id"`
	ItemType        string            `json:"item_type"`
	MediaType       string            `json:"media_type,omitempty"`
	Title           string            `json:"title"`
	OriginalTitle   string            `json:"original_title,omitempty"`
	SortName        string            `json:"sort_name,omitempty"`
	ProductionYear  int               `json:"production_year,omitempty"`
	RuntimeTicks    int64             `json:"runtime_ticks,omitempty"`
	DateCreated     string            `json:"date_created,omitempty"`
	PremiereDate    string            `json:"premiere_date,omitempty"`
	CommunityRating float64           `json:"community_rating,omitempty"`
	EditionTag      string            `json:"edition_tag,omitempty"`
	Overview        string            `json:"overview,omitempty"`
	TMDBID          string            `json:"tmdb_id,omitempty"`
	IMDbID          string            `json:"imdb_id,omitempty"`
	TVDBID          string            `json:"tvdb_id,omitempty"`
	SeriesVirtualID string            `json:"series_virtual_id,omitempty"`
	SeasonNumber    int               `json:"season_number,omitempty"`
	EpisodeNumber   int               `json:"episode_number,omitempty"`
	EpisodeEnd      int               `json:"episode_end,omitempty"`
	RelevanceScore  int               `json:"relevance_score"`
	MatchBasis      string            `json:"match_basis,omitempty"`
	Sources         []SourceReference `json:"sources"`
	PrimaryAuthMode string            `json:"-"`
	DTO             map[string]any    `json:"-"`
}

// UpstreamDiagnostic records real per-upstream timing, counts, and status for one search.
type UpstreamDiagnostic struct {
	UpstreamID        string `json:"upstream_id"`
	UpstreamName      string `json:"upstream_name"`
	UpstreamLibraryID string `json:"upstream_library_id,omitempty"`
	Status            string `json:"status"` // ok | empty | timeout | error | skipped_cooldown | pending_background
	LatencyMS         int64  `json:"latency_ms"`
	ResultCount       int    `json:"result_count"`
	ReportedTotal     int    `json:"reported_total,omitempty"`
	Error             string `json:"error,omitempty"`
	CompletedInBg     bool   `json:"completed_in_background,omitempty"`
}

// DiagnosticItem summarizes one deduplicated result and its cross-upstream merge basis.
type DiagnosticItem struct {
	VirtualItemID  string            `json:"virtual_item_id"`
	Title          string            `json:"title"`
	OriginalTitle  string            `json:"original_title,omitempty"`
	ItemType       string            `json:"item_type"`
	ProductionYear int               `json:"production_year,omitempty"`
	TMDBID         string            `json:"tmdb_id,omitempty"`
	IMDbID         string            `json:"imdb_id,omitempty"`
	TVDBID         string            `json:"tvdb_id,omitempty"`
	RelevanceScore int               `json:"relevance_score"`
	SourceCount    int               `json:"source_count"`
	MatchBasis     string            `json:"match_basis"`
	Sources        []SourceReference `json:"sources"`
}

// DiagnosticReport provides real-time observability for Admin Search Diagnostics.
type DiagnosticReport struct {
	Query               string               `json:"query"`
	NormalizedQuery     string               `json:"normalized_query"`
	Mode                string               `json:"mode"`
	CacheHit            bool                 `json:"cache_hit"`
	FirstResponseMS     int64                `json:"first_response_ms"`
	TotalElapsedMS      int64                `json:"total_elapsed_ms"`
	GraceTriggered      bool                 `json:"grace_triggered"`
	BackgroundPending   bool                 `json:"background_pending"`
	BackgroundCompleted bool                 `json:"background_completed"`
	Complete            bool                 `json:"complete"`
	Truncated           bool                 `json:"truncated"`
	DeduplicationOn     bool                 `json:"deduplication_enabled"`
	RawCount            int                  `json:"raw_count"`
	DedupedCount        int                  `json:"deduped_count"`
	MultiSourceCount    int                  `json:"multi_source_count"`
	TotalRecordCount    int                  `json:"total_record_count"`
	FetchLimitPerSource int                  `json:"fetch_limit_per_source"`
	Upstreams           []UpstreamDiagnostic `json:"upstreams"`
	Items               []DiagnosticItem     `json:"items"`
	ExecutedAt          time.Time            `json:"executed_at"`
}

// Result is returned by Coordinator.Search.
type Result struct {
	Items             []any
	TotalRecordCount  int
	StartIndex        int
	Complete          bool
	BackgroundPending bool
	Truncated         bool
	CacheHit          bool
	Diagnostics       *DiagnosticReport
}

package userstate

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"relay/internal/config"
	"relay/internal/storage"
)

const (
	// TicksPerSecond is Emby's 100-nanosecond tick resolution (10,000,000 ticks/sec).
	TicksPerSecond int64 = 10_000_000

	// Playback event types processed by RecordPlaybackEvent.
	EventPlaying  = "playing"
	EventProgress = "progress"
	EventStopped  = "stopped"

	// Default configuration values aligned with Relay Local User State specification.
	DefaultMinResumeSeconds       = 30
	DefaultPlayedThresholdPercent = 90

	// Cross-source resume compatibility tolerances: small cut/speed differences stay compatible,
	// while clearly distinct cuts (e.g. Director's Cut / Extended Cut differing by >10% AND >5m)
	// are guarded against applying misleading seek positions.
	maxCompatibleRuntimeDiffTicks   int64   = 5 * 60 * TicksPerSecond // 5 minutes
	maxCompatibleRuntimeDiffPercent float64 = 0.10                    // 10%
)

var (
	// ErrInvalidUserID indicates an empty or missing local Relay user ID.
	ErrInvalidUserID = errors.New("user_id is required")
	// ErrInvalidItemID indicates an empty or missing Relay Gateway item ID.
	ErrInvalidItemID = errors.New("gateway_item_id is required")
	// ErrNotFound indicates no local state row exists for the requested key.
	ErrNotFound = errors.New("user media state not found")
)

// Config controls Relay local user-state thresholds and upstream sync policy.
type Config struct {
	MinResumeSeconds       int
	PlayedThresholdPercent int
	UpstreamStateSync      bool
}

// ConfigFromApp converts top-level config.UserStateConfig into userstate.Config with safe defaults.
func ConfigFromApp(cfg config.UserStateConfig) Config {
	out := Config{
		MinResumeSeconds:       cfg.MinResumeSeconds,
		PlayedThresholdPercent: cfg.PlayedThresholdPercent,
		UpstreamStateSync:      cfg.UpstreamStateSync,
	}
	return out.Normalized()
}

// Normalized returns a copy of Config with safe default bounds applied.
func (c Config) Normalized() Config {
	if c.MinResumeSeconds <= 0 {
		c.MinResumeSeconds = DefaultMinResumeSeconds
	}
	if c.PlayedThresholdPercent <= 0 {
		c.PlayedThresholdPercent = DefaultPlayedThresholdPercent
	}
	if c.PlayedThresholdPercent > 100 {
		c.PlayedThresholdPercent = 100
	}
	return c
}

// MinResumeTicks returns the minimum playback position in ticks for Resume inclusion.
func (c Config) MinResumeTicks() int64 {
	return int64(c.Normalized().MinResumeSeconds) * TicksPerSecond
}

// UserMediaState is the authoritative per-user, per-GatewayItem state stored in Relay SQLite.
type UserMediaState struct {
	UserID               string     `json:"user_id"`
	GatewayItemID        string     `json:"gateway_item_id"`
	PositionTicks        int64      `json:"position_ticks"`
	RuntimeTicks         int64      `json:"runtime_ticks"`
	Played               bool       `json:"played"`
	IsFavorite           bool       `json:"is_favorite"`
	PlayCount            int        `json:"play_count"`
	LastPlayedAt         *time.Time `json:"last_played_at,omitempty"`
	LastUpstreamID       string     `json:"last_upstream_id,omitempty"`
	LastMediaSourceID    string     `json:"last_media_source_id,omitempty"`
	LastSessionID        string     `json:"last_session_id,omitempty"`
	LastDeviceID         string     `json:"last_device_id,omitempty"`
	LastEditionTag       string     `json:"last_edition_tag,omitempty"`
	LastEventAt          *time.Time `json:"last_event_at,omitempty"`
	PlayCountedSessionID string     `json:"-"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

// PlaybackEvent represents a normalized Emby client playback lifecycle event.
type PlaybackEvent struct {
	UserID        string
	GatewayItemID string
	SessionID     string
	DeviceID      string
	UpstreamID    string
	MediaSourceID string
	EditionTag    string
	PositionTicks int64 // < 0 means omitted / not provided in payload
	RuntimeTicks  int64 // <= 0 means fall back to existing history or virtual_items
	IsPaused      bool
	EventType     string // EventPlaying | EventProgress | EventStopped
	OccurredAt    time.Time
}

// UserStateSummary provides concise per-user personal state counts for admin inspection.
type UserStateSummary struct {
	HistoryCount   int        `json:"history_count"`
	PlayedCount    int        `json:"played_count"`
	ResumeCount    int        `json:"resume_count"`
	FavoritesCount int        `json:"favorites_count"`
	LastPlayedAt   *time.Time `json:"last_played_at,omitempty"`
}

// ResumeItemRow pairs a resumable local playback_history row with its cached virtual_items snapshot.
type ResumeItemRow struct {
	State UserMediaState
	Item  storage.VirtualItem
}

// FavoriteItemRow pairs a local favorite row with its virtual_items snapshot and optional watch state.
type FavoriteItemRow struct {
	FavoritedAt time.Time
	State       UserMediaState
	Item        storage.VirtualItem
}

// WatchedEpisodeRow pairs a user's watched/in-progress episode state with its VirtualItem hierarchy.
type WatchedEpisodeRow struct {
	State UserMediaState
	Item  storage.VirtualItem
}

// ContainerProgressSummary tracks local known vs played episodes for Series/Season UnplayedItemCount.
type ContainerProgressSummary struct {
	TotalEpisodes  int
	PlayedEpisodes int
}

// ResumeQuery captures supported Emby GET /Items/Resume and /Users/{uid}/Items/Resume parameters.
type ResumeQuery struct {
	StartIndex       int
	Limit            int
	IncludeItemTypes []string
	ExcludeItemTypes []string
	MediaTypes       []string
	ParentID         string
	Fields           []string
	ImageTypeLimit   int
	ServerID         string
}

// NextUpQuery captures supported Emby GET /Shows/NextUp parameters.
type NextUpQuery struct {
	StartIndex          int
	Limit               int
	SeriesID            string
	ParentID            string
	Fields              []string
	ImageTypeLimit      int
	EnableResumable     *bool
	EnableRewatching    bool
	DisableFirstEpisode bool
	ServerID            string
	// FetchSeriesEpisodes optionally fetches ordered episodes for a single series on demand
	// (never full-library scan) when local virtual_items does not have fresh episode ordering.
	FetchSeriesEpisodes EpisodeFetcher
}

// FavoritesQuery captures supported parameters for listing a user's local favorites.
type FavoritesQuery struct {
	StartIndex       int
	Limit            int
	IncludeItemTypes []string
	ExcludeItemTypes []string
	MediaTypes       []string
	ParentID         string
	SeriesID         string
	SeasonID         string
	SearchTerm       string
	SortBy           string
	SortDescending   bool
	ServerID         string
}

// UserStateFilterSpec describes personal-state filters parsed from an Emby /Items query.
type UserStateFilterSpec struct {
	IsFavorite        *bool
	IsPlayed          *bool
	IsUnplayed        bool
	IsResumable       bool
	IsFavoriteOrLikes bool
}

// HasAny reports whether the request contains any user-personal-state filter that must be
// evaluated locally by Relay instead of delegated to upstream Emby user state.
func (f UserStateFilterSpec) HasAny() bool {
	return f.IsFavorite != nil || f.IsPlayed != nil || f.IsUnplayed || f.IsResumable || f.IsFavoriteOrLikes
}

// RequiresCatalogBacking reports whether evaluating this filter requires fetching catalog pages
// (e.g. IsUnplayed or IsPlayed=false or IsFavorite=false, since unrecorded catalog items match).
func (f UserStateFilterSpec) RequiresCatalogBacking() bool {
	if f.IsUnplayed {
		return true
	}
	if f.IsPlayed != nil && !*f.IsPlayed {
		return true
	}
	if f.IsFavorite != nil && !*f.IsFavorite {
		return true
	}
	return false
}

// EpisodeFetcher fetches ordered Emby episode DTOs for a single seriesVirtualID on demand.
// Returned DTOs must have rewritten Relay Gateway IDs; upstream UserData will be stripped and
// replaced by Relay's authoritative local overlay.
type EpisodeFetcher func(ctx context.Context, userID, seriesVirtualID string) ([]map[string]any, error)

// CatalogPageFetcher fetches a page of catalog items from upstream with user-state filter
// parameters stripped, returning rewritten items and upstream's reported total count.
type CatalogPageFetcher func(ctx context.Context, cleanedQuery url.Values) (items []any, totalUpstream int, err error)

// StateFilterRequest carries inputs for Service.FilterByUserState.
type StateFilterRequest struct {
	UserID       string
	ServerID     string
	RawQuery     url.Values
	Spec         UserStateFilterSpec
	FetchCatalog CatalogPageFetcher
}

// OverlayOptions configures optional target version metadata when overlaying UserData onto DTOs.
type OverlayOptions struct {
	// TargetRuntimeTicks overrides DTO RunTimeTicks for cross-source compatibility checks when > 0.
	TargetRuntimeTicks int64
	// TargetEditionTag overrides DTO edition detection for cross-source compatibility checks when non-empty.
	TargetEditionTag string
}

type seriesEpisodesCacheEntry struct {
	episodes  []map[string]any
	expiresAt time.Time
}

// Repository encapsulates all parameterized SQLite persistence for Relay local user state.
type Repository struct {
	store *storage.Store
}

// Service is Relay's unified authoritative manager for local per-user watch history,
// UserData overlay, Resume, NextUp, Favorites, Played state, and personal-state filtering.
type Service struct {
	repo   *Repository
	store  *storage.Store
	cfg    Config
	logger *slog.Logger

	epCacheMu sync.RWMutex
	epCache   map[string]seriesEpisodesCacheEntry
}

// IsVersionResumeCompatible checks whether a saved playback position from (savedRuntimeTicks, savedEditionTag)
// can safely be resumed on a media copy with (targetRuntimeTicks, targetEditionTag).
// Compatible encodes of the same cut (e.g. 4K vs 1080p remux) return true; distinct cuts such as
// Director's Cut / Extended Cut or runtimes diverging by BOTH >10% AND >5 minutes return false.
func IsVersionResumeCompatible(savedRuntimeTicks int64, savedEditionTag string, targetRuntimeTicks int64, targetEditionTag string) bool {
	sEd := normalizeEdition(savedEditionTag)
	tEd := normalizeEdition(targetEditionTag)
	if sEd != "" && tEd != "" && sEd != tEd {
		return false
	}
	if savedRuntimeTicks > 0 && targetRuntimeTicks > 0 {
		diff := savedRuntimeTicks - targetRuntimeTicks
		if diff < 0 {
			diff = -diff
		}
		maxRT := savedRuntimeTicks
		if targetRuntimeTicks > maxRT {
			maxRT = targetRuntimeTicks
		}
		if diff > maxCompatibleRuntimeDiffTicks && float64(diff)/float64(maxRT) > maxCompatibleRuntimeDiffPercent {
			return false
		}
	}
	return true
}

func normalizeEdition(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "standard", "default", "normal":
		return ""
	default:
		return s
	}
}

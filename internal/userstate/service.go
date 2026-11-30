package userstate

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"relay/internal/storage"
)

const (
	defaultSeriesEpisodesCacheTTL = 2 * time.Minute
	maxSeriesEpisodesCacheEntries = 256
)

// NewService creates a Relay local user-state Service with normalized thresholds.
func NewService(store *storage.Store, cfg Config, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		repo:    NewRepository(store),
		store:   store,
		cfg:     cfg.Normalized(),
		logger:  logger,
		epCache: make(map[string]seriesEpisodesCacheEntry),
	}
}

// Config returns the normalized user-state configuration.
func (s *Service) Config() Config {
	return s.cfg
}

// Repo returns the underlying Repository for persistence queries.
func (s *Service) Repo() *Repository {
	return s.repo
}

// UpstreamStateSyncEnabled reports whether opt-in best-effort upstream state sync is enabled.
func (s *Service) UpstreamStateSyncEnabled() bool {
	return s.cfg.UpstreamStateSync
}

// GetState returns the authoritative local UserMediaState strictly for (userID, gatewayItemID).
func (s *Service) GetState(ctx context.Context, userID, gatewayItemID string) (*UserMediaState, error) {
	return s.repo.GetState(ctx, userID, gatewayItemID)
}

// GetStates batch-fetches authoritative local UserMediaState entries strictly for userID.
func (s *Service) GetStates(ctx context.Context, userID string, gatewayItemIDs []string) (map[string]UserMediaState, error) {
	return s.repo.GetStates(ctx, userID, gatewayItemIDs)
}

// GetUserSummary returns concise personal-state counts for a single local Relay user.
func (s *Service) GetUserSummary(ctx context.Context, userID string) (UserStateSummary, error) {
	return s.repo.GetUserSummary(ctx, userID, s.cfg.MinResumeTicks())
}

// GetAllUserSummaries returns concise personal-state counts grouped by user_id across all users.
func (s *Service) GetAllUserSummaries(ctx context.Context) (map[string]UserStateSummary, error) {
	return s.repo.GetAllUserSummaries(ctx, s.cfg.MinResumeTicks())
}

// HasUserState reports whether userID has any local playback history or favorite for gatewayItemID.
func (s *Service) HasUserState(ctx context.Context, userID, gatewayItemID string) (bool, error) {
	return s.repo.HasUserState(ctx, userID, gatewayItemID)
}

// DeletePlaybackHistory removes a single local playback_history record strictly for userID.
func (s *Service) DeletePlaybackHistory(ctx context.Context, userID, gatewayItemID string) error {
	return s.repo.DeletePlaybackHistory(ctx, userID, gatewayItemID)
}

// InvalidateSeriesEpisodesCache clears the cached ordered episodes for seriesVirtualID,
// or clears the entire series episodes cache if seriesVirtualID is empty.
func (s *Service) InvalidateSeriesEpisodesCache(seriesVirtualID string) {
	seriesVirtualID = strings.TrimSpace(seriesVirtualID)
	s.epCacheMu.Lock()
	defer s.epCacheMu.Unlock()
	if s.epCache == nil {
		return
	}
	if seriesVirtualID == "" {
		clear(s.epCache)
		return
	}
	delete(s.epCache, seriesVirtualID)
}

func (s *Service) getCachedSeriesEpisodes(seriesVirtualID string) ([]map[string]any, bool) {
	seriesVirtualID = strings.TrimSpace(seriesVirtualID)
	if seriesVirtualID == "" {
		return nil, false
	}

	now := time.Now()
	s.epCacheMu.RLock()
	entry, ok := s.epCache[seriesVirtualID]
	s.epCacheMu.RUnlock()
	if !ok {
		return nil, false
	}
	if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
		s.epCacheMu.Lock()
		if cur, stillThere := s.epCache[seriesVirtualID]; stillThere && !cur.expiresAt.IsZero() && now.After(cur.expiresAt) {
			delete(s.epCache, seriesVirtualID)
		}
		s.epCacheMu.Unlock()
		return nil, false
	}
	return cloneEpisodeMapSlice(entry.episodes), true
}

func (s *Service) setCachedSeriesEpisodes(seriesVirtualID string, episodes []map[string]any, ttl time.Duration) {
	seriesVirtualID = strings.TrimSpace(seriesVirtualID)
	if seriesVirtualID == "" {
		return
	}
	if ttl <= 0 {
		ttl = defaultSeriesEpisodesCacheTTL
	}

	now := time.Now()
	cloned := cloneEpisodeMapSlice(episodes)

	s.epCacheMu.Lock()
	defer s.epCacheMu.Unlock()
	if s.epCache == nil {
		s.epCache = make(map[string]seriesEpisodesCacheEntry)
	}
	if _, exists := s.epCache[seriesVirtualID]; !exists && len(s.epCache) >= maxSeriesEpisodesCacheEntries {
		for k, v := range s.epCache {
			if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
				delete(s.epCache, k)
			}
		}
		if len(s.epCache) >= maxSeriesEpisodesCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range s.epCache {
				if oldestKey == "" || v.expiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(s.epCache, oldestKey)
			}
		}
	}
	s.epCache[seriesVirtualID] = seriesEpisodesCacheEntry{
		episodes:  cloned,
		expiresAt: now.Add(ttl),
	}
}

func cloneEpisodeMapSlice(src []map[string]any) []map[string]any {
	if src == nil {
		return nil
	}
	out := make([]map[string]any, len(src))
	for i, m := range src {
		out[i] = cloneEpisodeMap(m)
	}
	return out
}

func cloneEpisodeMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneEpisodeValue(v)
	}
	return out
}

func cloneEpisodeValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneEpisodeMap(tv)
	case []any:
		if tv == nil {
			return nil
		}
		cp := make([]any, len(tv))
		for i, elem := range tv {
			cp[i] = cloneEpisodeValue(elem)
		}
		return cp
	case []map[string]any:
		return cloneEpisodeMapSlice(tv)
	case []string:
		if tv == nil {
			return nil
		}
		cp := make([]string, len(tv))
		copy(cp, tv)
		return cp
	case []int:
		if tv == nil {
			return nil
		}
		cp := make([]int, len(tv))
		copy(cp, tv)
		return cp
	default:
		return v
	}
}

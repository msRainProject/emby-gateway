package userstate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// IsCompleted reports whether positionTicks has reached or exceeded the configured
// played completion threshold of runtimeTicks without int64 overflow.
func (s *Service) IsCompleted(positionTicks, runtimeTicks int64) bool {
	if runtimeTicks <= 0 || positionTicks <= 0 {
		return false
	}
	var cfg Config
	if s != nil {
		cfg = s.cfg
	}
	pct := int64(cfg.Normalized().PlayedThresholdPercent)
	threshold := (runtimeTicks/100)*pct + ((runtimeTicks%100)*pct)/100
	if threshold <= 0 {
		threshold = 1
	}
	return positionTicks >= threshold
}

// IsResumable reports whether an item with the given position, runtime, and played state
// qualifies for Relay's local Resume / Continue Watching list.
func (s *Service) IsResumable(positionTicks, runtimeTicks int64, played bool) bool {
	if played {
		return false
	}
	var cfg Config
	if s != nil {
		cfg = s.cfg
	}
	return positionTicks >= cfg.MinResumeTicks() && !s.IsCompleted(positionTicks, runtimeTicks)
}

// RecordPlaybackEvent atomically records an Emby playback lifecycle event
// (Playing, Progress, or Stopped) into Relay's authoritative per-user local state.
//
// It preserves explicit backward seeks, deduplicates PlayCount increments within a
// single SessionID, clears resume position upon reaching completion, and rejects
// stale out-of-order events from older devices or delayed retries.
func (s *Service) RecordPlaybackEvent(ctx context.Context, ev PlaybackEvent) (*UserMediaState, error) {
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service is not initialized")
	}

	userID := strings.TrimSpace(ev.UserID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	itemID := strings.TrimSpace(ev.GatewayItemID)
	if itemID == "" {
		return nil, ErrInvalidItemID
	}

	eventType, err := historyNormalizeEventType(ev.EventType)
	if err != nil {
		return nil, err
	}

	occurredAt := ev.OccurredAt
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	} else {
		occurredAt = occurredAt.UTC()
	}

	sessionID := strings.TrimSpace(ev.SessionID)
	deviceID := strings.TrimSpace(ev.DeviceID)
	upstreamID := strings.TrimSpace(ev.UpstreamID)
	mediaSourceID := strings.TrimSpace(ev.MediaSourceID)
	editionTag := strings.TrimSpace(ev.EditionTag)
	minResumeTicks := s.cfg.MinResumeTicks()

	state, _, err := s.repo.UpsertPlaybackEventTx(ctx, userID, itemID, func(
		existing *UserMediaState,
		itemRuntimeTicks int64,
		itemEditionTag string,
	) (UserMediaState, bool, error) {
		effRuntime := historyEffectiveRuntime(ev.RuntimeTicks, itemRuntimeTicks, existing)
		effEdition := historyEffectiveEdition(editionTag, itemEditionTag, existing)

		sameOrOpenSession := existing != nil &&
			(sessionID == "" || existing.LastSessionID == "" || sessionID == existing.LastSessionID)

		pos := historyResolvePosition(ev.PositionTicks, effRuntime, existing, sameOrOpenSession)

		// Out-of-order and multi-device conflict protection:
		// never blindly take MAX(position_ticks), and never allow a strictly older
		// delayed heartbeat or retry to overwrite a newer device's state.
		if existing != nil && existing.LastEventAt != nil && !existing.LastEventAt.IsZero() {
			lastEventAt := existing.LastEventAt.UTC()
			if occurredAt.Before(lastEventAt) {
				return *existing, false, nil
			}
			if occurredAt.Equal(lastEventAt) &&
				sessionID != "" && existing.LastSessionID != "" &&
				sessionID != existing.LastSessionID {
				// Exact timestamp tie across distinct sessions: keep the existing
				// session's state unless the incoming event is a Stopped event that
				// crosses the completion threshold.
				if !(eventType == EventStopped && s.IsCompleted(pos, effRuntime)) {
					return *existing, false, nil
				}
			}
		}

		next := historyCloneBaseState(existing, userID, itemID)
		completed := s.IsCompleted(pos, effRuntime)
		alreadyCounted := sessionID != "" && next.PlayCountedSessionID == sessionID

		if completed {
			next.Played = true
			next.PositionTicks = 0
			if !alreadyCounted {
				next.PlayCount++
				if sessionID != "" {
					next.PlayCountedSessionID = sessionID
				}
			}
		} else {
			switch eventType {
			case EventPlaying:
				// Only apply an explicit positive position on Playing so an initial
				// Playing(0) sent before the player seeks to the resume point never
				// wipes existing Played=true or cross-source resume progress.
				if ev.PositionTicks > 0 && pos > 0 {
					next.PositionTicks = pos
					if pos >= minResumeTicks {
						next.Played = false
					}
				}
			case EventProgress:
				// Always honor explicit position updates, including backward seeks
				// to a smaller tick or 0.
				if ev.PositionTicks >= 0 {
					next.PositionTicks = pos
					if pos >= minResumeTicks {
						next.Played = false
					}
				}
			case EventStopped:
				// Honor explicit position on stop (including backward seek or 0),
				// keeping PlayCountedSessionID intact so duplicate Stopped deliveries
				// for the same SessionID never double-increment PlayCount.
				if ev.PositionTicks >= 0 {
					next.PositionTicks = pos
					if pos >= minResumeTicks {
						next.Played = false
					}
				}
			}
		}

		next.RuntimeTicks = effRuntime
		if upstreamID != "" {
			next.LastUpstreamID = upstreamID
		}
		if mediaSourceID != "" {
			next.LastMediaSourceID = mediaSourceID
		}
		if sessionID != "" {
			next.LastSessionID = sessionID
		}
		if deviceID != "" {
			next.LastDeviceID = deviceID
		}
		if effEdition != "" {
			next.LastEditionTag = effEdition
		}

		playedAt := occurredAt
		eventAt := occurredAt
		next.LastPlayedAt = &playedAt
		next.LastEventAt = &eventAt
		next.UpdatedAt = time.Now().UTC()

		return next, true, nil
	})
	if err != nil {
		return nil, err
	}
	if state == nil {
		loaded, loadErr := s.repo.GetState(ctx, userID, itemID)
		if loadErr != nil && !errors.Is(loadErr, ErrNotFound) {
			return nil, loadErr
		}
		return loaded, nil
	}
	return state, nil
}

func historyNormalizeEventType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", EventPlaying, "/playing":
		return EventPlaying, nil
	case EventProgress, "/progress":
		return EventProgress, nil
	case EventStopped, "/stopped":
		return EventStopped, nil
	default:
		return "", fmt.Errorf("invalid playback event type: %q", raw)
	}
}

func historyEffectiveRuntime(eventRuntime, itemRuntime int64, existing *UserMediaState) int64 {
	switch {
	case eventRuntime > 0:
		return eventRuntime
	case itemRuntime > 0:
		return itemRuntime
	case existing != nil && existing.RuntimeTicks > 0:
		return existing.RuntimeTicks
	default:
		return 0
	}
}

func historyEffectiveEdition(eventEdition, itemEdition string, existing *UserMediaState) string {
	if eventEdition != "" {
		return eventEdition
	}
	if trimmed := strings.TrimSpace(itemEdition); trimmed != "" {
		return trimmed
	}
	if existing != nil {
		return existing.LastEditionTag
	}
	return ""
}

func historyResolvePosition(rawPos, effRuntime int64, existing *UserMediaState, sameOrOpenSession bool) int64 {
	pos := rawPos
	if pos < 0 {
		if existing != nil && sameOrOpenSession && existing.PositionTicks > 0 {
			pos = existing.PositionTicks
		} else {
			pos = 0
		}
	}
	if effRuntime > 0 && pos > effRuntime {
		pos = effRuntime
	}
	return pos
}

func historyCloneBaseState(existing *UserMediaState, userID, itemID string) UserMediaState {
	var next UserMediaState
	if existing != nil {
		next = *existing
		if existing.LastPlayedAt != nil {
			cp := existing.LastPlayedAt.UTC()
			next.LastPlayedAt = &cp
		}
		if existing.LastEventAt != nil {
			cp := existing.LastEventAt.UTC()
			next.LastEventAt = &cp
		}
	}
	next.UserID = userID
	next.GatewayItemID = itemID
	return next
}

package userstate

import (
	"context"
	"errors"
	"strings"
	"time"
)

// SetPlayed atomically marks a Gateway item as played or unplayed in Relay's local
// SQLite playback_history (never mutating any upstream server) and returns the
// authoritative local Emby UserData response.
func (s *Service) SetPlayed(ctx context.Context, userID, gatewayItemID string, played bool) (map[string]any, error) {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil, ErrInvalidUserID
	}
	itemID := strings.TrimSpace(gatewayItemID)
	if itemID == "" {
		return nil, ErrInvalidItemID
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service not initialized")
	}

	_, _, err := s.repo.UpsertPlaybackEventTx(ctx, uid, itemID, func(
		existing *UserMediaState,
		itemRuntimeTicks int64,
		itemEditionTag string,
	) (UserMediaState, bool, error) {
		var next UserMediaState
		if existing != nil {
			next = *existing
		}
		next.UserID = uid
		next.GatewayItemID = itemID

		if next.RuntimeTicks <= 0 && itemRuntimeTicks > 0 {
			next.RuntimeTicks = itemRuntimeTicks
		}
		if strings.TrimSpace(next.LastEditionTag) == "" && strings.TrimSpace(itemEditionTag) != "" {
			next.LastEditionTag = strings.TrimSpace(itemEditionTag)
		}

		now := time.Now().UTC()
		eventAt := now

		if played {
			next.Played = true
			next.PositionTicks = 0
			if next.PlayCount < 0 {
				next.PlayCount = 0
			}
			if existing == nil || !existing.Played || existing.PlayCount <= 0 {
				next.PlayCount++
			}
			playedAt := now
			next.LastPlayedAt = &playedAt
			next.LastEventAt = &eventAt
			next.PlayCountedSessionID = ""
		} else {
			next.Played = false
			next.PositionTicks = 0
			next.PlayCount = 0
			next.LastPlayedAt = nil
			next.LastEventAt = &eventAt
			next.PlayCountedSessionID = ""
		}

		next.UpdatedAt = now
		return next, true, nil
	})
	if err != nil {
		return nil, err
	}

	res, err := s.BuildUserDataResponse(ctx, uid, itemID)
	if err != nil {
		return nil, err
	}
	if !played && res != nil {
		delete(res, "LastPlayedDate")
	}
	return res, nil
}

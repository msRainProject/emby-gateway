package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"relay/internal/clientip"
	"relay/internal/storage"
	"relay/internal/userstate"
)

const (
	watchPosterTimeout  = 8 * time.Second
	watchPosterMaxBytes = 2 << 20 // 2 MiB
)

type watchHistoryItemView struct {
	GatewayItemID    string     `json:"gateway_item_id"`
	ItemType         string     `json:"item_type"`
	Title            string     `json:"title"`
	OriginalTitle    string     `json:"original_title,omitempty"`
	SeriesID         string     `json:"series_id,omitempty"`
	SeriesName       string     `json:"series_name,omitempty"`
	SeasonNumber     int        `json:"season_number,omitempty"`
	EpisodeNumber    int        `json:"episode_number,omitempty"`
	ProductionYear   int        `json:"production_year,omitempty"`
	PositionTicks    int64      `json:"position_ticks"`
	RuntimeTicks     int64      `json:"runtime_ticks"`
	PlayedPercentage float64    `json:"played_percentage"`
	Played           bool       `json:"played"`
	IsFavorite       bool       `json:"is_favorite"`
	PlayCount        int        `json:"play_count"`
	HasHistory       bool       `json:"has_history"`
	LastPlayedAt     *time.Time `json:"last_played_at,omitempty"`
	FavoritedAt      *time.Time `json:"favorited_at,omitempty"`
	LastUpstreamID   string     `json:"last_upstream_id,omitempty"`
	LastUpstreamName string     `json:"last_upstream_name,omitempty"`
	HasPoster        bool       `json:"has_poster"`
}

type watchHistoryResponse struct {
	Tab     string                     `json:"tab"`
	Items   []watchHistoryItemView     `json:"items"`
	Total   int                        `json:"total"`
	Limit   int                        `json:"limit"`
	Offset  int                        `json:"offset"`
	Summary userstate.UserStateSummary `json:"summary"`
}

type setWatchPlayedPayload struct {
	Played bool `json:"played"`
}

type setWatchFavoritePayload struct {
	Favorite bool `json:"favorite"`
}

// --- Account Portal (Self-Only) Handlers ---

func (h *Handler) handleAccountListWatchHistory(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	h.serveWatchHistoryList(w, r, ac.User.ID)
}

func (h *Handler) handleAccountSetWatchPlayed(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	h.serveWatchHistorySetPlayed(w, r, ac.User.ID, false)
}

func (h *Handler) handleAccountSetWatchFavorite(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	h.serveWatchHistorySetFavorite(w, r, ac.User.ID, false)
}

func (h *Handler) handleAccountDeleteWatchHistory(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	h.serveWatchHistoryDelete(w, r, ac.User.ID)
}

func (h *Handler) handleAccountWatchHistoryPoster(w http.ResponseWriter, r *http.Request) {
	ac, ok := authFromContext(r.Context())
	if !ok || ac.User == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	h.serveWatchHistoryPoster(w, r, ac.User.ID, false)
}

// --- Admin User Management Handlers ---

func (h *Handler) handleAdminListUserWatchHistory(w http.ResponseWriter, r *http.Request) {
	targetID, ok := h.resolveAdminTargetUserID(w, r)
	if !ok {
		return
	}
	h.serveWatchHistoryList(w, r, targetID)
}

func (h *Handler) handleAdminSetUserWatchPlayed(w http.ResponseWriter, r *http.Request) {
	targetID, ok := h.resolveAdminTargetUserID(w, r)
	if !ok {
		return
	}
	h.serveWatchHistorySetPlayed(w, r, targetID, true)
}

func (h *Handler) handleAdminSetUserWatchFavorite(w http.ResponseWriter, r *http.Request) {
	targetID, ok := h.resolveAdminTargetUserID(w, r)
	if !ok {
		return
	}
	h.serveWatchHistorySetFavorite(w, r, targetID, true)
}

func (h *Handler) handleAdminDeleteUserWatchHistory(w http.ResponseWriter, r *http.Request) {
	targetID, ok := h.resolveAdminTargetUserID(w, r)
	if !ok {
		return
	}
	h.serveWatchHistoryDelete(w, r, targetID)
}

func (h *Handler) handleAdminUserWatchHistoryPoster(w http.ResponseWriter, r *http.Request) {
	targetID, ok := h.resolveAdminTargetUserID(w, r)
	if !ok {
		return
	}
	h.serveWatchHistoryPoster(w, r, targetID, true)
}

func (h *Handler) resolveAdminTargetUserID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "user id is required")
		return "", false
	}
	if _, err := h.deps.Store.GetUserByID(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "user not found")
			return "", false
		}
		h.deps.Logger.Error("lookup user for watch history failed", "user_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load user")
		return "", false
	}
	return id, true
}

// --- Shared Core Logic (Strictly Scoped to targetUserID) ---

func (h *Handler) serveWatchHistoryList(w http.ResponseWriter, r *http.Request, targetUserID string) {
	if h.deps.UserState == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "user state service unavailable")
		return
	}

	ctx := r.Context()
	q := r.URL.Query()
	tab := strings.ToLower(strings.TrimSpace(q.Get("tab")))
	switch tab {
	case "", "history", "resume", "favorites", "played":
		if tab == "" {
			tab = "history"
		}
	default:
		writeError(w, http.StatusBadRequest, "invalid_tab", "tab must be one of history, resume, favorites, played")
		return
	}

	limit := 48
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 200 {
				n = 200
			}
			limit = n
		}
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			offset = n
		}
	}
	searchTerm := strings.ToLower(strings.TrimSpace(q.Get("q")))

	summary, err := h.deps.UserState.GetUserSummary(ctx, targetUserID)
	if err != nil {
		h.deps.Logger.Error("load user state summary failed", "user_id", targetUserID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load watch history summary")
		return
	}

	upstreamNames := make(map[string]string)
	if ups, uErr := h.deps.Store.ListUpstreams(ctx); uErr == nil {
		for _, up := range ups {
			upstreamNames[up.ID] = up.Name
		}
	}

	repo := h.deps.UserState.Repo()
	var views []watchHistoryItemView
	missingSeriesIDs := make([]string, 0)
	seenSeries := make(map[string]struct{})

	appendRow := func(vi storage.VirtualItem, st userstate.UserMediaState, favAt *time.Time, hasHist bool) {
		seriesName := extractSnapshotSeriesName(vi.MetadataJSON)
		if seriesName == "" && vi.SeriesVirtualID != "" {
			if _, ok := seenSeries[vi.SeriesVirtualID]; !ok {
				seenSeries[vi.SeriesVirtualID] = struct{}{}
				missingSeriesIDs = append(missingSeriesIDs, vi.SeriesVirtualID)
			}
		}
		effRuntime := vi.RuntimeTicks
		if effRuntime <= 0 {
			effRuntime = st.RuntimeTicks
		}
		pos := st.PositionTicks
		if st.Played {
			pos = 0
		}
		pct := 0.0
		if st.Played {
			pct = 100.0
		} else if pos > 0 && effRuntime > 0 {
			pct = float64(pos) * 100.0 / float64(effRuntime)
			if pct > 100.0 {
				pct = 100.0
			}
		}
		views = append(views, watchHistoryItemView{
			GatewayItemID:    vi.ID,
			ItemType:         vi.ItemType,
			Title:            vi.Title,
			OriginalTitle:    vi.OriginalTitle,
			SeriesID:         vi.SeriesVirtualID,
			SeriesName:       seriesName,
			SeasonNumber:     vi.SeasonNumber,
			EpisodeNumber:    vi.EpisodeNumber,
			ProductionYear:   vi.ProductionYear,
			PositionTicks:    pos,
			RuntimeTicks:     effRuntime,
			PlayedPercentage: pct,
			Played:           st.Played,
			IsFavorite:       st.IsFavorite,
			PlayCount:        st.PlayCount,
			HasHistory:       hasHist,
			LastPlayedAt:     st.LastPlayedAt,
			FavoritedAt:      favAt,
			LastUpstreamID:   st.LastUpstreamID,
			LastUpstreamName: upstreamNames[st.LastUpstreamID],
			HasPoster:        true,
		})
	}

	switch tab {
	case "history":
		rows, lErr := repo.ListAllHistoryRows(ctx, targetUserID)
		if lErr != nil {
			h.deps.Logger.Error("list watch history failed", "user_id", targetUserID, "err", lErr)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load watch history")
			return
		}
		views = make([]watchHistoryItemView, 0, len(rows))
		for _, r := range rows {
			appendRow(r.Item, r.State, nil, true)
		}
	case "resume":
		rows, lErr := repo.ListResumeRows(ctx, targetUserID, h.deps.UserState.Config().MinResumeTicks())
		if lErr != nil {
			h.deps.Logger.Error("list resume history failed", "user_id", targetUserID, "err", lErr)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load continue watching")
			return
		}
		views = make([]watchHistoryItemView, 0, len(rows))
		for _, r := range rows {
			effRT := r.Item.RuntimeTicks
			if effRT <= 0 {
				effRT = r.State.RuntimeTicks
			}
			if h.deps.UserState.IsCompleted(r.State.PositionTicks, effRT) {
				continue
			}
			appendRow(r.Item, r.State, nil, true)
		}
	case "played":
		rows, lErr := repo.ListPlayedRows(ctx, targetUserID)
		if lErr != nil {
			h.deps.Logger.Error("list played history failed", "user_id", targetUserID, "err", lErr)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load played items")
			return
		}
		views = make([]watchHistoryItemView, 0, len(rows))
		for _, r := range rows {
			appendRow(r.Item, r.State, nil, true)
		}
	case "favorites":
		rows, lErr := repo.ListFavoriteRows(ctx, targetUserID)
		if lErr != nil {
			h.deps.Logger.Error("list favorite items failed", "user_id", targetUserID, "err", lErr)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to load favorites")
			return
		}
		views = make([]watchHistoryItemView, 0, len(rows))
		for _, r := range rows {
			favTime := r.FavoritedAt
			hasHist := r.State.Played || r.State.PositionTicks > 0 || r.State.PlayCount > 0 || r.State.LastPlayedAt != nil
			appendRow(r.Item, r.State, &favTime, hasHist)
		}
	}

	// Batch-fill SeriesName for Episode rows without N+1 queries.
	if len(missingSeriesIDs) > 0 {
		if seriesMap, sErr := repo.GetVirtualItemsByIDs(ctx, missingSeriesIDs); sErr == nil {
			for i := range views {
				if views[i].SeriesName == "" && views[i].SeriesID != "" {
					if sv, ok := seriesMap[views[i].SeriesID]; ok {
						views[i].SeriesName = sv.Title
					}
				}
			}
		}
	}

	if searchTerm != "" {
		filtered := make([]watchHistoryItemView, 0, len(views))
		for _, it := range views {
			if strings.Contains(strings.ToLower(it.Title), searchTerm) ||
				strings.Contains(strings.ToLower(it.OriginalTitle), searchTerm) ||
				strings.Contains(strings.ToLower(it.SeriesName), searchTerm) {
				filtered = append(filtered, it)
			}
		}
		views = filtered
	}

	total := len(views)
	if offset >= total {
		views = []watchHistoryItemView{}
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		views = views[offset:end]
	}

	writeJSON(w, http.StatusOK, watchHistoryResponse{
		Tab:     tab,
		Items:   views,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
		Summary: summary,
	})
}

func (h *Handler) serveWatchHistorySetPlayed(w http.ResponseWriter, r *http.Request, targetUserID string, isAdmin bool) {
	if h.deps.UserState == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "user state service unavailable")
		return
	}
	itemID := strings.TrimSpace(chi.URLParam(r, "itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "item id is required")
		return
	}
	var req setWatchPlayedPayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if !h.userCanMutateWatchItem(r.Context(), targetUserID, itemID, isAdmin) {
		writeError(w, http.StatusForbidden, "forbidden", "item is not accessible to this user")
		return
	}
	res, err := h.deps.UserState.SetPlayed(r.Context(), targetUserID, itemID, req.Played)
	if err != nil {
		h.deps.Logger.Error("set watch played failed", "user_id", targetUserID, "item_id", itemID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update played state")
		return
	}
	if h.deps.Cache != nil {
		h.deps.Cache.InvalidateUser(targetUserID)
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) serveWatchHistorySetFavorite(w http.ResponseWriter, r *http.Request, targetUserID string, isAdmin bool) {
	if h.deps.UserState == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "user state service unavailable")
		return
	}
	itemID := strings.TrimSpace(chi.URLParam(r, "itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "item id is required")
		return
	}
	var req setWatchFavoritePayload
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if !h.userCanMutateWatchItem(r.Context(), targetUserID, itemID, isAdmin) {
		writeError(w, http.StatusForbidden, "forbidden", "item is not accessible to this user")
		return
	}
	res, err := h.deps.UserState.SetFavorite(r.Context(), targetUserID, itemID, req.Favorite)
	if err != nil {
		h.deps.Logger.Error("set watch favorite failed", "user_id", targetUserID, "item_id", itemID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update favorite state")
		return
	}
	if h.deps.Cache != nil {
		h.deps.Cache.InvalidateUser(targetUserID)
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) serveWatchHistoryDelete(w http.ResponseWriter, r *http.Request, targetUserID string) {
	if h.deps.UserState == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "user state service unavailable")
		return
	}
	itemID := strings.TrimSpace(chi.URLParam(r, "itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "item id is required")
		return
	}
	if err := h.deps.UserState.DeletePlaybackHistory(r.Context(), targetUserID, itemID); err != nil {
		h.deps.Logger.Error("delete playback history failed", "user_id", targetUserID, "item_id", itemID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete playback history")
		return
	}
	if h.deps.Cache != nil {
		h.deps.Cache.InvalidateUser(targetUserID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) serveWatchHistoryPoster(w http.ResponseWriter, r *http.Request, targetUserID string, allowAdminFallback bool) {
	ctx := r.Context()
	itemID := strings.TrimSpace(chi.URLParam(r, "itemId"))
	if itemID == "" {
		writeError(w, http.StatusBadRequest, "invalid_id", "item id is required")
		return
	}

	if !h.userCanMutateWatchItem(ctx, targetUserID, itemID, allowAdminFallback) {
		writeError(w, http.StatusForbidden, "forbidden", "poster is not accessible to this user")
		return
	}

	imgType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	isBackdrop := imgType == "backdrop"

	maxWidth := 320
	maxCap := 800
	if isBackdrop {
		maxWidth = 640
		maxCap = 1280
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("maxWidth")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 80 && n <= maxCap {
			maxWidth = n
		}
	}

	type imageAttempt struct {
		vid       string
		imagePath string
	}

	attempts := make([]imageAttempt, 0, 3)
	var itemType, seriesVID string
	if h.deps.Store != nil {
		if vi, err := h.deps.Store.GetVirtualItem(ctx, itemID); err == nil && vi != nil {
			itemType = strings.ToLower(strings.TrimSpace(vi.ItemType))
			seriesVID = vi.SeriesVirtualID
		}
	}

	if isBackdrop {
		// Prioritize genuine 16:9 Backdrop artwork; for episodes, also allow parent series backdrop
		// and episode primary thumbnail (which Emby serves in 16:9 widescreen).
		switch itemType {
		case "episode":
			if seriesVID != "" {
				attempts = append(attempts, imageAttempt{vid: seriesVID, imagePath: "Backdrop/0"})
			}
			attempts = append(attempts,
				imageAttempt{vid: itemID, imagePath: "Backdrop/0"},
				imageAttempt{vid: itemID, imagePath: "Primary"},
			)
		case "season":
			if seriesVID != "" {
				attempts = append(attempts, imageAttempt{vid: seriesVID, imagePath: "Backdrop/0"})
			}
			attempts = append(attempts, imageAttempt{vid: itemID, imagePath: "Backdrop/0"})
		default:
			attempts = append(attempts, imageAttempt{vid: itemID, imagePath: "Backdrop/0"})
		}
	} else {
		// Build prioritized virtual item IDs to try for vertical cover art:
		// - Episodes prefer their parent Series cover poster (consistent 2:3 vertical artwork), falling back to Episode Primary.
		// - Seasons try Season Primary first, falling back to Series Primary.
		// - Movies & Series try their own Primary poster directly.
		switch itemType {
		case "episode":
			if seriesVID != "" {
				attempts = append(attempts, imageAttempt{vid: seriesVID, imagePath: "Primary"})
			}
			attempts = append(attempts, imageAttempt{vid: itemID, imagePath: "Primary"})
		case "season":
			attempts = append(attempts, imageAttempt{vid: itemID, imagePath: "Primary"})
			if seriesVID != "" {
				attempts = append(attempts, imageAttempt{vid: seriesVID, imagePath: "Primary"})
			}
		default:
			attempts = append(attempts, imageAttempt{vid: itemID, imagePath: "Primary"})
		}
	}

	ipInfo := h.resolveClientIP(r)
	for _, att := range attempts {
		ct, data, ok := h.fetchUserScopedImage(ctx, targetUserID, ipInfo, att.vid, att.imagePath, maxWidth)
		if ok {
			writePosterResponse(w, ct, data)
			return
		}
	}

	// Admin-only fallback via Library service (primary poster only) if target user's upstream permission
	// was removed after the item was watched. Regular users on /account/* NEVER use this path.
	if allowAdminFallback && !isBackdrop && h.deps.Library != nil {
		for _, att := range attempts {
			if ct, data, err := h.deps.Library.FetchMediaPoster(ctx, att.vid, maxWidth); err == nil && len(data) > 0 {
				writePosterResponse(w, ct, data)
				return
			}
		}
	}

	writeError(w, http.StatusNotFound, "not_found", "poster unavailable")
}

func (h *Handler) fetchUserScopedImage(
	ctx context.Context,
	userID string,
	ipInfo clientip.Info,
	virtualItemID string,
	imagePath string,
	maxWidth int,
) (string, []byte, bool) {
	if h.deps.Federation == nil || h.deps.UpstreamClient == nil || virtualItemID == "" {
		return "", nil, false
	}
	cands, err := h.deps.Federation.ResolveItemImageCandidates(ctx, userID, nil, ipInfo, virtualItemID)
	if err != nil || len(cands) == 0 {
		return "", nil, false
	}

	q := url.Values{
		"maxWidth": {strconv.Itoa(maxWidth)},
		"quality":  {"85"},
	}

	tried := 0
	for _, cand := range cands {
		if tried >= 3 {
			break
		}
		tried++
		subCtx, cancel := context.WithTimeout(ctx, watchPosterTimeout)
		apiPath := "/Items/" + url.PathEscape(cand.UpstreamItemID) + "/Images/" + imagePath
		resp, _, callErr := h.deps.UpstreamClient.OpenStream(subCtx, cand.CallContext, http.MethodGet, apiPath, q, nil)
		if callErr != nil || resp == nil {
			cancel()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			cancel()
			continue
		}
		ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		if !isSafeWatchPosterMIME(ct) {
			_ = resp.Body.Close()
			cancel()
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, watchPosterMaxBytes+1))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil || len(body) == 0 || len(body) > watchPosterMaxBytes {
			continue
		}
		return ct, body, true
	}
	return "", nil, false
}

func writePosterResponse(w http.ResponseWriter, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func isSafeWatchPosterMIME(ct string) bool {
	switch ct {
	case "image/jpeg", "image/jpg", "image/png", "image/webp", "image/gif", "image/avif":
		return true
	default:
		return false
	}
}

func (h *Handler) userCanMutateWatchItem(ctx context.Context, userID, itemID string, isAdmin bool) bool {
	if h.deps.UserState != nil {
		if has, err := h.deps.UserState.HasUserState(ctx, userID, itemID); err == nil && has {
			return true
		}
	}
	if h.deps.Store == nil {
		return false
	}
	if isAdmin {
		if _, err := h.deps.Store.GetVirtualItem(ctx, itemID); err == nil {
			return true
		}
		return false
	}
	// Check whether itemID maps to any enabled upstream authorized for userID.
	auths, err := h.deps.Store.ListAuthorizedUpstreamsForUser(ctx, userID)
	if err != nil || len(auths) == 0 {
		return false
	}
	allowed := make(map[string]struct{}, len(auths))
	for _, au := range auths {
		if au.Upstream.Enabled && au.Account.Enabled && au.Permission.Enabled {
			allowed[au.Upstream.ID] = struct{}{}
		}
	}
	mappings, err := h.deps.Store.GetItemMappingsByVirtualID(ctx, itemID)
	if err != nil {
		return false
	}
	for _, m := range mappings {
		if _, ok := allowed[m.UpstreamID]; ok {
			return true
		}
	}
	return false
}

func extractSnapshotSeriesName(metadataJSON string) string {
	trimmed := strings.TrimSpace(metadataJSON)
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(trimmed), &snap); err != nil {
		return ""
	}
	if v, ok := snap["SeriesName"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

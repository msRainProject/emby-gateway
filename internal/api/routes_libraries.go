package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"

	"relay/internal/library"
	"relay/internal/storage"
)

type createVirtualLibraryRequest struct {
	Name           string   `json:"name"`
	Slug           string   `json:"slug"`
	CollectionType string   `json:"collection_type"`
	MediaCategory  string   `json:"media_category"`
	Icon           string   `json:"icon"`
	Enabled        *bool    `json:"enabled"`
	Hidden         *bool    `json:"hidden"`
	SortOrder      *int     `json:"sort_order"`
	AllowedUserIDs []string `json:"allowed_user_ids"`
}

type updateVirtualLibraryRequest struct {
	Name           *string   `json:"name"`
	CollectionType *string   `json:"collection_type"`
	MediaCategory  *string   `json:"media_category"`
	Icon           *string   `json:"icon"`
	Enabled        *bool     `json:"enabled"`
	Hidden         *bool     `json:"hidden"`
	SortOrder      *int      `json:"sort_order"`
	AllowedUserIDs *[]string `json:"allowed_user_ids"`
}

type reorderVirtualLibrariesRequest struct {
	OrderedIDs []string `json:"ordered_ids"`
}

type batchLibraryMappingItem struct {
	UpstreamID        string  `json:"upstream_id"`
	UpstreamLibraryID string  `json:"upstream_library_id"`
	Status            string  `json:"status"` // mapped | ignored | unmapped
	VirtualLibraryID  *string `json:"virtual_library_id"`
}

type batchLibraryMappingsRequest struct {
	Mappings []batchLibraryMappingItem `json:"mappings"`
}

type syncLibrariesRequest struct {
	Mode string `json:"mode"` // full | incremental
}

func (h *Handler) invalidateFederationCache() {
	if h.deps.Cache != nil {
		h.deps.Cache.InvalidateAll()
	}
	if h.deps.Federation != nil {
		h.deps.Federation.InvalidateSourceResolverCache()
		if sc := h.deps.Federation.SearchCoordinator(); sc != nil {
			sc.Health().Reset("")
		}
	}
}

func (h *Handler) handleListVirtualLibraries(w http.ResponseWriter, r *http.Request) {
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	overview, err := h.deps.Library.BuildAdminOverview(r.Context())
	if err != nil {
		h.deps.Logger.Error("build virtual libraries overview failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load virtual libraries")
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (h *Handler) handleCreateVirtualLibrary(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	var req createVirtualLibraryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "virtual library name is required")
		return
	}
	if len(name) > 80 {
		writeError(w, http.StatusBadRequest, "invalid_request", "virtual library name must be 80 characters or fewer")
		return
	}

	ct := normalizeCollectionType(req.CollectionType)
	if ct == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid collection_type")
		return
	}
	cat := normalizeMediaCategory(req.MediaCategory)
	if cat == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid media_category")
		return
	}
	icon := normalizeLibraryIcon(req.Icon)

	slug := sanitizeSlug(req.Slug)
	if slug == "" {
		slug = sanitizeSlug(name)
	}
	if slug == "" {
		slug = "lib-" + storage.NewID()[:8]
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	hidden := false
	if req.Hidden != nil {
		hidden = *req.Hidden
	}

	sortOrder := 100
	if req.SortOrder != nil {
		sortOrder = *req.SortOrder
	} else if existing, err := h.deps.Store.ListVirtualLibraries(r.Context()); err == nil {
		maxOrder := 0
		for _, vl := range existing {
			if vl.SortOrder > maxOrder {
				maxOrder = vl.SortOrder
			}
		}
		sortOrder = maxOrder + 10
	}

	allowedJSON := encodeUserIDAllowlist(req.AllowedUserIDs)
	vl := &storage.VirtualLibrary{
		Name:               name,
		Slug:               slug,
		CollectionType:     ct,
		MediaCategory:      cat,
		Icon:               icon,
		Enabled:            enabled,
		Hidden:             hidden,
		SortOrder:          sortOrder,
		AllowedUserIDsJSON: allowedJSON,
		ImageTagsJSON:      "{}",
		IsSystem:           false,
	}

	if err := h.deps.Store.CreateVirtualLibrary(r.Context(), vl); err != nil {
		if errors.Is(err, storage.ErrConflict) {
			// Retry once with a unique suffix when slug collided on non-ASCII or duplicate names.
			vl.Slug = slug + "-" + storage.NewID()[:6]
			if retryErr := h.deps.Store.CreateVirtualLibrary(r.Context(), vl); retryErr != nil {
				if errors.Is(retryErr, storage.ErrConflict) {
					writeError(w, http.StatusConflict, "conflict", "virtual library slug already exists")
					return
				}
				h.deps.Logger.Error("create virtual library retry failed", "err", retryErr)
				writeError(w, http.StatusInternalServerError, "internal_error", "failed to create virtual library")
				return
			}
		} else {
			h.deps.Logger.Error("create virtual library failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to create virtual library")
			return
		}
	}

	h.invalidateFederationCache()
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.create",
		fmt.Sprintf("Created virtual library %q", vl.Name),
		map[string]any{"virtual_library_id": vl.ID, "collection_type": vl.CollectionType, "media_category": vl.MediaCategory},
	)
	writeJSON(w, http.StatusCreated, vl)
}

func (h *Handler) handleUpdateVirtualLibrary(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	existing, err := h.deps.Store.GetVirtualLibrary(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "virtual library not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load virtual library")
		return
	}

	var req updateVirtualLibraryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	if req.Name != nil {
		n := strings.TrimSpace(*req.Name)
		if n == "" || len(n) > 80 {
			writeError(w, http.StatusBadRequest, "invalid_request", "name must be between 1 and 80 characters")
			return
		}
		existing.Name = n
	}
	if req.CollectionType != nil {
		ct := normalizeCollectionType(*req.CollectionType)
		if ct == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid collection_type")
			return
		}
		existing.CollectionType = ct
	}
	if req.MediaCategory != nil {
		cat := normalizeMediaCategory(*req.MediaCategory)
		if cat == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid media_category")
			return
		}
		existing.MediaCategory = cat
	}
	if req.Icon != nil {
		existing.Icon = normalizeLibraryIcon(*req.Icon)
	}
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.Hidden != nil {
		existing.Hidden = *req.Hidden
	}
	if req.SortOrder != nil {
		existing.SortOrder = *req.SortOrder
	}
	if req.AllowedUserIDs != nil {
		existing.AllowedUserIDsJSON = encodeUserIDAllowlist(*req.AllowedUserIDs)
	}

	if err := h.deps.Store.UpdateVirtualLibrary(r.Context(), existing); err != nil {
		if errors.Is(err, storage.ErrConflict) {
			writeError(w, http.StatusConflict, "conflict", "virtual library conflict")
			return
		}
		h.deps.Logger.Error("update virtual library failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update virtual library")
		return
	}

	h.invalidateFederationCache()
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.update",
		fmt.Sprintf("Updated virtual library %q", existing.Name),
		map[string]any{"virtual_library_id": existing.ID, "enabled": existing.Enabled, "hidden": existing.Hidden},
	)
	writeJSON(w, http.StatusOK, existing)
}

func (h *Handler) handleDeleteVirtualLibrary(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	existing, err := h.deps.Store.GetVirtualLibrary(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "virtual library not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load virtual library")
		return
	}

	if err := h.deps.Store.DeleteVirtualLibrary(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "virtual library not found")
			return
		}
		h.deps.Logger.Error("delete virtual library failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete virtual library")
		return
	}

	h.invalidateFederationCache()
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.delete",
		fmt.Sprintf("Deleted virtual library %q", existing.Name),
		map[string]any{"virtual_library_id": id},
	)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (h *Handler) handleReorderVirtualLibraries(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	var req reorderVirtualLibrariesRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if len(req.OrderedIDs) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "ordered_ids must not be empty")
		return
	}

	if err := h.deps.Store.ReorderVirtualLibraries(r.Context(), req.OrderedIDs); err != nil {
		h.deps.Logger.Error("reorder virtual libraries failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to reorder virtual libraries")
		return
	}

	h.invalidateFederationCache()
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.reorder",
		"Reordered virtual libraries",
		map[string]any{"count": len(req.OrderedIDs)},
	)
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (h *Handler) handleBatchUpdateLibraryMappings(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	var req batchLibraryMappingsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if len(req.Mappings) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "mappings must not be empty")
		return
	}

	// Validate referenced virtual library IDs upfront.
	vlibs, err := h.deps.Store.ListVirtualLibraries(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to validate virtual libraries")
		return
	}
	validVLib := make(map[string]bool, len(vlibs))
	for _, vl := range vlibs {
		validVLib[vl.ID] = true
	}

	storageMappings := make([]storage.LibraryMappingUpdate, 0, len(req.Mappings))
	for _, item := range req.Mappings {
		upID := strings.TrimSpace(item.UpstreamID)
		upLibID := strings.TrimSpace(item.UpstreamLibraryID)
		st := strings.ToLower(strings.TrimSpace(item.Status))
		if upID == "" || upLibID == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "upstream_id and upstream_library_id are required")
			return
		}
		exists, existsErr := h.deps.Store.UpstreamLibraryExists(r.Context(), upID, upLibID)
		if existsErr != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to validate upstream library")
			return
		}
		if !exists {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("unknown upstream library %q on upstream %q", upLibID, upID))
			return
		}
		switch st {
		case "mapped":
			if item.VirtualLibraryID == nil || strings.TrimSpace(*item.VirtualLibraryID) == "" {
				writeError(w, http.StatusBadRequest, "invalid_request", "virtual_library_id is required when status is mapped")
				return
			}
			vlibID := strings.TrimSpace(*item.VirtualLibraryID)
			if !validVLib[vlibID] {
				writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("unknown virtual_library_id %q", vlibID))
				return
			}
			storageMappings = append(storageMappings, storage.LibraryMappingUpdate{
				UpstreamID:        upID,
				UpstreamLibraryID: upLibID,
				VirtualLibraryID:  vlibID,
				Status:            "mapped",
				MappingSource:     "manual",
				Confidence:        1.0,
			})
		case "ignored":
			storageMappings = append(storageMappings, storage.LibraryMappingUpdate{
				UpstreamID:        upID,
				UpstreamLibraryID: upLibID,
				Status:            "ignored",
				MappingSource:     "manual",
				Confidence:        1.0,
			})
		case "unmapped":
			storageMappings = append(storageMappings, storage.LibraryMappingUpdate{
				UpstreamID:        upID,
				UpstreamLibraryID: upLibID,
				Status:            "unmapped",
			})
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", "status must be mapped, ignored, or unmapped")
			return
		}
	}

	if err := h.deps.Store.BatchSetLibraryMappings(r.Context(), storageMappings); err != nil {
		h.deps.Logger.Error("batch update library mappings failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update library mappings")
		return
	}

	h.invalidateFederationCache()
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.mappings.update",
		fmt.Sprintf("Updated %d upstream library mappings", len(storageMappings)),
		map[string]any{"count": len(storageMappings)},
	)
	writeJSON(w, http.StatusOK, map[string]any{"updated": len(storageMappings)})
}

func (h *Handler) handleDiscoverAllLibraries(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	results, err := h.deps.Library.DiscoverAllUpstreams(r.Context())
	if err != nil {
		h.deps.Logger.Error("discover all upstream libraries failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to discover upstream libraries")
		return
	}
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.discover_all",
		fmt.Sprintf("Discovered upstream libraries across %d servers", len(results)),
		map[string]any{"upstreams": len(results)},
	)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (h *Handler) handleSyncVirtualLibrary(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	mode := parseOptionalSyncMode(r)

	queued, err := h.deps.Library.TriggerSyncVirtualLibrary(r.Context(), id, mode)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "virtual library not found")
			return
		}
		h.deps.Logger.Error("trigger virtual library sync failed", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to trigger library sync")
		return
	}

	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.sync",
		fmt.Sprintf("Triggered %s sync for virtual library %s (%d upstream libraries queued)", mode, id, queued),
		map[string]any{"virtual_library_id": id, "mode": mode, "queued": queued},
	)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"virtual_library_id": id,
		"mode":               mode,
		"queued":             queued,
	})
}

func (h *Handler) handleSyncAllLibraries(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	mode := parseOptionalSyncMode(r)
	queued, err := h.deps.Library.TriggerSyncAll(r.Context(), mode)
	if err != nil {
		h.deps.Logger.Error("trigger sync all libraries failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to trigger sync")
		return
	}

	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, "", h.resolveClientIP(r).ClientRealIP,
		"admin.library.sync_all",
		fmt.Sprintf("Triggered %s sync across all virtual libraries (%d upstream libraries queued)", mode, queued),
		map[string]any{"mode": mode, "queued": queued},
	)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"mode":   mode,
		"queued": queued,
	})
}

func (h *Handler) handleListUpstreamLibraries(w http.ResponseWriter, r *http.Request) {
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, err := h.deps.Store.GetUpstreamByID(r.Context(), id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream server not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream server")
		return
	}
	details, err := h.deps.Library.ListUpstreamLibraryDetails(r.Context(), id)
	if err != nil {
		h.deps.Logger.Error("list upstream libraries failed", "upstream_id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load upstream libraries")
		return
	}
	if details == nil {
		details = []library.UpstreamLibraryDetail{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraries": details})
}

func (h *Handler) handleDiscoverUpstreamLibraries(w http.ResponseWriter, r *http.Request) {
	ac, _ := authFromContext(r.Context())
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	result, err := h.deps.Library.DiscoverUpstreamLibraries(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "upstream server not found")
			return
		}
		h.deps.Logger.Warn("discover upstream libraries failed", "upstream_id", id, "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error":  "failed to discover libraries from upstream server",
			"result": result,
		})
		return
	}
	details, _ := h.deps.Library.ListUpstreamLibraryDetails(r.Context(), id)
	if details == nil {
		details = []library.UpstreamLibraryDetail{}
	}
	h.recordAudit(r.Context(), "admin", "info", ac.User.ID, id, h.resolveClientIP(r).ClientRealIP,
		"admin.upstream.libraries.discover",
		fmt.Sprintf("Discovered %d libraries (%d auto-mapped) for upstream %s", result.Discovered, result.AutoMapped, result.UpstreamName),
		map[string]any{"discovered": result.Discovered, "auto_mapped": result.AutoMapped},
	)
	writeJSON(w, http.StatusOK, map[string]any{
		"result":    result,
		"libraries": details,
	})
}

func parseOptionalSyncMode(r *http.Request) string {
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" && r.Body != nil {
		var req syncLibrariesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err == nil {
			mode = strings.ToLower(strings.TrimSpace(req.Mode))
		}
	}
	if mode != "incremental" {
		return "full"
	}
	return mode
}

func normalizeCollectionType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "mixed":
		return "mixed"
	case "movies":
		return "movies"
	case "tvshows":
		return "tvshows"
	case "boxsets":
		return "boxsets"
	case "music":
		return "music"
	case "homevideos":
		return "homevideos"
	default:
		return ""
	}
}

func normalizeMediaCategory(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movies":
		return "movies"
	case "tvshows":
		return "tvshows"
	case "anime":
		return "anime"
	case "documentary":
		return "documentary"
	case "variety":
		return "variety"
	case "", "custom":
		return "custom"
	default:
		return ""
	}
}

func normalizeLibraryIcon(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "film", "tv", "sparkles", "compass", "mic", "folder", "clapperboard", "globe", "star", "layers":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "folder"
	}
}

func sanitizeSlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if unicode.IsSpace(r) || r == '-' || r == '_' {
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func encodeUserIDAllowlist(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	clean := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		s := strings.TrimSpace(id)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		clean = append(clean, s)
	}
	if len(clean) == 0 {
		return "[]"
	}
	encoded, err := json.Marshal(clean)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func (h *Handler) handleListAggregatedMedia(w http.ResponseWriter, r *http.Request) {
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	q := r.URL.Query()
	limit := 24
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			offset = n
		}
	}
	multiOnly := true
	if raw := strings.TrimSpace(q.Get("multi_only")); raw != "" {
		multiOnly = strings.EqualFold(raw, "true") || raw == "1"
	}
	var itemTypes []string
	if raw := strings.TrimSpace(q.Get("item_type")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			p := strings.ToLower(strings.TrimSpace(part))
			if p == "movie" || p == "series" || p == "episode" {
				itemTypes = append(itemTypes, p)
			}
		}
	}

	res, err := h.deps.Library.ListAggregatedMedia(r.Context(), storage.AggregatedMediaListParams{
		Search:           strings.TrimSpace(q.Get("q")),
		VirtualLibraryID: strings.TrimSpace(q.Get("virtual_library_id")),
		ItemTypes:        itemTypes,
		MultiSourceOnly:  multiOnly,
		Limit:            limit,
		Offset:           offset,
	})
	if err != nil {
		h.deps.Logger.Error("list aggregated media failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list aggregated media")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleProbeAggregatedMedia(w http.ResponseWriter, r *http.Request) {
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "media item id is required")
		return
	}
	item, summary, err := h.deps.Library.ProbeAggregatedMediaSources(r.Context(), id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "virtual media item not found")
			return
		}
		h.deps.Logger.Warn("probe aggregated media sources failed", "virtual_item_id", id, "err", err)
		writeError(w, http.StatusBadGateway, "probe_failed", "failed to probe upstream media sources")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item":          item,
		"probe_summary": summary,
	})
}

func (h *Handler) handleGetAggregatedMediaPoster(w http.ResponseWriter, r *http.Request) {
	if h.deps.Library == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "library service unavailable")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "media item id is required")
		return
	}
	maxWidth := 360
	if raw := strings.TrimSpace(r.URL.Query().Get("maxWidth")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 1200 {
			maxWidth = n
		}
	}
	ct, data, err := h.deps.Library.FetchMediaPoster(r.Context(), id, maxWidth)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "poster unavailable")
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

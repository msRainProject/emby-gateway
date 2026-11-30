package userstate

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"relay/internal/metadata"
	"relay/internal/storage"
)

// ParseResumeQuery parses Emby GET /Items/Resume and /Users/{uid}/Items/Resume query parameters
// case-insensitively. ImageTypeLimit defaults to -1 when omitted so an explicit ImageTypeLimit=0
// can be distinguished from an omitted parameter.
func ParseResumeQuery(q url.Values, serverID string) ResumeQuery {
	out := ResumeQuery{
		ImageTypeLimit: -1,
		ServerID:       strings.TrimSpace(serverID),
	}
	if len(q) == 0 {
		return out
	}

	if v, ok := resumeQueryInt(q, "StartIndex"); ok && v > 0 {
		out.StartIndex = v
	}
	if v, ok := resumeQueryInt(q, "Limit"); ok && v > 0 {
		out.Limit = v
	}
	if v, ok := resumeQueryInt(q, "ImageTypeLimit"); ok && v >= 0 {
		out.ImageTypeLimit = v
	}
	if v, ok := resumeQueryGet(q, "ParentId"); ok {
		out.ParentID = strings.TrimSpace(v)
	}
	out.IncludeItemTypes = resumeQueryCSV(q, "IncludeItemTypes")
	out.ExcludeItemTypes = resumeQueryCSV(q, "ExcludeItemTypes")
	out.MediaTypes = resumeQueryCSV(q, "MediaTypes")
	out.Fields = resumeQueryCSV(q, "Fields")
	return out
}

// ListResume computes Relay's authoritative local Continue Watching / Resume list from local
// playback_history joined with virtual_items snapshots. It works for items exclusive to any
// upstream and continues serving local snapshots even when upstreams are offline.
func (s *Service) ListResume(ctx context.Context, userID string, q ResumeQuery) (map[string]any, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, ErrInvalidUserID
	}
	if s == nil || s.repo == nil {
		return nil, errors.New("userstate service not initialized")
	}

	minResumeTicks := s.cfg.MinResumeTicks()
	rows, err := s.repo.ListResumeRows(ctx, userID, minResumeTicks)
	if err != nil {
		return nil, err
	}

	parentID := strings.TrimSpace(q.ParentID)
	var parentScope map[string]struct{}
	if parentID != "" {
		parentScope, err = s.repo.ListItemIDsInParentScope(ctx, parentID)
		if err != nil {
			return nil, err
		}
	}

	matched := make([]ResumeItemRow, 0, len(rows))
	for _, row := range rows {
		if row.State.Played || row.State.PositionTicks < minResumeTicks {
			continue
		}
		effRuntime := resumeEffectiveRuntime(row.Item.RuntimeTicks, row.State.RuntimeTicks)
		if s.IsCompleted(row.State.PositionTicks, effRuntime) {
			continue
		}
		if !resumeMatchesParentScope(row.Item, parentID, parentScope) {
			continue
		}
		if !resumeMatchesItemFilters(row.Item, q) {
			continue
		}
		matched = append(matched, row)
	}

	total := len(matched)
	startIndex := q.StartIndex
	if startIndex < 0 {
		startIndex = 0
	}

	var pageRows []ResumeItemRow
	if startIndex < total {
		end := total
		if q.Limit > 0 && startIndex+q.Limit < end {
			end = startIndex + q.Limit
		}
		pageRows = matched[startIndex:end]
	}

	dtos := make([]map[string]any, len(pageRows))
	missingSeriesSet := make(map[string]struct{})
	missingSeriesIDs := make([]string, 0)

	for i, row := range pageRows {
		dto := metadata.BuildBaseItemDTO(row.Item, q.ServerID, "")
		effRuntime := resumeEffectiveRuntime(row.Item.RuntimeTicks, row.State.RuntimeTicks)
		if effRuntime > 0 && resumeInt64Val(dto["RunTimeTicks"]) <= 0 {
			dto["RunTimeTicks"] = effRuntime
		}
		if strings.EqualFold(row.Item.ItemType, "Episode") && row.Item.SeriesVirtualID != "" && resumeStringVal(dto["SeriesName"]) == "" {
			if _, exists := missingSeriesSet[row.Item.SeriesVirtualID]; !exists {
				missingSeriesSet[row.Item.SeriesVirtualID] = struct{}{}
				missingSeriesIDs = append(missingSeriesIDs, row.Item.SeriesVirtualID)
			}
		}
		dtos[i] = dto
	}

	if len(missingSeriesIDs) > 0 {
		seriesMap, err := s.repo.GetVirtualItemsByIDs(ctx, missingSeriesIDs)
		if err != nil {
			return nil, err
		}
		for i, row := range pageRows {
			if row.Item.SeriesVirtualID == "" {
				continue
			}
			seriesVI, ok := seriesMap[row.Item.SeriesVirtualID]
			if !ok {
				continue
			}
			if resumeStringVal(dtos[i]["SeriesName"]) == "" && seriesVI.Title != "" {
				dtos[i]["SeriesName"] = seriesVI.Title
			}
			if q.ImageTypeLimit != 0 && resumeStringVal(dtos[i]["SeriesPrimaryImageTag"]) == "" {
				if tag := resumeExtractPrimaryImageTag(seriesVI.ImageTagsJSON); tag != "" {
					dtos[i]["SeriesPrimaryImageTag"] = tag
				}
			}
		}
	}

	pageItems := make([]any, 0, len(pageRows))
	for i, row := range pageRows {
		dto := dtos[i]
		resumeApplyImageTypeLimit(dto, q.ImageTypeLimit)
		effRuntime := resumeEffectiveRuntime(row.Item.RuntimeTicks, row.State.RuntimeTicks)
		stateCopy := row.State
		dto["UserData"] = BuildUserDataMap(row.Item.ID, &stateCopy, effRuntime, row.Item.EditionTag, nil)
		pageItems = append(pageItems, dto)
	}

	return map[string]any{
		"Items":            pageItems,
		"TotalRecordCount": total,
		"StartIndex":       startIndex,
	}, nil
}

func resumeEffectiveRuntime(itemRuntimeTicks, stateRuntimeTicks int64) int64 {
	if itemRuntimeTicks > 0 {
		return itemRuntimeTicks
	}
	if stateRuntimeTicks > 0 {
		return stateRuntimeTicks
	}
	return 0
}

func resumeMatchesParentScope(item storage.VirtualItem, parentID string, scope map[string]struct{}) bool {
	if parentID == "" {
		return true
	}
	for _, candidate := range []string{item.ID, item.ParentVirtualID, item.SeriesVirtualID, item.SeasonVirtualID} {
		if candidate == "" {
			continue
		}
		if candidate == parentID {
			return true
		}
		if _, ok := scope[candidate]; ok {
			return true
		}
	}
	return false
}

func resumeMatchesItemFilters(item storage.VirtualItem, q ResumeQuery) bool {
	if len(q.IncludeItemTypes) > 0 && !resumeContainsFold(q.IncludeItemTypes, item.ItemType) {
		return false
	}
	if len(q.ExcludeItemTypes) > 0 && resumeContainsFold(q.ExcludeItemTypes, item.ItemType) {
		return false
	}
	if len(q.MediaTypes) > 0 {
		mediaType := resumeInferMediaType(item)
		if !resumeContainsFold(q.MediaTypes, mediaType) {
			return false
		}
	}
	return true
}

func resumeInferMediaType(item storage.VirtualItem) string {
	if mt := strings.TrimSpace(item.MediaType); mt != "" {
		return mt
	}
	switch strings.ToLower(strings.TrimSpace(item.ItemType)) {
	case "movie", "episode", "video":
		return "Video"
	case "audio":
		return "Audio"
	default:
		return ""
	}
}

func resumeContainsFold(values []string, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), target) {
			return true
		}
	}
	return false
}

func resumeApplyImageTypeLimit(dto map[string]any, limit int) {
	if dto == nil || limit < 0 {
		return
	}
	if limit == 0 {
		dto["ImageTags"] = map[string]any{}
		dto["BackdropImageTags"] = []any{}
		delete(dto, "ParentBackdropImageTags")
		delete(dto, "ParentLogoImageTag")
		delete(dto, "ParentThumbImageTag")
		delete(dto, "SeriesPrimaryImageTag")
		return
	}
	if v, ok := dto["BackdropImageTags"]; ok {
		dto["BackdropImageTags"] = resumeTruncateSliceValue(v, limit)
	}
	if v, ok := dto["ParentBackdropImageTags"]; ok {
		dto["ParentBackdropImageTags"] = resumeTruncateSliceValue(v, limit)
	}
}

func resumeTruncateSliceValue(v any, limit int) any {
	switch s := v.(type) {
	case []any:
		if len(s) > limit {
			out := make([]any, limit)
			copy(out, s[:limit])
			return out
		}
	case []string:
		if len(s) > limit {
			out := make([]string, limit)
			copy(out, s[:limit])
			return out
		}
	}
	return v
}

func resumeExtractPrimaryImageTag(imageTagsJSON string) string {
	if imageTagsJSON == "" || imageTagsJSON == "{}" {
		return ""
	}
	var tags map[string]any
	if err := json.Unmarshal([]byte(imageTagsJSON), &tags); err != nil {
		return ""
	}
	return resumeStringVal(tags["Primary"])
}

func resumeQueryGet(q url.Values, key string) (string, bool) {
	if len(q) == 0 {
		return "", false
	}
	if vals, ok := q[key]; ok {
		for _, v := range vals {
			if s := strings.TrimSpace(v); s != "" {
				return s, true
			}
		}
	}
	var matchedKeys []string
	for k := range q {
		if strings.EqualFold(k, key) {
			matchedKeys = append(matchedKeys, k)
		}
	}
	if len(matchedKeys) == 0 {
		return "", false
	}
	sort.Strings(matchedKeys)
	for _, k := range matchedKeys {
		for _, v := range q[k] {
			if s := strings.TrimSpace(v); s != "" {
				return s, true
			}
		}
	}
	return "", false
}

func resumeQueryCSV(q url.Values, key string) []string {
	if len(q) == 0 {
		return nil
	}
	var matchedKeys []string
	for k := range q {
		if strings.EqualFold(k, key) {
			matchedKeys = append(matchedKeys, k)
		}
	}
	if len(matchedKeys) == 0 {
		return nil
	}
	sort.Strings(matchedKeys)

	seen := make(map[string]struct{})
	var out []string
	for _, k := range matchedKeys {
		for _, raw := range q[k] {
			for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '|' }) {
				tok := strings.TrimSpace(part)
				if tok == "" {
					continue
				}
				lower := strings.ToLower(tok)
				if _, dup := seen[lower]; dup {
					continue
				}
				seen[lower] = struct{}{}
				out = append(out, tok)
			}
		}
	}
	return out
}

func resumeQueryInt(q url.Values, key string) (int, bool) {
	raw, ok := resumeQueryGet(q, key)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	return n, true
}

func resumeQueryBool(q url.Values, key string) (bool, bool) {
	raw, ok := resumeQueryGet(q, key)
	if !ok {
		return false, false
	}
	switch strings.ToLower(raw) {
	case "true", "1", "yes", "t":
		return true, true
	case "false", "0", "no", "f":
		return false, true
	default:
		return false, false
	}
}

func resumeStringVal(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func resumeInt64Val(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case uint64:
		return int64(n)
	case uint:
		return int64(n)
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
		if f, err := n.Float64(); err == nil {
			return int64(f)
		}
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return i
		}
	}
	return 0
}

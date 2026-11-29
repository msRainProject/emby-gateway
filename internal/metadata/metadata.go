package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"relay/internal/matcher"
	"relay/internal/storage"
)

var (
	ErrItemNotFound     = errors.New("virtual item not found")
	ErrItemUnauthorized = errors.New("virtual item not authorized for user")
)

// ResolvedMapping links a Relay VirtualItemID to a specific authorized upstream + item.
type ResolvedMapping struct {
	VirtualItemID  string
	UpstreamItemID string
	Authorized     storage.AuthorizedUpstream
	Mapping        storage.ItemMapping
}

// RewriteOptions provides optional library and TV hierarchy context during item rewriting
// so synced and federated items preserve upstream_library_id and unify across upstreams.
type RewriteOptions struct {
	UpstreamLibraryID string
	VirtualLibraryID  string
	KnownSeriesVID    string
	KnownSeasonVID    string
}

// Mapper manages persistent VirtualItemID & MediaSourceID mappings and rewrites Emby DTOs.
type Mapper struct {
	store *storage.Store
}

func NewMapper(store *storage.Store) *Mapper {
	return &Mapper{store: store}
}

// RewriteItem rewrites an upstream Emby BaseItemDto in place, replacing upstream IDs
// (Id, ParentId, SeriesId, SeasonId, MediaSources[].Id) with persistent Relay virtual IDs
// and stripping sensitive upstream filesystem paths.
func (m *Mapper) RewriteItem(ctx context.Context, upstreamID, serverID string, item map[string]any) (string, error) {
	return m.RewriteItemWithOptions(ctx, upstreamID, serverID, item, RewriteOptions{})
}

// RewriteItemWithOptions rewrites an upstream Emby BaseItemDto using optional library
// and TV hierarchy context (enabling cross-upstream deduplication & local metadata indexing).
func (m *Mapper) RewriteItemWithOptions(ctx context.Context, upstreamID, serverID string, item map[string]any, opts RewriteOptions) (string, error) {
	if item == nil {
		return "", nil
	}
	rawID := stringVal(item["Id"])
	if rawID == "" {
		return "", nil
	}

	resolved := make(map[string]string, 8)
	var parentVID, seriesVID, seasonVID string

	// Resolve SeriesId first (preferring KnownSeriesVID when caller already resolved the unified Series).
	if s := stringVal(item["SeriesId"]); s != "" {
		if opts.KnownSeriesVID != "" {
			seriesVID = opts.KnownSeriesVID
			resolved[s] = seriesVID
			item["SeriesId"] = seriesVID
		} else {
			seriesTitle := stringVal(item["SeriesName"])
			if seriesTitle == "" {
				seriesTitle = s
			}
			if id, err := m.store.EnsureVirtualItemMapping(ctx, upstreamID, s, "Series", seriesTitle); err == nil {
				seriesVID = id
				resolved[s] = id
				item["SeriesId"] = id
			}
		}
	} else if opts.KnownSeriesVID != "" {
		seriesVID = opts.KnownSeriesVID
	}

	// Resolve SeasonId (preferring KnownSeasonVID, or unifying via (seriesVID, seasonNumber) when known).
	if se := stringVal(item["SeasonId"]); se != "" {
		if opts.KnownSeasonVID != "" {
			seasonVID = opts.KnownSeasonVID
			resolved[se] = seasonVID
			item["SeasonId"] = seasonVID
		} else if seriesVID != "" && strings.EqualFold(stringVal(item["Type"]), "Episode") {
			seasonTitle := stringVal(item["SeasonName"])
			if seasonTitle == "" {
				seasonTitle = se
			}
			seasonNum := intVal(item["ParentIndexNumber"])
			if id, err := m.store.ResolveOrCreateVirtualItem(ctx, upstreamID, se, opts.UpstreamLibraryID, &storage.VirtualItem{
				ItemType:        "Season",
				Title:           seasonTitle,
				SeriesVirtualID: seriesVID,
				SeasonNumber:    seasonNum,
			}); err == nil {
				seasonVID = id
				resolved[se] = id
				item["SeasonId"] = id
			}
		} else {
			seasonTitle := stringVal(item["SeasonName"])
			if seasonTitle == "" {
				seasonTitle = se
			}
			if id, err := m.store.EnsureVirtualItemMapping(ctx, upstreamID, se, "Season", seasonTitle); err == nil {
				seasonVID = id
				resolved[se] = id
				item["SeasonId"] = id
			}
		}
	} else if opts.KnownSeasonVID != "" {
		seasonVID = opts.KnownSeasonVID
	}

	// Resolve ParentId. Reuse resolved Series/Season IDs, map upstream library roots strictly to
	// Relay Virtual Libraries (never minting raw upstream library Folders), and omit unmapped library roots.
	if p := stringVal(item["ParentId"]); p != "" {
		if cached, ok := resolved[p]; ok {
			parentVID = cached
			item["ParentId"] = cached
		} else if opts.VirtualLibraryID != "" && (opts.UpstreamLibraryID == "" || p == opts.UpstreamLibraryID) {
			parentVID = opts.VirtualLibraryID
			resolved[p] = parentVID
			item["ParentId"] = parentVID
		} else if mappedVL := m.store.GetMappedVirtualLibraryID(ctx, upstreamID, p); mappedVL != "" {
			parentVID = mappedVL
			resolved[p] = parentVID
			item["ParentId"] = parentVID
		} else if p == opts.UpstreamLibraryID {
			delete(item, "ParentId")
		} else if isUpLib, _ := m.store.UpstreamLibraryExists(ctx, upstreamID, p); isUpLib {
			delete(item, "ParentId")
		} else {
			if id, err := m.store.EnsureVirtualItemMapping(ctx, upstreamID, p, "Folder", p); err == nil {
				parentVID = id
				resolved[p] = id
				item["ParentId"] = id
			}
		}
	} else if opts.VirtualLibraryID != "" {
		parentVID = opts.VirtualLibraryID
		item["ParentId"] = parentVID
	}

	vi := extractVirtualItem(item, parentVID, seriesVID, seasonVID)
	vid, err := m.store.ResolveOrCreateVirtualItem(ctx, upstreamID, rawID, opts.UpstreamLibraryID, vi)
	if err != nil {
		return "", fmt.Errorf("resolve virtual item %s: %w", rawID, err)
	}
	resolved[rawID] = vid

	item["Id"] = vid
	if serverID != "" {
		item["ServerId"] = serverID
	}
	// Never expose upstream server filesystem paths to downstream clients.
	delete(item, "Path")

	// Rewrite fallback parent image pointers (used by clients on episode/season detail screens).
	for _, refKey := range []string{"ParentBackdropItemId", "ParentLogoItemId", "ParentThumbItemId"} {
		refRaw := stringVal(item[refKey])
		if refRaw == "" {
			continue
		}
		if cached, ok := resolved[refRaw]; ok {
			item[refKey] = cached
			continue
		}
		if id, err := m.store.EnsureVirtualItemMapping(ctx, upstreamID, refRaw, "Folder", refRaw); err == nil {
			resolved[refRaw] = id
			item[refKey] = id
		}
	}

	// Rewrite nested entity IDs (People, Studios, GenreItems, ArtistItems, AlbumArtists)
	// so actor headshots (/Items/{personId}/Images/Primary) and related lookups work seamlessly.
	m.rewriteNestedRefs(ctx, upstreamID, item, "People", "Person", resolved)
	m.rewriteNestedRefs(ctx, upstreamID, item, "Studios", "Studio", resolved)
	m.rewriteNestedRefs(ctx, upstreamID, item, "GenreItems", "Genre", resolved)
	m.rewriteNestedRefs(ctx, upstreamID, item, "ArtistItems", "MusicArtist", resolved)
	m.rewriteNestedRefs(ctx, upstreamID, item, "AlbumArtists", "MusicArtist", resolved)

	if rawSources, ok := item["MediaSources"].([]any); ok && len(rawSources) > 0 {
		for _, rawMS := range rawSources {
			msMap, ok := rawMS.(map[string]any)
			if !ok {
				continue
			}
			if _, err := m.RewriteMediaSource(ctx, vid, upstreamID, rawID, msMap); err != nil {
				return "", fmt.Errorf("rewrite media source for %s: %w", rawID, err)
			}
		}
	}

	return vid, nil
}

func (m *Mapper) rewriteNestedRefs(ctx context.Context, upstreamID string, item map[string]any, field, itemType string, resolved map[string]string) {
	arr, ok := item[field].([]any)
	if !ok || len(arr) == 0 {
		return
	}
	for _, elem := range arr {
		ref, ok := elem.(map[string]any)
		if !ok || ref == nil {
			continue
		}
		rawRefID := stringVal(ref["Id"])
		if rawRefID == "" {
			continue
		}
		if cached, ok := resolved[rawRefID]; ok {
			ref["Id"] = cached
			continue
		}
		title := stringVal(ref["Name"])
		if title == "" {
			title = rawRefID
		}
		if id, err := m.store.EnsureVirtualItemMapping(ctx, upstreamID, rawRefID, itemType, title); err == nil {
			resolved[rawRefID] = id
			ref["Id"] = id
		}
	}
}

// RewriteItems rewrites a slice of Emby BaseItemDtos (e.g. Items array inside QueryResult or Latest).
func (m *Mapper) RewriteItems(ctx context.Context, upstreamID, serverID string, items []any) error {
	return m.RewriteItemsWithOptions(ctx, upstreamID, serverID, items, RewriteOptions{})
}

func (m *Mapper) RewriteItemsWithOptions(ctx context.Context, upstreamID, serverID string, items []any, opts RewriteOptions) error {
	for _, elem := range items {
		if itemMap, ok := elem.(map[string]any); ok {
			if _, err := m.RewriteItemWithOptions(ctx, upstreamID, serverID, itemMap, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

// RewriteQueryResult rewrites a standard Emby QueryResult { Items: [...], TotalRecordCount: N }.
func (m *Mapper) RewriteQueryResult(ctx context.Context, upstreamID, serverID string, qr map[string]any) error {
	return m.RewriteQueryResultWithOptions(ctx, upstreamID, serverID, qr, RewriteOptions{})
}

func (m *Mapper) RewriteQueryResultWithOptions(ctx context.Context, upstreamID, serverID string, qr map[string]any, opts RewriteOptions) error {
	if qr == nil {
		return nil
	}
	if items, ok := qr["Items"].([]any); ok {
		return m.RewriteItemsWithOptions(ctx, upstreamID, serverID, items, opts)
	}
	return nil
}

// RewriteSearchHints rewrites an Emby SearchHintResult { SearchHints: [...], TotalRecordCount: N }.
func (m *Mapper) RewriteSearchHints(ctx context.Context, upstreamID string, res map[string]any) error {
	if res == nil {
		return nil
	}
	hints, ok := res["SearchHints"].([]any)
	if !ok {
		return nil
	}
	for _, elem := range hints {
		hint, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		rawID := stringVal(hint["ItemId"])
		if rawID == "" {
			rawID = stringVal(hint["Id"])
		}
		if rawID == "" {
			continue
		}
		var seriesVID string
		if sid := stringVal(hint["SeriesId"]); sid != "" {
			if svid, err := m.store.EnsureVirtualItemMapping(ctx, upstreamID, sid, "Series", stringVal(hint["Series"])); err == nil {
				seriesVID = svid
				hint["SeriesId"] = svid
			}
		}
		itemType := stringVal(hint["Type"])
		title := stringVal(hint["Name"])
		vi := &storage.VirtualItem{
			ItemType:        itemType,
			MediaType:       stringVal(hint["MediaType"]),
			Title:           title,
			SortName:        title,
			ProductionYear:  intVal(hint["ProductionYear"]),
			RuntimeTicks:    int64Val(hint["RunTimeTicks"]),
			EditionTag:      matcher.ExtractEditionTag(title),
			SeriesVirtualID: seriesVID,
			SeasonNumber:    intVal(hint["ParentIndexNumber"]),
			EpisodeNumber:   intVal(hint["IndexNumber"]),
		}
		if tag := stringVal(hint["PrimaryImageTag"]); tag != "" {
			if encoded, err := json.Marshal(map[string]string{"Primary": tag}); err == nil {
				vi.ImageTagsJSON = string(encoded)
			}
		}
		vid, err := m.store.ResolveOrCreateVirtualItem(ctx, upstreamID, rawID, "", vi)
		if err != nil {
			return err
		}
		hint["ItemId"] = vid
		hint["Id"] = vid
	}
	return nil
}

// BuildBaseItemDTO converts a locally indexed VirtualItem into a standard Emby BaseItemDto.
func BuildBaseItemDTO(vi storage.VirtualItem, serverID, parentLibraryID string) map[string]any {
	isFolder := strings.EqualFold(vi.ItemType, "Series") ||
		strings.EqualFold(vi.ItemType, "Season") ||
		strings.EqualFold(vi.ItemType, "CollectionFolder") ||
		strings.EqualFold(vi.ItemType, "Folder") ||
		strings.EqualFold(vi.ItemType, "BoxSet")

	mediaType := vi.MediaType
	if mediaType == "" && !isFolder {
		switch strings.ToLower(vi.ItemType) {
		case "movie", "episode", "video":
			mediaType = "Video"
		case "audio":
			mediaType = "Audio"
		}
	}

	dto := map[string]any{
		"Id":       vi.ID,
		"Name":     vi.Title,
		"Type":     vi.ItemType,
		"IsFolder": isFolder,
	}
	if serverID != "" {
		dto["ServerId"] = serverID
	}
	if mediaType != "" {
		dto["MediaType"] = mediaType
	}
	if vi.OriginalTitle != "" {
		dto["OriginalTitle"] = vi.OriginalTitle
	}
	if vi.SortName != "" {
		dto["SortName"] = vi.SortName
	} else {
		dto["SortName"] = vi.Title
	}
	if vi.ProductionYear > 0 {
		dto["ProductionYear"] = vi.ProductionYear
	}
	if vi.RuntimeTicks > 0 {
		dto["RunTimeTicks"] = vi.RuntimeTicks
	}
	if vi.DateCreated != "" {
		dto["DateCreated"] = vi.DateCreated
	}
	if vi.PremiereDate != "" {
		dto["PremiereDate"] = vi.PremiereDate
	}
	if vi.CommunityRating > 0 {
		dto["CommunityRating"] = vi.CommunityRating
	}
	if vi.Overview != "" {
		dto["Overview"] = vi.Overview
	}

	if parentLibraryID != "" {
		dto["ParentId"] = parentLibraryID
	} else if vi.SeasonVirtualID != "" {
		dto["ParentId"] = vi.SeasonVirtualID
	} else if vi.SeriesVirtualID != "" {
		dto["ParentId"] = vi.SeriesVirtualID
	}
	if vi.SeriesVirtualID != "" {
		dto["SeriesId"] = vi.SeriesVirtualID
	}
	if vi.SeasonVirtualID != "" {
		dto["SeasonId"] = vi.SeasonVirtualID
	}
	if strings.EqualFold(vi.ItemType, "Season") {
		dto["IndexNumber"] = vi.SeasonNumber
	} else if strings.EqualFold(vi.ItemType, "Episode") {
		dto["ParentIndexNumber"] = vi.SeasonNumber
		if vi.EpisodeNumber > 0 {
			dto["IndexNumber"] = vi.EpisodeNumber
		}
	}

	providerIDs := map[string]string{}
	if vi.TMDBID != "" {
		providerIDs["Tmdb"] = vi.TMDBID
	}
	if vi.IMDbID != "" {
		providerIDs["Imdb"] = vi.IMDbID
	}
	if vi.TVDBID != "" {
		providerIDs["Tvdb"] = vi.TVDBID
	}
	if len(providerIDs) > 0 {
		dto["ProviderIds"] = providerIDs
	}

	imageTags := map[string]any{}
	if vi.ImageTagsJSON != "" && vi.ImageTagsJSON != "{}" {
		_ = json.Unmarshal([]byte(vi.ImageTagsJSON), &imageTags)
	}
	dto["ImageTags"] = imageTags
	dto["BackdropImageTags"] = []any{}
	dto["UserData"] = map[string]any{
		"PlaybackPositionTicks": int64(0),
		"PlayCount":             0,
		"IsFavorite":            false,
		"Played":                false,
	}

	return dto
}

// SanitizeMediaSource removes all upstream filesystem paths, credentials, tokens, and raw
// upstream URLs from a MediaSource DTO, rewriting safe subtitle DeliveryUrls to Relay routes.
func SanitizeMediaSource(ms map[string]any, urlPrefix, virtualItemID, virtualMSID string) {
	if ms == nil {
		return
	}
	delete(ms, "Path")
	delete(ms, "DirectStreamUrl")
	delete(ms, "TranscodingUrl")
	delete(ms, "OpenToken")
	delete(ms, "RequiredHttpHeaders")
	delete(ms, "LiveStreamId")
	delete(ms, "TranscodingSubProtocol")
	delete(ms, "TranscodingContainer")

	streams, ok := ms["MediaStreams"].([]any)
	if !ok {
		return
	}
	prefix := strings.TrimRight(strings.TrimSpace(urlPrefix), "/")
	for _, elem := range streams {
		sm, ok := elem.(map[string]any)
		if !ok || sm == nil {
			continue
		}
		delete(sm, "Path")
		rawDelivery := stringVal(sm["DeliveryUrl"])
		if rawDelivery == "" {
			continue
		}
		if strings.EqualFold(stringVal(sm["Type"]), "Subtitle") {
			idx := intVal(sm["Index"])
			ext := subtitleExt(sm, rawDelivery)
			if idx >= 0 && ext != "" && virtualItemID != "" && virtualMSID != "" {
				sm["DeliveryUrl"] = fmt.Sprintf("%s/Videos/%s/%s/Subtitles/%d/Stream.%s",
					prefix,
					url.PathEscape(virtualItemID),
					url.PathEscape(virtualMSID),
					idx,
					ext,
				)
				continue
			}
		}
		delete(sm, "DeliveryUrl")
	}
}

func subtitleExt(sm map[string]any, rawDelivery string) string {
	if u, err := url.Parse(rawDelivery); err == nil {
		if ext := sanitizeAlphaNum(strings.TrimPrefix(path.Ext(u.Path), ".")); ext != "" {
			return ext
		}
	}
	return sanitizeAlphaNum(stringVal(sm["Codec"]))
}

func sanitizeAlphaNum(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// RewriteMediaSource persists a MediaSourceRecord and replaces ms["Id"] with its virtual ID,
// stripping upstream filesystem Path, credentials, and sensitive direct upstream URLs.
func (m *Mapper) RewriteMediaSource(ctx context.Context, virtualItemID, upstreamID, upstreamItemID string, ms map[string]any) (*storage.MediaSourceRecord, error) {
	if ms == nil {
		return nil, nil
	}
	rawMSID := stringVal(ms["Id"])
	if rawMSID == "" {
		rawMSID = upstreamItemID
	}

	rec := extractMediaSource(virtualItemID, upstreamID, upstreamItemID, rawMSID, ms)
	saved, err := m.store.UpsertMediaSource(ctx, rec)
	if err != nil {
		return nil, err
	}

	ms["Id"] = saved.ID
	ms["ItemId"] = virtualItemID
	ms["Protocol"] = "Http"
	SanitizeMediaSource(ms, "", virtualItemID, saved.ID)
	ms["SupportsDirectPlay"] = false
	ms["SupportsDirectStream"] = true
	ms["SupportsTranscoding"] = false
	return saved, nil
}

// ResolveAuthorizedMappings finds all upstream mappings for virtualItemID that the user
// is explicitly authorized to access.
func (m *Mapper) ResolveAuthorizedMappings(ctx context.Context, virtualItemID string, authorized []storage.AuthorizedUpstream) ([]ResolvedMapping, error) {
	mappings, err := m.store.GetItemMappingsByVirtualID(ctx, virtualItemID)
	if err != nil {
		return nil, err
	}
	if len(mappings) == 0 {
		return nil, ErrItemNotFound
	}

	authByUpstream := make(map[string]storage.AuthorizedUpstream, len(authorized))
	for _, au := range authorized {
		authByUpstream[au.Upstream.ID] = au
	}

	out := make([]ResolvedMapping, 0, len(mappings))
	for _, mp := range mappings {
		au, ok := authByUpstream[mp.UpstreamID]
		if !ok {
			continue
		}
		out = append(out, ResolvedMapping{
			VirtualItemID:  virtualItemID,
			UpstreamItemID: mp.UpstreamItemID,
			Authorized:     au,
			Mapping:        mp,
		})
	}
	if len(out) == 0 {
		return nil, ErrItemUnauthorized
	}
	return out, nil
}

func extractVirtualItem(item map[string]any, parentVID, seriesVID, seasonVID string) *storage.VirtualItem {
	itemType := stringVal(item["Type"])
	title := stringVal(item["Name"])
	sortName := stringVal(item["SortName"])
	if sortName == "" {
		sortName = title
	}
	seasonNum := intVal(item["ParentIndexNumber"])
	episodeNum := intVal(item["IndexNumber"])
	if strings.EqualFold(itemType, "Season") {
		seasonNum = intVal(item["IndexNumber"])
		episodeNum = 0
	}

	imgTagsJSON := "{}"
	if tags, ok := item["ImageTags"].(map[string]any); ok && len(tags) > 0 {
		if encoded, err := json.Marshal(tags); err == nil {
			imgTagsJSON = string(encoded)
		}
	}

	vi := &storage.VirtualItem{
		ItemType:        itemType,
		MediaType:       stringVal(item["MediaType"]),
		Title:           title,
		OriginalTitle:   stringVal(item["OriginalTitle"]),
		SortName:        sortName,
		ProductionYear:  intVal(item["ProductionYear"]),
		RuntimeTicks:    int64Val(item["RunTimeTicks"]),
		DateCreated:     stringVal(item["DateCreated"]),
		PremiereDate:    stringVal(item["PremiereDate"]),
		CommunityRating: floatVal(item["CommunityRating"]),
		EditionTag:      matcher.ExtractEditionTag(title),
		Overview:        stringVal(item["Overview"]),
		ImageTagsJSON:   imgTagsJSON,
		ParentVirtualID: parentVID,
		SeriesVirtualID: seriesVID,
		SeasonVirtualID: seasonVID,
		SeasonNumber:    seasonNum,
		EpisodeNumber:   episodeNum,
	}
	if pids, ok := item["ProviderIds"].(map[string]any); ok {
		for k, v := range pids {
			val := strings.TrimSpace(stringVal(v))
			if val == "" {
				continue
			}
			switch strings.ToLower(k) {
			case "tmdb":
				vi.TMDBID = val
			case "imdb":
				vi.IMDbID = val
			case "tvdb":
				vi.TVDBID = val
			}
		}
	}
	return vi
}

func extractMediaSource(virtualItemID, upstreamID, upstreamItemID, rawMSID string, ms map[string]any) *storage.MediaSourceRecord {
	msName := stringVal(ms["Name"])
	rec := &storage.MediaSourceRecord{
		VirtualItemID:         virtualItemID,
		UpstreamID:            upstreamID,
		UpstreamItemID:        upstreamItemID,
		UpstreamMediaSourceID: rawMSID,
		Container:             strings.ToLower(stringVal(ms["Container"])),
		Protocol:              "Http",
		Bitrate:               int64Val(ms["Bitrate"]),
		SizeBytes:             int64Val(ms["Size"]),
		EditionTag:            matcher.ExtractEditionTag(msName),
	}
	var videoDisplayTitle string
	if streams, ok := ms["MediaStreams"].([]any); ok {
		for _, elem := range streams {
			sm, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			switch strings.ToLower(stringVal(sm["Type"])) {
			case "video":
				if rec.VideoCodec == "" {
					rec.VideoCodec = strings.ToLower(stringVal(sm["Codec"]))
					rec.Width = intVal(sm["Width"])
					rec.Height = intVal(sm["Height"])
					videoDisplayTitle = firstNonEmptyStr(stringVal(sm["DisplayTitle"]), stringVal(sm["Title"]))
					rec.HDRFormat = normalizeHDRFormat(
						stringVal(sm["VideoRangeType"]),
						stringVal(sm["VideoRange"]),
						videoDisplayTitle,
						msName,
					)
				}
			case "audio":
				if rec.AudioCodec == "" {
					rec.AudioCodec = strings.ToLower(stringVal(sm["Codec"]))
				}
			case "subtitle":
				rec.SubtitleCount++
			}
		}
	}
	if rec.Width == 0 && rec.Height == 0 {
		rec.Height = inferHeightFromText(firstNonEmptyStr(videoDisplayTitle, msName))
	}
	if rec.HDRFormat == "" {
		rec.HDRFormat = normalizeHDRFormat("", "", videoDisplayTitle, msName)
	}
	// Never persist raw unredacted upstream MediaSource payloads (which may contain upstream
	// tokens, OpenToken, RequiredHttpHeaders, or private paths) into plaintext SQLite.
	rec.RawSourceJSON = "{}"
	return rec
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func normalizeHDRFormat(videoRangeType, videoRange, displayTitle, sourceName string) string {
	explicitSDR := false
	for _, raw := range []string{videoRangeType, videoRange} {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" || s == "unknown" || s == "none" {
			continue
		}
		if s == "sdr" {
			explicitSDR = true
			continue
		}
		switch {
		case strings.Contains(s, "doviwithhdr10plus") || (strings.Contains(s, "dovi") && strings.Contains(s, "hdr10+")):
			return "Dolby Vision / HDR10+"
		case strings.Contains(s, "doviwithhdr10") || (strings.Contains(s, "dovi") && strings.Contains(s, "hdr10")):
			return "Dolby Vision / HDR10"
		case strings.Contains(s, "dovi") || strings.Contains(s, "dolby"):
			return "Dolby Vision"
		case strings.Contains(s, "hdr10plus") || strings.Contains(s, "hdr10+"):
			return "HDR10+"
		case strings.Contains(s, "hdr10"):
			return "HDR10"
		case strings.Contains(s, "hlg"):
			return "HLG"
		case strings.Contains(s, "hdr"):
			// If generic "HDR", check displayTitle/sourceName for a more specific subtype before falling back.
			if specific := detectHDRFromText(displayTitle + " " + sourceName); specific != "" {
				return specific
			}
			return "HDR"
		}
	}
	if explicitSDR {
		return ""
	}
	return detectHDRFromText(displayTitle + " " + sourceName)
}

func detectHDRFromText(text string) string {
	lower := strings.ToLower(text)
	if strings.TrimSpace(lower) == "" {
		return ""
	}
	hasDV := strings.Contains(lower, "dolby vision") ||
		strings.Contains(lower, "dolbyvision") ||
		strings.Contains(lower, "dovi") ||
		containsToken(lower, "dv")
	hasHDR10Plus := strings.Contains(lower, "hdr10+") || strings.Contains(lower, "hdr10plus")
	hasHDR10 := strings.Contains(lower, "hdr10")
	hasHLG := containsToken(lower, "hlg")
	hasHDR := containsToken(lower, "hdr")

	switch {
	case hasDV && hasHDR10Plus:
		return "Dolby Vision / HDR10+"
	case hasDV && hasHDR10:
		return "Dolby Vision / HDR10"
	case hasDV:
		return "Dolby Vision"
	case hasHDR10Plus:
		return "HDR10+"
	case hasHDR10:
		return "HDR10"
	case hasHLG:
		return "HLG"
	case hasHDR:
		return "HDR"
	default:
		return ""
	}
}

func inferHeightFromText(text string) int {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "2160p") || containsToken(lower, "4k") || containsToken(lower, "uhd"):
		return 2160
	case strings.Contains(lower, "1440p") || containsToken(lower, "2k"):
		return 1440
	case strings.Contains(lower, "1080p") || strings.Contains(lower, "1080i"):
		return 1080
	case strings.Contains(lower, "720p"):
		return 720
	case strings.Contains(lower, "576p"):
		return 576
	case strings.Contains(lower, "480p"):
		return 480
	default:
		return 0
	}
}

func containsToken(lower, token string) bool {
	if token == "" || lower == "" {
		return false
	}
	start := 0
	for {
		idx := strings.Index(lower[start:], token)
		if idx < 0 {
			return false
		}
		abs := start + idx
		leftOK := abs == 0 || !isAlphaNum(lower[abs-1])
		end := abs + len(token)
		rightOK := end == len(lower) || !isAlphaNum(lower[end])
		if leftOK && rightOK {
			return true
		}
		start = abs + 1
	}
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// ResolutionLabel converts video dimensions into a concise human-readable resolution tag,
// handling letterboxed 4K/1080p aspect ratios accurately via width checks.
func ResolutionLabel(width, height int) string {
	switch {
	case width >= 3800 || height >= 2000:
		return "4K"
	case width >= 2500 || height >= 1400:
		return "1440P"
	case width >= 1900 || height >= 1000:
		return "1080P"
	case width >= 1260 || height >= 700:
		return "720P"
	case height > 0:
		return fmt.Sprintf("%dP", height)
	default:
		return ""
	}
}

// FormatMediaSourceQuality returns a concise quality description derived purely from observed
// upstream MediaSource metadata (e.g. "4K Dolby Vision", "4K HDR10", "1080P HEVC").
func FormatMediaSourceQuality(rec storage.MediaSourceRecord) string {
	res := ResolutionLabel(rec.Width, rec.Height)
	hdr := strings.TrimSpace(rec.HDRFormat)
	if strings.EqualFold(hdr, "SDR") {
		hdr = ""
	}
	parts := make([]string, 0, 4)
	if res != "" && hdr != "" {
		parts = append(parts, res+" "+hdr)
	} else if res != "" {
		parts = append(parts, res)
	} else if hdr != "" {
		parts = append(parts, hdr)
	}
	if rec.VideoCodec != "" && hdr == "" {
		parts = append(parts, strings.ToUpper(rec.VideoCodec))
	}
	if rec.EditionTag != "" {
		parts = append(parts, rec.EditionTag)
	}
	if len(parts) == 0 && rec.Container != "" {
		parts = append(parts, strings.ToUpper(rec.Container))
	}
	return strings.Join(parts, " · ")
}

// FormatMediaSourceDisplayName constructs a clean Emby client version label combining the
// upstream server name, real media quality specification, optional bitrate, and status suffix.
func FormatMediaSourceDisplayName(upstreamName string, rec storage.MediaSourceRecord, statusSuffix string) string {
	parts := make([]string, 0, 4)
	if name := strings.TrimSpace(upstreamName); name != "" {
		parts = append(parts, name)
	}
	if qual := FormatMediaSourceQuality(rec); qual != "" {
		parts = append(parts, qual)
	}
	if rec.Bitrate > 0 {
		mbps := float64(rec.Bitrate) / 1_000_000.0
		if mbps >= 1.0 {
			parts = append(parts, fmt.Sprintf("%.1f Mbps", mbps))
		}
	}
	label := strings.Join(parts, " · ")
	if statusSuffix != "" {
		if label != "" {
			return label + " [" + statusSuffix + "]"
		}
		return statusSuffix
	}
	return label
}

func stringVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func intVal(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
	}
	return 0
}

func int64Val(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
	}
	return 0
}

func floatVal(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f
		}
	}
	return 0
}

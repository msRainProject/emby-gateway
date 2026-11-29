package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"relay/internal/metadata"
	"relay/internal/quota"
	"relay/internal/scheduler"
	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	adminMediaProbeConc    = 4
	adminMediaProbeTimeout = 5 * time.Second
	adminMediaProbeBudget  = 8 * time.Second
	adminPosterMaxBytes    = 4 << 20 // 4 MiB
	adminPosterTimeout     = 8 * time.Second
)

// ProbeSummary reports honest attempt/success/failure counts for an Admin media-source probe.
type ProbeSummary struct {
	Attempted int `json:"attempted"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
}

// AggregatedMediaSourceSpec describes a single sanitized MediaSource observed from an upstream.
type AggregatedMediaSourceSpec struct {
	ID            string `json:"id"`
	Container     string `json:"container"`
	VideoCodec    string `json:"video_codec"`
	AudioCodec    string `json:"audio_codec"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	HDRFormat     string `json:"hdr_format"`
	Bitrate       int64  `json:"bitrate"`
	SizeBytes     int64  `json:"size_bytes"`
	EditionTag    string `json:"edition_tag"`
	SubtitleCount int    `json:"subtitle_count"`
	QualityLabel  string `json:"quality_label"`
}

// AggregatedUpstreamSourceView describes one upstream's availability, quality, and real live
// scheduler status for a deduplicated virtual media item.
type AggregatedUpstreamSourceView struct {
	UpstreamID         string                      `json:"upstream_id"`
	UpstreamName       string                      `json:"upstream_name"`
	UpstreamItemID     string                      `json:"upstream_item_id"`
	UpstreamLibraryID  string                      `json:"upstream_library_id"`
	VirtualLibraryID   string                      `json:"virtual_library_id"`
	VirtualLibraryName string                      `json:"virtual_library_name"`
	MatchMethod        string                      `json:"match_method"`
	MatchConfidence    float64                     `json:"match_confidence"`
	Status             string                      `json:"status"` // auto_primary | standby | quota_full | offline | unavailable
	StatusReason       string                      `json:"status_reason,omitempty"`
	Score              float64                     `json:"score"`
	Priority           int                         `json:"priority"`
	LatencyMS          int                         `json:"latency_ms"`
	HealthStatus       string                      `json:"health_status"`
	ActiveSessions     int                         `json:"active_sessions"`
	MaxSessions        int                         `json:"max_sessions"`
	Probed             bool                        `json:"probed"`
	QualityLabel       string                      `json:"quality_label"`
	MediaSources       []AggregatedMediaSourceSpec `json:"media_sources"`
}

// AggregatedMediaItemView represents a deduplicated movie or series with all its aggregated
// upstream playback sources and live scheduling status.
type AggregatedMediaItemView struct {
	ID                 string                         `json:"id"`
	ItemType           string                         `json:"item_type"`
	Title              string                         `json:"title"`
	OriginalTitle      string                         `json:"original_title"`
	ProductionYear     int                            `json:"production_year"`
	TMDBID             string                         `json:"tmdb_id"`
	IMDbID             string                         `json:"imdb_id"`
	TVDBID             string                         `json:"tvdb_id"`
	EditionTag         string                         `json:"edition_tag"`
	HasPoster          bool                           `json:"has_poster"`
	VirtualLibraryID   string                         `json:"virtual_library_id"`
	VirtualLibraryName string                         `json:"virtual_library_name"`
	UpstreamCount      int                            `json:"upstream_count"`
	SourceCount        int                            `json:"source_count"`
	ProbedCount        int                            `json:"probed_count"`
	DecisionReason     string                         `json:"decision_reason"`
	Sources            []AggregatedUpstreamSourceView `json:"sources"`
}

// AggregatedMediaResponse is returned by GET /api/v1/libraries/media.
type AggregatedMediaResponse struct {
	Items            []AggregatedMediaItemView `json:"items"`
	Total            int                       `json:"total"`
	MultiSourceTotal int                       `json:"multi_source_total"`
	QuotaScope       string                    `json:"quota_scope"`
}

type aggregatedRuntimeSnapshot struct {
	upstreamsByID map[string]storage.Upstream
	healthByUp    map[string]storage.UpstreamHealth
	accountByUp   map[string]storage.UpstreamAccount
	vlibByID      map[string]storage.VirtualLibrary
	vlibByPair    map[string]string // upstream_id:upstream_library_id -> virtual_library_id
	upActive      map[string]int
	accActive     map[string]int
}

func (s *Service) buildAggregatedRuntimeSnapshot(ctx context.Context) (*aggregatedRuntimeSnapshot, error) {
	upstreams, err := s.store.ListUpstreams(ctx)
	if err != nil {
		return nil, err
	}
	vlibs, _ := s.store.ListVirtualLibraries(ctx)
	libMappings, _ := s.store.ListLibraryMappings(ctx, "", "")
	activeSessions, _ := s.store.ListPlaybackSessions(ctx, true, "", 0)

	snap := &aggregatedRuntimeSnapshot{
		upstreamsByID: make(map[string]storage.Upstream, len(upstreams)),
		healthByUp:    make(map[string]storage.UpstreamHealth, len(upstreams)),
		accountByUp:   make(map[string]storage.UpstreamAccount, len(upstreams)),
		vlibByID:      make(map[string]storage.VirtualLibrary, len(vlibs)),
		vlibByPair:    make(map[string]string, len(libMappings)),
		upActive:      make(map[string]int, len(activeSessions)),
		accActive:     make(map[string]int, len(activeSessions)),
	}
	for _, u := range upstreams {
		snap.upstreamsByID[u.ID] = u
		if h, hErr := s.store.GetUpstreamHealth(ctx, u.ID); hErr == nil && h != nil {
			snap.healthByUp[u.ID] = *h
		}
		if accs, accErr := s.store.ListUpstreamAccounts(ctx, u.ID); accErr == nil && len(accs) > 0 {
			sort.SliceStable(accs, func(i, j int) bool {
				if accs[i].Enabled != accs[j].Enabled {
					return accs[i].Enabled
				}
				return accs[i].Status == "active" && accs[j].Status != "active"
			})
			snap.accountByUp[u.ID] = accs[0]
		}
	}
	for _, vl := range vlibs {
		snap.vlibByID[vl.ID] = vl
	}
	for _, lm := range libMappings {
		if lm.Status == "mapped" && lm.VirtualLibraryID != nil && *lm.VirtualLibraryID != "" {
			snap.vlibByPair[lm.UpstreamID+":"+lm.UpstreamLibraryID] = *lm.VirtualLibraryID
		}
	}
	for _, ps := range activeSessions {
		snap.upActive[ps.UpstreamID]++
		snap.accActive[ps.UpstreamAccountID]++
	}
	return snap, nil
}

// ListAggregatedMedia returns deduplicated media items enriched with real upstream mappings,
// stored MediaSource quality specifications, and live scheduler evaluations.
func (s *Service) ListAggregatedMedia(ctx context.Context, p storage.AggregatedMediaListParams) (*AggregatedMediaResponse, error) {
	listRes, err := s.store.ListAggregatedVirtualItems(ctx, p)
	if err != nil {
		return nil, err
	}
	snap, err := s.buildAggregatedRuntimeSnapshot(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]AggregatedMediaItemView, 0, len(listRes.Rows))
	for _, row := range listRes.Rows {
		view, err := s.assembleAggregatedMediaItem(ctx, row.Item, snap)
		if err != nil {
			continue
		}
		items = append(items, *view)
	}

	return &AggregatedMediaResponse{
		Items:            items,
		Total:            listRes.Total,
		MultiSourceTotal: listRes.MultiSourceTotal,
		QuotaScope:       quota.ScopeLocalTracked,
	}, nil
}

// GetAggregatedMediaItem loads a single deduplicated VirtualItem with all live source states.
func (s *Service) GetAggregatedMediaItem(ctx context.Context, virtualItemID string) (*AggregatedMediaItemView, error) {
	vi, err := s.store.GetVirtualItem(ctx, virtualItemID)
	if err != nil {
		return nil, err
	}
	snap, err := s.buildAggregatedRuntimeSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	return s.assembleAggregatedMediaItem(ctx, *vi, snap)
}

func (s *Service) assembleAggregatedMediaItem(ctx context.Context, vi storage.VirtualItem, snap *aggregatedRuntimeSnapshot) (*AggregatedMediaItemView, error) {
	mappings, err := s.store.GetItemMappingsByVirtualID(ctx, vi.ID)
	if err != nil {
		return nil, err
	}
	mediaSources, _ := s.store.ListMediaSourcesByVirtualItemID(ctx, vi.ID)

	msByUp := make(map[string][]storage.MediaSourceRecord)
	for _, ms := range mediaSources {
		msByUp[ms.UpstreamID] = append(msByUp[ms.UpstreamID], ms)
	}

	// Deduplicate multiple mappings from the same upstream (keep highest confidence / mapped one).
	mappingByUp := make(map[string]storage.ItemMapping, len(mappings))
	for _, mp := range mappings {
		existing, ok := mappingByUp[mp.UpstreamID]
		if !ok || mp.MatchConfidence > existing.MatchConfidence ||
			(existing.UpstreamLibraryID == "" && mp.UpstreamLibraryID != "") {
			mappingByUp[mp.UpstreamID] = mp
		}
	}

	now := time.Now().UTC()
	candidates := make([]scheduler.Candidate, 0, len(mappingByUp))
	for upID, mp := range mappingByUp {
		up, hasUp := snap.upstreamsByID[upID]
		if !hasUp {
			continue
		}
		acc := snap.accountByUp[upID]
		health := snap.healthByUp[upID]
		if health.Status == "" {
			health.Status = "unknown"
		}
		var bestBitrate int64
		var bestHeight int
		for _, ms := range msByUp[upID] {
			if ms.Bitrate > bestBitrate {
				bestBitrate = ms.Bitrate
			}
			if ms.Height > bestHeight {
				bestHeight = ms.Height
			}
		}
		globalMode := "auto"
		if rawMode, modeErr := s.store.GetSetting(ctx, "transport_default_mode"); modeErr == nil {
			var parsed string
			if json.Unmarshal([]byte(rawMode), &parsed) == nil && parsed != "" {
				globalMode = strings.ToLower(strings.TrimSpace(parsed))
			}
		}
		effMode := strings.ToLower(strings.TrimSpace(up.TransportMode))
		if effMode == "" || effMode == "inherit" {
			effMode = globalMode
		}
		dirElig := up.AllowDirectRedirect &&
			!up.DirectIPBound &&
			effMode != "proxy" &&
			(up.DirectRedirectStatus == "supported" || up.DirectRedirectStatus == "conditional") &&
			up.DirectCheckExpiresAt != nil && up.DirectCheckExpiresAt.After(now)
		candidates = append(candidates, scheduler.Candidate{
			Authorized: storage.AuthorizedUpstream{
				Upstream: up,
				Account:  acc,
				Health:   health,
				Permission: storage.UserPermission{
					Enabled:     true,
					CanPlayback: true,
				},
			},
			UpstreamItemID:         mp.UpstreamItemID,
			ActiveUpstreamSessions: snap.upActive[upID],
			ActiveAccountSessions:  snap.accActive[acc.ID],
			Bitrate:                bestBitrate,
			Height:                 bestHeight,
			DirectRedirectEligible: dirElig,
			DirectRedirectStatus:   up.DirectRedirectStatus,
		})
	}

	dec, _ := scheduler.Select(scheduler.Policy{Mode: scheduler.ModeAuto}, candidates)
	evalByUp := make(map[string]scheduler.Evaluation, len(dec.Evaluations))
	for _, ev := range dec.Evaluations {
		evalByUp[ev.UpstreamID] = ev
	}
	selectedUp := ""
	if dec.Selected != nil {
		selectedUp = dec.Selected.Authorized.Upstream.ID
	}

	sources := make([]AggregatedUpstreamSourceView, 0, len(mappingByUp))
	primaryVLibID := ""
	primaryVLibName := ""
	probedCount := 0
	totalMediaSourceCount := 0

	for upID, mp := range mappingByUp {
		up, hasUp := snap.upstreamsByID[upID]
		if !hasUp {
			continue
		}
		acc := snap.accountByUp[upID]
		health := snap.healthByUp[upID]
		if health.Status == "" {
			health.Status = "unknown"
		}
		ev := evalByUp[upID]

		status := "standby"
		statusReason := ev.ExcludedReason
		switch {
		case upID == selectedUp:
			status = "auto_primary"
			statusReason = dec.Reason
		case !ev.Eligible:
			lowReason := strings.ToLower(ev.ExcludedReason)
			switch {
			case strings.Contains(lowReason, "quota full"):
				status = "quota_full"
			case strings.Contains(lowReason, "offline"):
				status = "offline"
			default:
				status = "unavailable"
			}
		default:
			status = "standby"
		}

		// Report the actually limiting resource's local_tracked usage/cap so quota_full cards
		// never display an unrelated 0/N counter.
		upUsed, upCap := snap.upActive[upID], up.MaxPlaybackSessions
		accUsed, accCap := snap.accActive[acc.ID], acc.MaxPlaybackSessions
		activeSess, maxSess := upUsed, upCap
		switch {
		case upCap > 0 && upUsed >= upCap:
			activeSess, maxSess = upUsed, upCap
		case accCap > 0 && accUsed >= accCap:
			activeSess, maxSess = accUsed, accCap
		case accCap > 0 && (upCap == 0 || (accCap-accUsed) < (upCap-upUsed)):
			activeSess, maxSess = accUsed, accCap
		case upCap > 0:
			activeSess, maxSess = upUsed, upCap
		default:
			if accUsed > activeSess {
				activeSess = accUsed
			}
		}

		rawSpecs := msByUp[upID]
		sort.SliceStable(rawSpecs, func(i, j int) bool {
			if rawSpecs[i].Height != rawSpecs[j].Height {
				return rawSpecs[i].Height > rawSpecs[j].Height
			}
			return rawSpecs[i].Bitrate > rawSpecs[j].Bitrate
		})
		specs := make([]AggregatedMediaSourceSpec, 0, len(rawSpecs))
		for _, rec := range rawSpecs {
			specs = append(specs, AggregatedMediaSourceSpec{
				ID:            rec.ID,
				Container:     rec.Container,
				VideoCodec:    rec.VideoCodec,
				AudioCodec:    rec.AudioCodec,
				Width:         rec.Width,
				Height:        rec.Height,
				HDRFormat:     rec.HDRFormat,
				Bitrate:       rec.Bitrate,
				SizeBytes:     rec.SizeBytes,
				EditionTag:    rec.EditionTag,
				SubtitleCount: rec.SubtitleCount,
				QualityLabel:  metadata.FormatMediaSourceQuality(rec),
			})
		}
		probed := len(specs) > 0
		bestQuality := ""
		if probed {
			probedCount++
			bestQuality = specs[0].QualityLabel
			totalMediaSourceCount += len(specs)
		} else {
			totalMediaSourceCount++
		}

		vlid := snap.vlibByPair[upID+":"+mp.UpstreamLibraryID]
		vlName := ""
		if vlid != "" {
			if vl, ok := snap.vlibByID[vlid]; ok {
				vlName = vl.Name
			}
			if primaryVLibID == "" {
				primaryVLibID = vlid
				primaryVLibName = vlName
			}
		}

		sources = append(sources, AggregatedUpstreamSourceView{
			UpstreamID:         upID,
			UpstreamName:       up.Name,
			UpstreamItemID:     mp.UpstreamItemID,
			UpstreamLibraryID:  mp.UpstreamLibraryID,
			VirtualLibraryID:   vlid,
			VirtualLibraryName: vlName,
			MatchMethod:        mp.MatchMethod,
			MatchConfidence:    mp.MatchConfidence,
			Status:             status,
			StatusReason:       statusReason,
			Score:              ev.Score,
			Priority:           up.Priority,
			LatencyMS:          health.LatencyMS,
			HealthStatus:       health.Status,
			ActiveSessions:     activeSess,
			MaxSessions:        maxSess,
			Probed:             probed,
			QualityLabel:       bestQuality,
			MediaSources:       specs,
		})
	}

	sort.SliceStable(sources, func(i, j int) bool {
		ri, rj := sourceStatusRank(sources[i].Status), sourceStatusRank(sources[j].Status)
		if ri != rj {
			return ri < rj
		}
		if sources[i].Score != sources[j].Score {
			return sources[i].Score > sources[j].Score
		}
		if sources[i].Priority != sources[j].Priority {
			return sources[i].Priority < sources[j].Priority
		}
		return sources[i].UpstreamName < sources[j].UpstreamName
	})

	hasPoster := false
	if vi.ImageTagsJSON != "" && vi.ImageTagsJSON != "{}" {
		var tags map[string]any
		if json.Unmarshal([]byte(vi.ImageTagsJSON), &tags) == nil {
			if p, ok := tags["Primary"].(string); ok && strings.TrimSpace(p) != "" {
				hasPoster = true
			}
		}
	}
	if !hasPoster && len(sources) > 0 {
		hasPoster = true // Primary image can still be fetched directly from upstream item ID
	}

	return &AggregatedMediaItemView{
		ID:                 vi.ID,
		ItemType:           vi.ItemType,
		Title:              vi.Title,
		OriginalTitle:      vi.OriginalTitle,
		ProductionYear:     vi.ProductionYear,
		TMDBID:             vi.TMDBID,
		IMDbID:             vi.IMDbID,
		TVDBID:             vi.TVDBID,
		EditionTag:         vi.EditionTag,
		HasPoster:          hasPoster,
		VirtualLibraryID:   primaryVLibID,
		VirtualLibraryName: primaryVLibName,
		UpstreamCount:      len(sources),
		SourceCount:        totalMediaSourceCount,
		ProbedCount:        probedCount,
		DecisionReason:     dec.Reason,
		Sources:            sources,
	}, nil
}

func sourceStatusRank(st string) int {
	switch st {
	case "auto_primary":
		return 0
	case "standby":
		return 1
	case "quota_full":
		return 2
	case "offline":
		return 3
	default:
		return 4
	}
}

// ProbeAggregatedMediaSources concurrently fetches read-only GetItem(Fields=MediaSources) from
// all enabled mapped upstreams for virtualItemID within a bounded end-to-end deadline, persists
// sanitized MediaSourceRecords, and returns the freshly evaluated view plus honest probe counts.
func (s *Service) ProbeAggregatedMediaSources(ctx context.Context, virtualItemID string) (*AggregatedMediaItemView, ProbeSummary, error) {
	if s.upClient == nil || s.accounts == nil {
		return nil, ProbeSummary{}, errors.New("upstream client unavailable")
	}
	if _, err := s.store.GetVirtualItem(ctx, virtualItemID); err != nil {
		return nil, ProbeSummary{}, err
	}
	mappings, err := s.store.GetItemMappingsByVirtualID(ctx, virtualItemID)
	if err != nil {
		return nil, ProbeSummary{}, err
	}
	snap, err := s.buildAggregatedRuntimeSnapshot(ctx)
	if err != nil {
		return nil, ProbeSummary{}, err
	}

	// Deduplicate by upstream_id.
	seenUp := make(map[string]struct{}, len(mappings))
	uniqueMappings := make([]storage.ItemMapping, 0, len(mappings))
	for _, mp := range mappings {
		if _, dup := seenUp[mp.UpstreamID]; dup {
			continue
		}
		seenUp[mp.UpstreamID] = struct{}{}
		uniqueMappings = append(uniqueMappings, mp)
	}

	fanCtx, fanCancel := context.WithTimeout(ctx, adminMediaProbeBudget)
	defer fanCancel()

	var attempted, succeeded, failed atomic.Int32
	sem := make(chan struct{}, adminMediaProbeConc)
	var wg sync.WaitGroup
	for _, mp := range uniqueMappings {
		up, ok := snap.upstreamsByID[mp.UpstreamID]
		if !ok || !up.Enabled {
			continue
		}
		if h, ok := snap.healthByUp[up.ID]; ok && h.Status == "offline" {
			continue
		}
		attempted.Add(1)
		wg.Add(1)
		go func(m storage.ItemMapping, u storage.Upstream) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-fanCtx.Done():
				failed.Add(1)
				return
			}
			defer func() { <-sem }()

			subCtx, cancel := context.WithTimeout(fanCtx, adminMediaProbeTimeout)
			defer cancel()

			cc, credRow, err := s.buildServiceCallContext(subCtx, &u)
			if err != nil {
				failed.Add(1)
				return
			}
			q := url.Values{"Fields": {"MediaSources"}}
			res, callErr := s.upClient.GetItem(subCtx, cc, m.UpstreamItemID, q)
			if callErr != nil && upstream.CategoryOf(callErr) == upstream.CategoryTokenExpired &&
				strings.TrimSpace(cc.Account.UpstreamUsername) != "" && cc.Password != "" {
				if reauthErr := s.refreshServiceCallContext(subCtx, &cc, credRow); reauthErr == nil {
					res, callErr = s.upClient.GetItem(subCtx, cc, m.UpstreamItemID, q)
				}
			}
			if callErr != nil || res == nil {
				failed.Add(1)
				return
			}
			rawMSList, _ := res["MediaSources"].([]any)
			savedAny := false
			for _, elem := range rawMSList {
				msMap, ok := elem.(map[string]any)
				if !ok || msMap == nil {
					continue
				}
				if rec, rwErr := s.mapper.RewriteMediaSource(subCtx, virtualItemID, u.ID, m.UpstreamItemID, msMap); rwErr == nil && rec != nil {
					savedAny = true
				}
			}
			if savedAny || len(rawMSList) == 0 {
				succeeded.Add(1)
			} else {
				failed.Add(1)
			}
		}(mp, up)
	}
	wg.Wait()

	summary := ProbeSummary{
		Attempted: int(attempted.Load()),
		Succeeded: int(succeeded.Load()),
		Failed:    int(failed.Load()),
	}
	if summary.Succeeded > 0 && s.cacheStore != nil {
		s.cacheStore.InvalidateAll()
	}
	view, err := s.GetAggregatedMediaItem(ctx, virtualItemID)
	return view, summary, err
}

// FetchMediaPoster fetches the primary poster image for virtualItemID from the healthiest mapped
// upstream using SSRF-guarded OpenStream, validating safe raster image MIME types and a 4 MiB cap.
func (s *Service) FetchMediaPoster(ctx context.Context, virtualItemID string, maxWidth int) (string, []byte, error) {
	if s.upClient == nil || s.accounts == nil {
		return "", nil, errors.New("upstream client unavailable")
	}
	mappings, err := s.store.GetItemMappingsByVirtualID(ctx, virtualItemID)
	if err != nil || len(mappings) == 0 {
		return "", nil, storage.ErrNotFound
	}
	snap, err := s.buildAggregatedRuntimeSnapshot(ctx)
	if err != nil {
		return "", nil, err
	}

	type posterCandidate struct {
		up     storage.Upstream
		itemID string
		rank   int
	}
	cands := make([]posterCandidate, 0, len(mappings))
	seenUp := make(map[string]struct{}, len(mappings))
	for _, mp := range mappings {
		if _, dup := seenUp[mp.UpstreamID]; dup {
			continue
		}
		seenUp[mp.UpstreamID] = struct{}{}
		up, ok := snap.upstreamsByID[mp.UpstreamID]
		if !ok || !up.Enabled {
			continue
		}
		rank := 1
		if h, ok := snap.healthByUp[up.ID]; ok {
			switch h.Status {
			case "online":
				rank = 0
			case "degraded":
				rank = 2
			case "offline":
				rank = 3
			}
		}
		cands = append(cands, posterCandidate{up: up, itemID: mp.UpstreamItemID, rank: rank})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		return cands[i].up.Priority < cands[j].up.Priority
	})

	if maxWidth <= 0 || maxWidth > 1200 {
		maxWidth = 360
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
		subCtx, cancel := context.WithTimeout(ctx, adminPosterTimeout)
		cc, credRow, err := s.buildServiceCallContext(subCtx, &cand.up)
		if err != nil {
			cancel()
			continue
		}
		apiPath := "/Items/" + url.PathEscape(cand.itemID) + "/Images/Primary"
		resp, _, callErr := s.upClient.OpenStream(subCtx, cc, http.MethodGet, apiPath, q, nil)
		if callErr != nil && upstream.CategoryOf(callErr) == upstream.CategoryTokenExpired &&
			strings.TrimSpace(cc.Account.UpstreamUsername) != "" && cc.Password != "" {
			if reauthErr := s.refreshServiceCallContext(subCtx, &cc, credRow); reauthErr == nil {
				resp, _, callErr = s.upClient.OpenStream(subCtx, cc, http.MethodGet, apiPath, q, nil)
			}
		}
		if callErr != nil || resp == nil {
			cancel()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			cancel()
			continue
		}
		ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		if !isSafeRasterImageMIME(ct) {
			resp.Body.Close()
			cancel()
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, adminPosterMaxBytes+1))
		resp.Body.Close()
		cancel()
		if readErr != nil || len(body) == 0 || len(body) > adminPosterMaxBytes {
			continue
		}
		return ct, body, nil
	}
	return "", nil, fmt.Errorf("poster unavailable")
}

func isSafeRasterImageMIME(ct string) bool {
	switch ct {
	case "image/jpeg", "image/jpg", "image/png", "image/webp", "image/gif", "image/avif":
		return true
	default:
		return false
	}
}

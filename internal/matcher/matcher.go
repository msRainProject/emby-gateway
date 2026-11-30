package matcher

import (
	"fmt"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// MediaSignature captures identifying attributes of an upstream media item for
// cross-upstream deduplication and stable virtual item indexing.
type MediaSignature struct {
	ItemType         string
	Title            string
	OriginalTitle    string
	ProductionYear   int
	RuntimeTicks     int64
	TMDBID           string
	IMDbID           string
	TVDBID           string
	SeriesVirtualID  string
	SeasonNumber     int
	EpisodeNumber    int
	EpisodeNumberEnd int
	EditionTag       string
}

type MatchResult struct {
	Matched    bool
	Confidence float64
	Method     string
	Reason     string
}

// Compare computes a conservative match score between two media signatures.
// Low-confidence matches, explicit provider-ID conflicts, multi-episode packs vs single episodes,
// and distinct editions are never auto-merged.
func Compare(a, b MediaSignature) MatchResult {
	if !strings.EqualFold(strings.TrimSpace(a.ItemType), strings.TrimSpace(b.ItemType)) {
		return MatchResult{Reason: "item_type_mismatch"}
	}
	// Distinct cut/edition/special tags stay separate (e.g. Director's Cut vs Theatrical, 剧场版 vs 正片).
	if !strings.EqualFold(strings.TrimSpace(a.EditionTag), strings.TrimSpace(b.EditionTag)) {
		return MatchResult{Reason: "edition_mismatch"}
	}

	// Episode/Season numbers and multi-episode pack spans must match for TV hierarchy items.
	if strings.EqualFold(a.ItemType, "Episode") {
		if a.SeasonNumber != b.SeasonNumber || a.EpisodeNumber != b.EpisodeNumber {
			return MatchResult{Reason: "episode_number_mismatch"}
		}
		if effectiveEpisodeEnd(a.EpisodeNumber, a.EpisodeNumberEnd) != effectiveEpisodeEnd(b.EpisodeNumber, b.EpisodeNumberEnd) {
			return MatchResult{Reason: "multi_episode_span_mismatch"}
		}
		if a.SeriesVirtualID != "" && b.SeriesVirtualID != "" && a.SeriesVirtualID != b.SeriesVirtualID {
			return MatchResult{Reason: "series_mismatch"}
		}
	} else if strings.EqualFold(a.ItemType, "Season") {
		if a.SeasonNumber != b.SeasonNumber {
			return MatchResult{Reason: "season_number_mismatch"}
		}
		if a.SeriesVirtualID != "" && b.SeriesVirtualID != "" && a.SeriesVirtualID != b.SeriesVirtualID {
			return MatchResult{Reason: "series_mismatch"}
		}
	}

	// Reject explicit provider-ID conflicts before attempting any match or heuristic fallback.
	aTMDB, bTMDB := strings.TrimSpace(a.TMDBID), strings.TrimSpace(b.TMDBID)
	aIMDb, bIMDb := strings.TrimSpace(a.IMDbID), strings.TrimSpace(b.IMDbID)
	aTVDB, bTVDB := strings.TrimSpace(a.TVDBID), strings.TrimSpace(b.TVDBID)

	if aTMDB != "" && bTMDB != "" && !strings.EqualFold(aTMDB, bTMDB) {
		return MatchResult{Reason: fmt.Sprintf("tmdb_conflict:%s!=%s", aTMDB, bTMDB)}
	}
	if aIMDb != "" && bIMDb != "" && !strings.EqualFold(aIMDb, bIMDb) {
		return MatchResult{Reason: fmt.Sprintf("imdb_conflict:%s!=%s", aIMDb, bIMDb)}
	}
	if aTVDB != "" && bTVDB != "" && !strings.EqualFold(aTVDB, bTVDB) {
		return MatchResult{Reason: fmt.Sprintf("tvdb_conflict:%s!=%s", aTVDB, bTVDB)}
	}

	// Priority 1: Non-conflicting TMDB ID
	if aTMDB != "" && strings.EqualFold(aTMDB, bTMDB) {
		return MatchResult{Matched: true, Confidence: 0.99, Method: "tmdb_id", Reason: "tmdb:" + aTMDB}
	}
	// Priority 2: Non-conflicting IMDb ID
	if aIMDb != "" && strings.EqualFold(aIMDb, bIMDb) {
		return MatchResult{Matched: true, Confidence: 0.98, Method: "imdb_id", Reason: "imdb:" + strings.ToLower(aIMDb)}
	}
	// Priority 3: Non-conflicting TVDB ID
	if aTVDB != "" && strings.EqualFold(aTVDB, bTVDB) {
		return MatchResult{Matched: true, Confidence: 0.97, Method: "tvdb_id", Reason: "tvdb:" + aTVDB}
	}

	// Priority 3b: Unified TV hierarchy match (same virtual Series + Season/Episode numbers).
	if strings.EqualFold(a.ItemType, "Season") {
		if a.SeriesVirtualID != "" && a.SeriesVirtualID == b.SeriesVirtualID {
			return MatchResult{
				Matched:    true,
				Confidence: 0.99,
				Method:     "series_season",
				Reason:     fmt.Sprintf("series=%s S%02d", a.SeriesVirtualID, a.SeasonNumber),
			}
		}
		return MatchResult{Reason: "missing_series_identity"}
	}
	if strings.EqualFold(a.ItemType, "Episode") {
		if a.SeriesVirtualID != "" && a.SeriesVirtualID == b.SeriesVirtualID && a.EpisodeNumber > 0 {
			return MatchResult{
				Matched:    true,
				Confidence: 0.98,
				Method:     "series_episode",
				Reason:     fmt.Sprintf("series=%s S%02dE%02d", a.SeriesVirtualID, a.SeasonNumber, a.EpisodeNumber),
			}
		}
		return MatchResult{Reason: "missing_episode_identity"}
	}

	// Priority 4 & 5: Normalized OriginalTitle / localized Title + exact ProductionYear (+ runtime check).
	// Applies only to top-level Movie / Series when no stronger identifier contradicts the match.
	if a.ProductionYear > 0 && a.ProductionYear == b.ProductionYear {
		method, reason := matchNormalizedTitles(a, b)
		if method != "" {
			if a.RuntimeTicks > 0 && b.RuntimeTicks > 0 {
				diff := a.RuntimeTicks - b.RuntimeTicks
				if diff < 0 {
					diff = -diff
				}
				// > 10 minutes runtime divergence likely indicates a different cut/edition.
				if diff > 10*60*10_000_000 {
					return MatchResult{Matched: false, Confidence: 0.45, Method: "runtime_mismatch", Reason: "runtime_divergence>10m"}
				}
			}
			conf := 0.86
			if method == "original_title_year" {
				conf = 0.90
			}
			return MatchResult{
				Matched:    true,
				Confidence: conf,
				Method:     method,
				Reason:     fmt.Sprintf("%s (%d)", reason, a.ProductionYear),
			}
		}
	}
	return MatchResult{Reason: "no_confident_match"}
}

func effectiveEpisodeEnd(start, end int) int {
	if end > start {
		return end
	}
	return start
}

func matchNormalizedTitles(a, b MediaSignature) (method, reason string) {
	oa := NormalizeTitle(a.OriginalTitle)
	ob := NormalizeTitle(b.OriginalTitle)
	oaCompact := strings.ReplaceAll(oa, " ", "")
	obCompact := strings.ReplaceAll(ob, " ", "")

	// Priority 4: Normalized OriginalTitle + Year
	if oaCompact != "" && oaCompact == obCompact {
		return "original_title_year", "original_title:" + oa
	}

	ta := NormalizeTitle(a.Title)
	tb := NormalizeTitle(b.Title)
	taCompact := strings.ReplaceAll(ta, " ", "")
	tbCompact := strings.ReplaceAll(tb, " ", "")

	// Cross-field match (localized title on one upstream == original title on another)
	if taCompact != "" && obCompact != "" && taCompact == obCompact {
		return "original_title_year", "title=original_title:" + ta
	}
	if oaCompact != "" && tbCompact != "" && oaCompact == tbCompact {
		return "original_title_year", "original_title=title:" + tb
	}

	// Priority 5: Normalized localized Title + Year
	if taCompact != "" && taCompact == tbCompact {
		return "title_year", "title:" + ta
	}
	return "", ""
}

// ExtractEditionTag detects explicit film/anime edition, cut, or special work markers while
// ignoring technical quality tags (4K, 2160p, 1080p, HDR, DV, REMUX) so different resolutions
// of the same work aggregate into a single virtual item with multiple media sources.
func ExtractEditionTag(title string) string {
	normalized := strings.ToLower(strings.TrimSpace(FoldTraditionalChinese(norm.NFKC.String(title))))
	if normalized == "" {
		return ""
	}
	editionMarkers := []struct {
		needle string
		tag    string
	}{
		{"director's cut", "directors_cut"},
		{"directors cut", "directors_cut"},
		{"导演剪辑版", "directors_cut"},
		{"extended cut", "extended"},
		{"extended edition", "extended"},
		{"加长版", "extended"},
		{"final cut", "final_cut"},
		{"终极剪辑版", "final_cut"},
		{"ultimate cut", "ultimate_cut"},
		{"theatrical cut", "theatrical"},
		{"theatrical edition", "theatrical"},
		{"院线版", "theatrical"},
		{"unrated", "unrated"},
		{"未删减版", "unrated"},
		{"imax edition", "imax"},
		{"special edition", "special_edition"},
		{"特别版", "special_edition"},
		{"剧场版", "theatrical_movie"},
		{"特别篇", "special_episode"},
		{"番外篇", "spinoff"},
		{"番外", "spinoff"},
	}
	for _, m := range editionMarkers {
		if strings.Contains(normalized, m.needle) {
			return m.tag
		}
	}
	// Word-bounded anime OVA / OAD markers so substrings inside normal words never false-trigger.
	for _, tok := range strings.FieldsFunc(normalized, func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	}) {
		switch tok {
		case "ova":
			return "ova"
		case "oad":
			return "oad"
		}
	}
	return ""
}

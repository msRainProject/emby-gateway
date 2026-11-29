package matcher

import (
	"strings"
	"unicode"
)

// MediaSignature captures identifying attributes of an upstream media item for
// cross-upstream deduplication and stable virtual item indexing.
type MediaSignature struct {
	ItemType        string
	Title           string
	OriginalTitle   string
	ProductionYear  int
	RuntimeTicks    int64
	TMDBID          string
	IMDbID          string
	TVDBID          string
	SeriesVirtualID string
	SeasonNumber    int
	EpisodeNumber   int
	EditionTag      string
}

type MatchResult struct {
	Matched    bool
	Confidence float64
	Method     string
}

// Compare computes a conservative match score between two media signatures.
// Low-confidence matches or distinct editions are never auto-merged.
func Compare(a, b MediaSignature) MatchResult {
	if !strings.EqualFold(a.ItemType, b.ItemType) {
		return MatchResult{}
	}
	// Distinct cut/edition tags (e.g. "Director's Cut" vs "Theatrical" or untagged theatrical) stay separate.
	if !strings.EqualFold(strings.TrimSpace(a.EditionTag), strings.TrimSpace(b.EditionTag)) {
		return MatchResult{}
	}
	// Episode/Season numbers must match for TV hierarchy items.
	if strings.EqualFold(a.ItemType, "Episode") {
		if a.SeasonNumber != b.SeasonNumber || a.EpisodeNumber != b.EpisodeNumber {
			return MatchResult{}
		}
		if a.SeriesVirtualID != "" && b.SeriesVirtualID != "" && a.SeriesVirtualID != b.SeriesVirtualID {
			return MatchResult{}
		}
	} else if strings.EqualFold(a.ItemType, "Season") {
		if a.SeasonNumber != b.SeasonNumber {
			return MatchResult{}
		}
		if a.SeriesVirtualID != "" && b.SeriesVirtualID != "" && a.SeriesVirtualID != b.SeriesVirtualID {
			return MatchResult{}
		}
	}

	// Reject explicit provider-ID conflicts before attempting any match or heuristic fallback.
	if a.TMDBID != "" && b.TMDBID != "" && !strings.EqualFold(a.TMDBID, b.TMDBID) {
		return MatchResult{}
	}
	if a.IMDbID != "" && b.IMDbID != "" && !strings.EqualFold(a.IMDbID, b.IMDbID) {
		return MatchResult{}
	}
	if a.TVDBID != "" && b.TVDBID != "" && !strings.EqualFold(a.TVDBID, b.TVDBID) {
		return MatchResult{}
	}

	// Priority 1: TMDB ID
	if a.TMDBID != "" && a.TMDBID == b.TMDBID {
		return MatchResult{Matched: true, Confidence: 0.99, Method: "tmdb_id"}
	}
	// Priority 2: IMDb ID
	if a.IMDbID != "" && strings.EqualFold(a.IMDbID, b.IMDbID) {
		return MatchResult{Matched: true, Confidence: 0.98, Method: "imdb_id"}
	}
	// Priority 3: TVDB ID
	if a.TVDBID != "" && a.TVDBID == b.TVDBID {
		return MatchResult{Matched: true, Confidence: 0.97, Method: "tvdb_id"}
	}

	// Priority 3b: Unified TV hierarchy match (same virtual Series + Season/Episode numbers).
	if strings.EqualFold(a.ItemType, "Season") {
		if a.SeriesVirtualID != "" && a.SeriesVirtualID == b.SeriesVirtualID {
			return MatchResult{Matched: true, Confidence: 0.99, Method: "series_season"}
		}
		return MatchResult{}
	}
	if strings.EqualFold(a.ItemType, "Episode") {
		if a.SeriesVirtualID != "" && a.SeriesVirtualID == b.SeriesVirtualID && a.EpisodeNumber > 0 {
			return MatchResult{Matched: true, Confidence: 0.98, Method: "series_episode"}
		}
		return MatchResult{}
	}

	// Priority 4: Normalized title / original title + exact production year (+ runtime sanity check).
	// Applies only to top-level Movie / Series when no stronger identifier contradicts the match.
	if a.ProductionYear > 0 && a.ProductionYear == b.ProductionYear && titlesMatch(a, b) {
		if a.RuntimeTicks > 0 && b.RuntimeTicks > 0 {
			diff := a.RuntimeTicks - b.RuntimeTicks
			if diff < 0 {
				diff = -diff
			}
			// > 10 minutes runtime divergence likely indicates a different cut/edition.
			if diff > 10*60*10_000_000 {
				return MatchResult{Matched: false, Confidence: 0.45, Method: "runtime_mismatch"}
			}
		}
		return MatchResult{Matched: true, Confidence: 0.86, Method: "title_year"}
	}
	return MatchResult{}
}

func titlesMatch(a, b MediaSignature) bool {
	ta := NormalizeTitle(a.Title)
	tb := NormalizeTitle(b.Title)
	if ta != "" && ta == tb {
		return true
	}
	oa := NormalizeTitle(a.OriginalTitle)
	ob := NormalizeTitle(b.OriginalTitle)
	if oa != "" && oa == ob {
		return true
	}
	if ta != "" && ob != "" && ta == ob {
		return true
	}
	if oa != "" && tb != "" && oa == tb {
		return true
	}
	return false
}

// ExtractEditionTag detects explicit film edition / cut markers while ignoring
// technical quality tags (4K, 2160p, 1080p, HDR, DV, REMUX) so different resolutions
// of the same cut still aggregate into a single virtual item with multiple media sources.
func ExtractEditionTag(title string) string {
	lower := strings.ToLower(strings.TrimSpace(title))
	if lower == "" {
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
	}
	for _, m := range editionMarkers {
		if strings.Contains(lower, m.needle) {
			return m.tag
		}
	}
	return ""
}

func NormalizeTitle(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

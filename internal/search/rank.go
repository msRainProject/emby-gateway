package search

import (
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"relay/internal/matcher"
)

// RelevanceScore computes a deterministic, NFKC + Simplified/Traditional Chinese aware
// relevance score in [0, 1000] for one deduplicated media item against a search query.
// Source count is intentionally NEVER part of this score so multi-source noise never
// outranks an exact title match.
func RelevanceScore(rawQuery, title, originalTitle, sortName string) int {
	nq := matcher.NormalizeQuery(rawQuery)
	if nq == "" {
		return 0
	}
	cq := strings.ReplaceAll(nq, " ", "")
	qTokens := strings.Fields(nq)

	best := 0
	scoreField := func(raw string, weightBias int, allowCleanedExact bool) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		nf := matcher.NormalizeQuery(raw)
		cf := strings.ReplaceAll(nf, " ", "")
		if cf == "" {
			return
		}

		// Tier 1: Exact normalized match
		if nf == nq || cf == cq {
			if s := 1000 - weightBias; s > best {
				best = s
			}
			return
		}

		// Tier 1b: Exact cleaned title match (ignores trailing release tags/year like "4K REMUX (2014)")
		if allowCleanedExact {
			cl := matcher.NormalizeTitle(raw)
			ccl := strings.ReplaceAll(cl, " ", "")
			if cl == nq || ccl == cq {
				if s := 960 - weightBias; s > best {
					best = s
				}
				return
			}
		}

		qLen := utf8.RuneCountInString(cq)
		fLen := utf8.RuneCountInString(cf)
		closeness := 0
		if fLen > 0 && qLen > 0 {
			closeness = (qLen * 50) / fLen
			if closeness > 50 {
				closeness = 50
			}
		}

		// Tier 2: Prefix match
		if strings.HasPrefix(nf, nq) || strings.HasPrefix(cf, cq) {
			if s := 900 + closeness - weightBias; s > best {
				best = s
			}
			return
		}

		// Tier 3: Contiguous substring match
		if strings.Contains(nf, nq) || strings.Contains(cf, cq) {
			if s := 800 + closeness - weightBias; s > best {
				best = s
			}
			return
		}

		// Tier 4 & 5: Multi-token / CJK character coverage
		if len(qTokens) > 1 {
			matched := 0
			for _, tok := range qTokens {
				if strings.Contains(nf, tok) || strings.Contains(cf, tok) {
					matched++
				}
			}
			if matched == len(qTokens) {
				if s := 700 + closeness - weightBias; s > best {
					best = s
				}
				return
			}
			if matched > 0 {
				ratio := (matched * 100) / len(qTokens)
				if s := 400 + ratio - weightBias; s > best {
					best = s
				}
				return
			}
		}

		// Single-token CJK character subsequence / overlap fallback (e.g., partial CJK terms)
		if qLen >= 2 {
			matchedRunes := 0
			for _, r := range cq {
				if strings.ContainsRune(cf, r) {
					matchedRunes++
				}
			}
			if matchedRunes == qLen {
				if s := 650 + closeness - weightBias; s > best {
					best = s
				}
			} else if matchedRunes*2 >= qLen {
				ratio := (matchedRunes * 100) / qLen
				if s := 300 + ratio - weightBias; s > best {
					best = s
				}
			}
		}
	}

	scoreField(title, 0, true)
	scoreField(originalTitle, 20, true)
	scoreField(sortName, 30, false)
	if best < 0 {
		best = 0
	}
	return best
}

// SortVirtualMedia sorts deduplicated media globally before pagination slicing.
// Explicit client SortBy takes precedence; otherwise deterministic relevance ranking is used.
func SortVirtualMedia(items []*VirtualMedia, query, sortBy string, desc bool) {
	if len(items) <= 1 {
		return
	}
	primary := strings.ToLower(strings.TrimSpace(sortBy))
	if idx := strings.IndexByte(primary, ','); idx >= 0 {
		primary = strings.TrimSpace(primary[:idx])
	}

	// Default / relevance ranking
	if primary == "" || primary == "relevance" || primary == "default" {
		sort.SliceStable(items, func(i, j int) bool {
			a, b := items[i], items[j]
			if a.RelevanceScore != b.RelevanceScore {
				return a.RelevanceScore > b.RelevanceScore
			}
			// Tie-break: primary playable/catalog types (Movie/Series) ahead of nested/secondary items.
			ta, tb := typeRankPriority(a.ItemType), typeRankPriority(b.ItemType)
			if ta != tb {
				return ta < tb
			}
			if a.ProductionYear != b.ProductionYear {
				return a.ProductionYear > b.ProductionYear
			}
			na := matcher.NormalizeQuery(a.Title)
			nb := matcher.NormalizeQuery(b.Title)
			if na != nb {
				return na < nb
			}
			return a.VirtualItemID < b.VirtualItemID
		})
		return
	}

	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var cmp int
		switch primary {
		case "datecreated":
			ta, tb := parseTimestamp(a.DateCreated), parseTimestamp(b.DateCreated)
			switch {
			case ta.Before(tb):
				cmp = -1
			case ta.After(tb):
				cmp = 1
			}
		case "premieredate":
			ta, tb := parseTimestamp(a.PremiereDate), parseTimestamp(b.PremiereDate)
			switch {
			case ta.Before(tb):
				cmp = -1
			case ta.After(tb):
				cmp = 1
			}
		case "productionyear":
			switch {
			case a.ProductionYear < b.ProductionYear:
				cmp = -1
			case a.ProductionYear > b.ProductionYear:
				cmp = 1
			}
		case "communityrating":
			switch {
			case a.CommunityRating < b.CommunityRating:
				cmp = -1
			case a.CommunityRating > b.CommunityRating:
				cmp = 1
			}
		case "runtime":
			switch {
			case a.RuntimeTicks < b.RuntimeTicks:
				cmp = -1
			case a.RuntimeTicks > b.RuntimeTicks:
				cmp = 1
			}
		case "sortname", "name", "isfolderorsortname":
			sa := strings.ToLower(firstNonEmpty(a.SortName, a.Title))
			sb := strings.ToLower(firstNonEmpty(b.SortName, b.Title))
			cmp = strings.Compare(sa, sb)
		default:
			if a.RelevanceScore != b.RelevanceScore {
				if a.RelevanceScore > b.RelevanceScore {
					cmp = 1
				} else {
					cmp = -1
				}
			}
		}
		if cmp == 0 {
			if a.RelevanceScore != b.RelevanceScore {
				return a.RelevanceScore > b.RelevanceScore
			}
			return a.VirtualItemID < b.VirtualItemID
		}
		if desc {
			return cmp > 0
		}
		return cmp < 0
	})
}

func typeRankPriority(itemType string) int {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "movie", "series":
		return 0
	case "boxset", "musicartist", "musicalbum":
		return 1
	case "season":
		return 2
	case "episode":
		return 3
	default:
		return 4
	}
}

func parseTimestamp(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

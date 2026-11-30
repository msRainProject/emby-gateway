package matcher

import "testing"

func TestCompare(t *testing.T) {
	a := MediaSignature{ItemType: "Movie", Title: "Dune: Part Two", ProductionYear: 2024, TMDBID: "693134"}
	b := MediaSignature{ItemType: "Movie", Title: "Dune Part Two", ProductionYear: 2024, TMDBID: "693134"}
	if r := Compare(a, b); !r.Matched || r.Method != "tmdb_id" {
		t.Fatalf("expected tmdb_id match, got %+v", r)
	}

	// IMDb and TVDB ID matching
	imdbA := MediaSignature{ItemType: "Movie", Title: "Inception", ProductionYear: 2010, IMDbID: "tt1375666"}
	imdbB := MediaSignature{ItemType: "Movie", Title: "盗梦空间", ProductionYear: 2010, IMDbID: "TT1375666"}
	if r := Compare(imdbA, imdbB); !r.Matched || r.Method != "imdb_id" {
		t.Fatalf("expected imdb_id match, got %+v", r)
	}

	tvdbA := MediaSignature{ItemType: "Series", Title: "Severance", ProductionYear: 2022, TVDBID: "371980"}
	tvdbB := MediaSignature{ItemType: "Series", Title: "人生切割术", ProductionYear: 2022, TVDBID: "371980"}
	if r := Compare(tvdbA, tvdbB); !r.Matched || r.Method != "tvdb_id" {
		t.Fatalf("expected tvdb_id match, got %+v", r)
	}

	// Bilingual Title / OriginalTitle cross-matching with ProductionYear
	biA := MediaSignature{ItemType: "Movie", Title: "沙丘2", OriginalTitle: "Dune: Part Two", ProductionYear: 2024}
	biB := MediaSignature{ItemType: "Movie", Title: "Dune: Part Two", ProductionYear: 2024}
	if r := Compare(biA, biB); !r.Matched || r.Method != "original_title_year" || r.Confidence < 0.85 {
		t.Fatalf("expected bilingual original_title_year match, got %+v", r)
	}

	// Simplified vs Traditional Chinese + NFKC + release noise stripping with exact year
	stA := MediaSignature{ItemType: "Movie", Title: "星際穿越（2014）4K REMUX HDR10+", ProductionYear: 2014}
	stB := MediaSignature{ItemType: "Movie", Title: "星际穿越 [1080P] WEB-DL", ProductionYear: 2014}
	if r := Compare(stA, stB); !r.Matched || r.Method != "title_year" {
		t.Fatalf("expected Simp/Trad + noise-stripped title_year match, got %+v", r)
	}

	// Same title, different year (Dune 1984 vs Dune 2021) must NEVER merge
	dune1984 := MediaSignature{ItemType: "Movie", Title: "沙丘", OriginalTitle: "Dune", ProductionYear: 1984}
	dune2021 := MediaSignature{ItemType: "Movie", Title: "沙丘", OriginalTitle: "Dune", ProductionYear: 2021}
	if r := Compare(dune1984, dune2021); r.Matched {
		t.Fatalf("expected Dune 1984 vs Dune 2021 not to merge, got %+v", r)
	}

	// Low confidence without year must not auto-merge
	noYearA := MediaSignature{ItemType: "Movie", Title: "The Gift"}
	noYearB := MediaSignature{ItemType: "Movie", Title: "The Gift"}
	if r := Compare(noYearA, noYearB); r.Matched {
		t.Fatalf("expected low-confidence yearless titles not to merge, got %+v", r)
	}

	// Large runtime divergence rejects title_year match
	rtA := MediaSignature{ItemType: "Movie", Title: "Heat", ProductionYear: 1995, RuntimeTicks: 100 * 60 * 10_000_000}
	rtB := MediaSignature{ItemType: "Movie", Title: "Heat", ProductionYear: 1995, RuntimeTicks: 170 * 60 * 10_000_000}
	if r := Compare(rtA, rtB); r.Matched {
		t.Fatalf("expected large runtime divergence not to merge, got %+v", r)
	}

	// Distinct editions (including one-sided tagged vs untagged) must not auto-merge even when TMDB ID matches
	c := MediaSignature{ItemType: "Movie", Title: "Blade Runner", ProductionYear: 1982, TMDBID: "78", EditionTag: "Final Cut"}
	d := MediaSignature{ItemType: "Movie", Title: "Blade Runner", ProductionYear: 1982, TMDBID: "78", EditionTag: "Theatrical"}
	if r := Compare(c, d); r.Matched {
		t.Fatalf("expected distinct editions not to merge, got %+v", r)
	}
	dUntagged := MediaSignature{ItemType: "Movie", Title: "Blade Runner", ProductionYear: 1982, TMDBID: "78", EditionTag: ""}
	if r := Compare(c, dUntagged); r.Matched {
		t.Fatalf("expected tagged cut vs untagged copy not to merge, got %+v", r)
	}

	// Conflicting populated TMDB / IMDb / TVDB IDs must NEVER fall through to title+year auto-merge
	confA := MediaSignature{ItemType: "Movie", Title: "The Awakening", ProductionYear: 2011, TMDBID: "11111"}
	confB := MediaSignature{ItemType: "Movie", Title: "The Awakening", ProductionYear: 2011, TMDBID: "22222"}
	if r := Compare(confA, confB); r.Matched {
		t.Fatalf("expected conflicting TMDB IDs not to fall through to title_year, got %+v", r)
	}
	confIMDbA := MediaSignature{ItemType: "Movie", Title: "Dune", ProductionYear: 2021, IMDbID: "tt0087182"}
	confIMDbB := MediaSignature{ItemType: "Movie", Title: "Dune", ProductionYear: 2021, IMDbID: "tt1160419"}
	if r := Compare(confIMDbA, confIMDbB); r.Matched {
		t.Fatalf("expected conflicting IMDb IDs not to merge, got %+v", r)
	}

	// TV Hierarchy: unified Season & Episode under the same SeriesVirtualID
	s1A := MediaSignature{ItemType: "Season", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, Title: "Season 1"}
	s1B := MediaSignature{ItemType: "Season", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, Title: "第 1 季"}
	if r := Compare(s1A, s1B); !r.Matched || r.Method != "series_season" {
		t.Fatalf("expected series_season match, got %+v", r)
	}

	// Season 0 specials must never merge with Season 1
	s0 := MediaSignature{ItemType: "Season", SeriesVirtualID: "ser-vid-1", SeasonNumber: 0, Title: "Specials"}
	if r := Compare(s0, s1A); r.Matched {
		t.Fatalf("expected Season 0 specials not to merge with Season 1, got %+v", r)
	}
	epSpecial := MediaSignature{ItemType: "Episode", SeriesVirtualID: "ser-vid-1", SeasonNumber: 0, EpisodeNumber: 1}
	epRegular := MediaSignature{ItemType: "Episode", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, EpisodeNumber: 1}
	if r := Compare(epSpecial, epRegular); r.Matched {
		t.Fatalf("expected S00E01 special not to merge with S01E01, got %+v", r)
	}

	// Multi-episode pack (E01-E02) must never merge with single E01
	epSingle := MediaSignature{ItemType: "Episode", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, EpisodeNumber: 1, EpisodeNumberEnd: 0}
	epMulti := MediaSignature{ItemType: "Episode", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, EpisodeNumber: 1, EpisodeNumberEnd: 2}
	if r := Compare(epSingle, epMulti); r.Matched {
		t.Fatalf("expected multi-episode pack E01-E02 not to merge with single E01, got %+v", r)
	}

	ep1A := MediaSignature{ItemType: "Episode", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, EpisodeNumber: 3, Title: "In Perpetuity"}
	ep1B := MediaSignature{ItemType: "Episode", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, EpisodeNumber: 3, Title: "永生"}
	if r := Compare(ep1A, ep1B); !r.Matched || r.Method != "series_episode" {
		t.Fatalf("expected series_episode match, got %+v", r)
	}

	// Episode mismatch must not merge
	e1 := MediaSignature{ItemType: "Episode", Title: "Pilot", SeasonNumber: 1, EpisodeNumber: 1, TVDBID: "123"}
	e2 := MediaSignature{ItemType: "Episode", Title: "Pilot", SeasonNumber: 1, EpisodeNumber: 2, TVDBID: "123"}
	if r := Compare(e1, e2); r.Matched {
		t.Fatalf("expected distinct episodes not to merge, got %+v", r)
	}
}

func TestNormalizeTitleAndQuery(t *testing.T) {
	if got := NormalizeTitle("Ｓｐｉｄｅｒ－Ｍａｎ：Ｎｏ　Ｗａｙ　Ｈｏｍｅ (2021) 4K HDR10+ REMUX"); got != "spider man no way home" {
		t.Fatalf("NFKC + release noise strip failed: got %q", got)
	}
	if got := NormalizeTitle("星際穿越 [2014] 2160p DV Atmos 国粤双语"); got != "星际穿越" {
		t.Fatalf("Simp/Trad + CJK noise strip failed: got %q", got)
	}
	// Bare numeric title like "2012" or "1917" must NOT be stripped to empty
	if got := NormalizeTitle("2012"); got != "2012" {
		t.Fatalf("numeric title 2012 was wrongly stripped: got %q", got)
	}
	if got := NormalizeTitle("1917 (2019) 4K REMUX"); got != "1917" {
		t.Fatalf("1917 with year tag normalized to %q, want 1917", got)
	}
	if NormalizeQuery("絕命毒師") != NormalizeQuery("绝命毒师") {
		t.Fatalf("expected Simp/Trad queries to normalize identically: %q vs %q", NormalizeQuery("絕命毒師"), NormalizeQuery("绝命毒师"))
	}
}

func TestExtractEditionTag(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"Blade Runner (Final Cut)", "final_cut"},
		{"The Lord of the Rings [Extended Edition] 4K HDR", "extended"},
		{"Kingdom of Heaven - Director's Cut", "directors_cut"},
		{"天国王朝 導演剪輯版 4K", "directors_cut"},
		{"Dune: Part Two (2024) 2160p REMUX DV HDR10+", ""},
		{"The Dark Knight (IMAX Edition)", "imax"},
		{"Aliens (Theatrical Cut)", "theatrical"},
		{"Deadpool Unrated", "unrated"},
		{"星际穿越 4K 蓝光原盘", ""},
		{"鬼灭之刃 劇場版 无限列车篇", "theatrical_movie"},
		{"进击的巨人 特別篇", "special_episode"},
		{"进击的巨人 OVA", "ova"},
	}
	for _, tc := range cases {
		if got := ExtractEditionTag(tc.title); got != tc.want {
			t.Errorf("ExtractEditionTag(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

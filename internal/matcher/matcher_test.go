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
	if r := Compare(biA, biB); !r.Matched || r.Method != "title_year" || r.Confidence < 0.85 {
		t.Fatalf("expected bilingual title_year match, got %+v", r)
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

	// Conflicting populated TMDB IDs must NEVER fall through to title+year auto-merge
	confA := MediaSignature{ItemType: "Movie", Title: "The Awakening", ProductionYear: 2011, TMDBID: "11111"}
	confB := MediaSignature{ItemType: "Movie", Title: "The Awakening", ProductionYear: 2011, TMDBID: "22222"}
	if r := Compare(confA, confB); r.Matched {
		t.Fatalf("expected conflicting TMDB IDs not to fall through to title_year, got %+v", r)
	}

	// TV Hierarchy: unified Season & Episode under the same SeriesVirtualID
	s1A := MediaSignature{ItemType: "Season", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, Title: "Season 1"}
	s1B := MediaSignature{ItemType: "Season", SeriesVirtualID: "ser-vid-1", SeasonNumber: 1, Title: "第 1 季"}
	if r := Compare(s1A, s1B); !r.Matched || r.Method != "series_season" {
		t.Fatalf("expected series_season match, got %+v", r)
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

func TestExtractEditionTag(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"Blade Runner (Final Cut)", "final_cut"},
		{"The Lord of the Rings [Extended Edition] 4K HDR", "extended"},
		{"Kingdom of Heaven - Director's Cut", "directors_cut"},
		{"Dune: Part Two (2024) 2160p REMUX DV HDR10+", ""},
		{"The Dark Knight (IMAX Edition)", "imax"},
		{"Aliens (Theatrical Cut)", "theatrical"},
		{"Deadpool Unrated", "unrated"},
		{"星际穿越 4K 蓝光原盘", ""},
	}
	for _, tc := range cases {
		if got := ExtractEditionTag(tc.title); got != tc.want {
			t.Errorf("ExtractEditionTag(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

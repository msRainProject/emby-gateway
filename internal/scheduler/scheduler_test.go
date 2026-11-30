package scheduler

import (
	"errors"
	"math"
	"strings"
	"testing"

	"relay/internal/config"
	"relay/internal/storage"
)

func boolPtr(v bool) *bool    { return &v }
func int64Ptr(v int64) *int64 { return &v }

func makeBaseCandidate(id, name string) Candidate {
	return Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true, CanDownload: true},
			Upstream: storage.Upstream{
				ID:              id,
				Name:            name,
				Enabled:         true,
				PlaybackEnabled: true,
				Priority:        100,
			},
			Account: storage.UpstreamAccount{
				ID:      "acc-" + id,
				Enabled: true,
				Status:  "active",
			},
			Health: storage.UpstreamHealth{
				Status: "online",
			},
		},
	}
}

func assertAlmostEqual(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s: got %.4f, want %.4f (tol %.4f)", label, got, want, tol)
	}
}

func TestNormalizeMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ModeBalanced},
		{"  ", ModeBalanced},
		{"auto", ModeBalanced},
		{"AUTO", ModeBalanced},
		{"balanced", ModeBalanced},
		{"quality", ModeQualityFirst},
		{"quality_first", ModeQualityFirst},
		{"QUALITY_FIRST", ModeQualityFirst},
		{"latency", ModeSpeedFirst},
		{"speed_first", ModeSpeedFirst},
		{"primary_first", ModePrimaryFirst},
		{"select", ModeSelect},
		{"fallback", ModeFallback},
		{"bandwidth", ModeBandwidth},
		{"unknown_mode", ModeBalanced},
	}
	for _, tc := range cases {
		if got := NormalizeMode(tc.in); got != tc.want {
			t.Errorf("NormalizeMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSchedulerHardConstraintsAndExplainability(t *testing.T) {
	cFull := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u1", Name: "Primary", Enabled: true, PlaybackEnabled: true, Priority: 1, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a1", Enabled: true, Status: "active", MaxPlaybackSessions: 1},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 10},
		},
		ActiveAccountSessions: 1, // quota full!
	}
	cUnauthDev := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u2", Name: "UnauthDev", Enabled: true, PlaybackEnabled: true, Priority: 2, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a2", Enabled: true, Status: "active", MaxPlaybackSessions: 5},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 15},
		},
		DeviceAuth: &storage.DeviceAuthorization{Status: "unauthorized"},
	}
	cBackup := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u3", Name: "Backup", Enabled: true, PlaybackEnabled: true, Priority: 10, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a3", Enabled: true, Status: "active", MaxPlaybackSessions: 3},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 45},
		},
	}

	dec, err := Select(Policy{Mode: ModeAuto}, []Candidate{cFull, cUnauthDev, cBackup})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	if dec.Mode != ModeBalanced {
		t.Fatalf("expected ModeAuto normalized to %q, got %q", ModeBalanced, dec.Mode)
	}
	if dec.Selected == nil || dec.Selected.Authorized.Upstream.ID != "u3" {
		t.Fatalf("expected u3 selected, got %+v", dec.Selected)
	}
	if len(dec.Evaluations) != 3 {
		t.Fatalf("expected 3 evaluations, got %d", len(dec.Evaluations))
	}
	if dec.Evaluations[0].Eligible || dec.Evaluations[0].ExcludedReason == "" {
		t.Fatalf("expected u1 excluded with reason: %+v", dec.Evaluations[0])
	}
	if dec.Evaluations[1].Eligible || dec.Evaluations[1].ExcludedReason == "" {
		t.Fatalf("expected u2 excluded with reason: %+v", dec.Evaluations[1])
	}
	if !strings.Contains(dec.Reason, "latency_source=health_latency") {
		t.Fatalf("expected latency_source metadata in reason, got %q", dec.Reason)
	}
}

func TestSchedulerAllHardExclusions(t *testing.T) {
	noPerm := makeBaseCandidate("u-noperm", "NoPerm")
	noPerm.Authorized.Permission.CanPlayback = false

	noDownload := makeBaseCandidate("u-nodl", "NoDownload")
	noDownload.Authorized.Permission.CanDownload = false

	disabledUp := makeBaseCandidate("u-disup", "DisabledUp")
	disabledUp.Authorized.Upstream.Enabled = false

	noPlaybackRole := makeBaseCandidate("u-noplay", "CatalogOnly1111")
	noPlaybackRole.Authorized.Upstream.PrimaryCatalog = true
	noPlaybackRole.Authorized.Upstream.PlaybackEnabled = false
	noPlaybackRole.Height = 2160
	noPlaybackRole.HDRFormat = "Dolby Vision"
	noPlaybackRole.TTFBMS = int64Ptr(10)

	disabledAcc := makeBaseCandidate("u-disacc", "DisabledAcc")
	disabledAcc.Authorized.Account.Status = "disabled"

	authFailed := makeBaseCandidate("u-authfail", "AuthFailed")
	authFailed.Authorized.Account.Status = "auth_failed"

	tokenExpired := makeBaseCandidate("u-expired", "TokenExpired")
	tokenExpired.Authorized.Account.Status = "token_expired"

	revokedDev := makeBaseCandidate("u-revoked", "RevokedDev")
	revokedDev.DeviceAuth = &storage.DeviceAuthorization{Status: "revoked"}

	offline := makeBaseCandidate("u-offline", "Offline")
	offline.Authorized.Health.Status = "offline"

	incompatible := makeBaseCandidate("u-incompat", "Incompatible4K")
	incompatible.Height = 2160
	incompatible.HDRFormat = "Dolby Vision"
	incompatible.TTFBMS = int64Ptr(15)
	incompatible.Incompatible = true

	upQuotaFull := makeBaseCandidate("u-upfull", "UpFull")
	upQuotaFull.Authorized.Upstream.MaxPlaybackSessions = 2
	upQuotaFull.ActiveUpstreamSessions = 2

	all := []Candidate{
		noPerm, noDownload, disabledUp, noPlaybackRole, disabledAcc,
		authFailed, tokenExpired, revokedDev, offline, incompatible, upQuotaFull,
	}

	dec, err := Select(Policy{Mode: ModePrimaryFirst, RequireDownload: true}, all)
	if !errors.Is(err, ErrNoEligibleSource) {
		t.Fatalf("expected ErrNoEligibleSource, got err=%v selected=%+v", err, dec.Selected)
	}
	if len(dec.Evaluations) != len(all) {
		t.Fatalf("expected %d evaluations, got %d", len(all), len(dec.Evaluations))
	}
	for _, ev := range dec.Evaluations {
		if ev.Eligible || ev.ExcludedReason == "" {
			t.Errorf("expected %s excluded with reason, got %+v", ev.UpstreamID, ev)
		}
	}

	// Verify specific exclusion reasons for PlaybackEnabled=false and Incompatible=true.
	if !strings.Contains(dec.Evaluations[3].ExcludedReason, "playback") {
		t.Errorf("expected playback exclusion reason for PlaybackEnabled=false, got %q", dec.Evaluations[3].ExcludedReason)
	}
	if !strings.Contains(dec.Evaluations[9].ExcludedReason, "incompatible") {
		t.Errorf("expected incompatible exclusion reason for Incompatible=true, got %q", dec.Evaluations[9].ExcludedReason)
	}

	// Empty candidate slice also returns ErrNoEligibleSource.
	emptyDec, emptyErr := Select(Policy{Mode: ModeBalanced}, nil)
	if !errors.Is(emptyErr, ErrNoEligibleSource) || emptyDec.Reason == "" {
		t.Fatalf("expected ErrNoEligibleSource on empty candidates, got err=%v dec=%+v", emptyErr, emptyDec)
	}
}

func TestSchedulerPlaybackDisabledAndIncompatibleExcludedEvenWithTopScore(t *testing.T) {
	catalogOnly := makeBaseCandidate("u-1111", "1111")
	catalogOnly.Authorized.Upstream.PrimaryCatalog = true
	catalogOnly.Authorized.Upstream.PlaybackEnabled = false
	catalogOnly.Height = 2160
	catalogOnly.HDRFormat = "Dolby Vision"
	catalogOnly.SupportsDirectPlay = boolPtr(true)
	catalogOnly.TTFBMS = int64Ptr(20)

	incompat4K := makeBaseCandidate("u-incompat", "Incompat4K")
	incompat4K.Height = 2160
	incompat4K.HDRFormat = "Dolby Vision"
	incompat4K.Incompatible = true
	incompat4K.TTFBMS = int64Ptr(20)

	fallback720p := makeBaseCandidate("u-play", "Playable720p")
	fallback720p.Height = 720
	fallback720p.VideoCodec = "h264"
	fallback720p.TTFBMS = int64Ptr(250)

	for _, mode := range []string{ModeBalanced, ModeQualityFirst, ModeSpeedFirst, ModePrimaryFirst} {
		dec, err := Select(Policy{Mode: mode}, []Candidate{catalogOnly, incompat4K, fallback720p})
		if err != nil {
			t.Fatalf("mode %s: Select failed: %v", mode, err)
		}
		if dec.Selected == nil || dec.Selected.Authorized.Upstream.ID != "u-play" {
			t.Fatalf("mode %s: expected u-play selected, got %+v", mode, dec.Selected)
		}
	}
}

func TestSchedulerPrefersVerifiedDirectRedirectWithoutOverridingHardConstraints(t *testing.T) {
	proxyOnly := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u-proxy", Name: "ProxyOnly", Enabled: true, PlaybackEnabled: true, Priority: 100, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a1", Enabled: true, Status: "active", MaxPlaybackSessions: 5},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 30},
		},
		DirectRedirectEligible: false,
		DirectRedirectStatus:   "unsupported",
	}
	directReady := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u-direct", Name: "CDNDirect", Enabled: true, PlaybackEnabled: true, Priority: 100, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a2", Enabled: true, Status: "active", MaxPlaybackSessions: 5},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 60},
		},
		DirectRedirectEligible: true,
		DirectRedirectStatus:   "supported",
	}

	dec, err := Select(Policy{Mode: ModeAuto}, []Candidate{proxyOnly, directReady})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	if dec.Selected == nil || dec.Selected.Authorized.Upstream.ID != "u-direct" {
		t.Fatalf("expected verified direct-redirect upstream preferred, got %+v", dec.Selected)
	}
	assertAlmostEqual(t, "direct bandwidth", dec.Evaluations[1].Breakdown["bandwidth"], 95.0, 0.01)

	// Hard constraint (quota full) must STILL exclude direct-redirect upstream!
	directReady.ActiveAccountSessions = 5
	dec2, err := Select(Policy{Mode: ModeAuto}, []Candidate{proxyOnly, directReady})
	if err != nil {
		t.Fatalf("Select with quota full failed: %v", err)
	}
	if dec2.Selected == nil || dec2.Selected.Authorized.Upstream.ID != "u-proxy" {
		t.Fatalf("expected hard quota constraint to exclude u-direct and pick u-proxy, got %+v", dec2.Selected)
	}
}

func TestSchedulerPrimaryCatalogCompetesEquallyInBalancedVsPrimaryFirst(t *testing.T) {
	primary1111 := makeBaseCandidate("u-1111", "1111")
	primary1111.Authorized.Upstream.PrimaryCatalog = true
	primary1111.Authorized.Upstream.Priority = 1 // highest priority number, must NOT bias balanced/quality/speed!
	primary1111.Height = 1080
	primary1111.Width = 1920
	primary1111.VideoCodec = "h264"
	primary1111.Bitrate = 8_000_000
	primary1111.SupportsDirectPlay = boolPtr(true)
	primary1111.TTFBMS = int64Ptr(180)

	proemby := makeBaseCandidate("u-proemby", "proemby")
	proemby.Authorized.Upstream.PrimaryCatalog = false
	proemby.Authorized.Upstream.Priority = 100
	proemby.Height = 2160
	proemby.Width = 3840
	proemby.HDRFormat = "HDR10"
	proemby.VideoCodec = "hevc"
	proemby.Bitrate = 25_000_000
	proemby.SupportsDirectPlay = boolPtr(true)
	proemby.TTFBMS = int64Ptr(90)

	// Balanced & auto: ZERO primary-catalog bias -> proemby wins on better quality & lower TTFB.
	for _, mode := range []string{ModeBalanced, ModeAuto, ModeQualityFirst, ModeSpeedFirst} {
		dec, err := Select(Policy{Mode: mode}, []Candidate{primary1111, proemby})
		if err != nil {
			t.Fatalf("mode %s: Select failed: %v", mode, err)
		}
		if dec.Selected == nil || dec.Selected.Authorized.Upstream.ID != "u-proemby" {
			t.Fatalf("mode %s: expected proemby to beat 1111 without primary bias, got %+v (evals=%+v)", mode, dec.Selected, dec.Evaluations)
		}
		if dec.Evaluations[0].Breakdown["primary_bonus"] != 0 {
			t.Fatalf("mode %s: expected primary_bonus=0 for 1111, got %.2f", mode, dec.Evaluations[0].Breakdown["primary_bonus"])
		}
	}

	// primary_first: 1111 receives +25.0 primary_bonus and wins.
	decPF, err := Select(Policy{Mode: ModePrimaryFirst}, []Candidate{primary1111, proemby})
	if err != nil {
		t.Fatalf("primary_first: Select failed: %v", err)
	}
	if decPF.Selected == nil || decPF.Selected.Authorized.Upstream.ID != "u-1111" {
		t.Fatalf("primary_first: expected 1111 to win, got %+v (evals=%+v)", decPF.Selected, decPF.Evaluations)
	}
	assertAlmostEqual(t, "1111 primary_bonus", decPF.Evaluations[0].Breakdown["primary_bonus"], 25.0, 0.001)
	assertAlmostEqual(t, "proemby primary_bonus", decPF.Evaluations[1].Breakdown["primary_bonus"], 0.0, 0.001)
}

func TestSchedulerQualityFirstAndSpeedFirstDivergence(t *testing.T) {
	// Source A: High-quality 4K Dolby Vision HEVC remux, slower proxy path.
	remux4K := makeBaseCandidate("u-4k", "UHD-Remux")
	remux4K.Height = 2160
	remux4K.Width = 3840
	remux4K.HDRFormat = "Dolby Vision"
	remux4K.VideoCodec = "hevc"
	remux4K.Bitrate = 55_000_000
	remux4K.SupportsDirectPlay = boolPtr(true)
	remux4K.TTFBMS = int64Ptr(600)

	// Source B: Fast CDN 1080p H264 with low TTFB & verified DirectRedirect.
	fast1080p := makeBaseCandidate("u-fast", "FastCDN-1080p")
	fast1080p.Height = 1080
	fast1080p.Width = 1920
	fast1080p.VideoCodec = "h264"
	fast1080p.Bitrate = 8_000_000
	fast1080p.SupportsDirectPlay = boolPtr(true)
	fast1080p.TTFBMS = int64Ptr(45)
	fast1080p.DirectRedirectEligible = true
	fast1080p.DirectRedirectStatus = "supported"

	// quality_first (and alias quality) picks 4K DV remux.
	for _, mode := range []string{ModeQualityFirst, ModeQuality} {
		dec, err := Select(Policy{Mode: mode}, []Candidate{remux4K, fast1080p})
		if err != nil {
			t.Fatalf("mode %s failed: %v", mode, err)
		}
		if dec.Mode != ModeQualityFirst {
			t.Fatalf("expected canonical mode %q, got %q", ModeQualityFirst, dec.Mode)
		}
		if dec.Selected.Authorized.Upstream.ID != "u-4k" {
			t.Fatalf("mode %s: expected u-4k selected, got %s (evals=%+v)", mode, dec.Selected.Authorized.Upstream.ID, dec.Evaluations)
		}
		assertAlmostEqual(t, "4K DV quality clamped at 100", dec.Evaluations[0].Breakdown["quality"], 100.0, 0.01)
	}

	// speed_first (and alias latency) picks FastCDN 1080p.
	for _, mode := range []string{ModeSpeedFirst, ModeLatency} {
		dec, err := Select(Policy{Mode: mode}, []Candidate{remux4K, fast1080p})
		if err != nil {
			t.Fatalf("mode %s failed: %v", mode, err)
		}
		if dec.Mode != ModeSpeedFirst {
			t.Fatalf("expected canonical mode %q, got %q", ModeSpeedFirst, dec.Mode)
		}
		if dec.Selected.Authorized.Upstream.ID != "u-fast" {
			t.Fatalf("mode %s: expected u-fast selected, got %s (evals=%+v)", mode, dec.Selected.Authorized.Upstream.ID, dec.Evaluations)
		}
	}
}

func TestSchedulerUnknownMetricsAreNeutralNotZeroOrInfinite(t *testing.T) {
	unknown := makeBaseCandidate("u-unknown", "UnknownMetrics")
	unknown.Authorized.Health.Status = "unknown"
	unknown.TTFBMS = int64Ptr(0)       // 0 must be treated as unknown, NEVER 0ms!
	unknown.APILatencyMS = int64Ptr(0) // 0 must be treated as unknown, NEVER 0ms!
	unknown.Authorized.Health.LatencyMS = 0
	unknown.Authorized.Upstream.BandwidthLimitBPS = 0
	unknown.Authorized.Upstream.MaxPlaybackSessions = 0
	unknown.Authorized.Account.MaxPlaybackSessions = 0

	dec, err := Select(Policy{Mode: ModeBalanced}, []Candidate{unknown})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	bd := dec.Evaluations[0].Breakdown
	assertAlmostEqual(t, "unknown quality", bd["quality"], 50.0, 0.001)
	assertAlmostEqual(t, "unknown compatibility", bd["compatibility"], 70.0, 0.001)
	assertAlmostEqual(t, "unknown latency (never 0ms/100)", bd["latency"], 50.0, 0.001)
	assertAlmostEqual(t, "unknown stability", bd["stability"], 55.0, 0.001)
	assertAlmostEqual(t, "unknown bandwidth (never infinite/100)", bd["bandwidth"], 55.0, 0.001)
	assertAlmostEqual(t, "primary_bonus", bd["primary_bonus"], 0.0, 0.001)
	if !strings.Contains(dec.Reason, "latency_source=unknown") || !strings.Contains(dec.Reason, "[unknown]") {
		t.Fatalf("expected unknown latency metadata in reason, got %q", dec.Reason)
	}

	// Verify unknown latency loses to verified fast TTFB, and beats verified very slow TTFB.
	fast := makeBaseCandidate("u-fast", "Fast")
	fast.Authorized.Health.Status = "unknown"
	fast.TTFBMS = int64Ptr(90)

	slow := makeBaseCandidate("u-slow", "Slow")
	slow.Authorized.Health.Status = "unknown"
	slow.TTFBMS = int64Ptr(1500)

	decSpeed, err := Select(Policy{Mode: ModeSpeedFirst}, []Candidate{unknown, fast, slow})
	if err != nil {
		t.Fatalf("speed_first failed: %v", err)
	}
	if decSpeed.Selected.Authorized.Upstream.ID != "u-fast" {
		t.Fatalf("expected verified fast TTFB to beat unknown latency, got %s", decSpeed.Selected.Authorized.Upstream.ID)
	}
	if !(decSpeed.Evaluations[1].Breakdown["latency"] > decSpeed.Evaluations[0].Breakdown["latency"] &&
		decSpeed.Evaluations[0].Breakdown["latency"] > decSpeed.Evaluations[2].Breakdown["latency"]) {
		t.Fatalf("expected fast > unknown(50) > slow latency scores, got fast=%.2f unknown=%.2f slow=%.2f",
			decSpeed.Evaluations[1].Breakdown["latency"],
			decSpeed.Evaluations[0].Breakdown["latency"],
			decSpeed.Evaluations[2].Breakdown["latency"])
	}

	// Verify unknown bandwidth (55.0) loses to known ample bandwidth and beats bandwidth-starved upstream.
	ample := makeBaseCandidate("u-ample", "AmpleBW")
	ample.Bitrate = 20_000_000
	ample.Authorized.Upstream.BandwidthLimitBPS = 100_000_000

	starved := makeBaseCandidate("u-starved", "StarvedBW")
	starved.Bitrate = 40_000_000
	starved.Authorized.Upstream.BandwidthLimitBPS = 10_000_000

	decBW, err := Select(Policy{Mode: ModeBandwidth}, []Candidate{unknown, ample, starved})
	if err != nil {
		t.Fatalf("bandwidth failed: %v", err)
	}
	bwUnknown := decBW.Evaluations[0].Breakdown["bandwidth"]
	bwAmple := decBW.Evaluations[1].Breakdown["bandwidth"]
	bwStarved := decBW.Evaluations[2].Breakdown["bandwidth"]
	if !(bwAmple > bwUnknown && bwUnknown > bwStarved) {
		t.Fatalf("expected ample > unknown(55) > starved bandwidth scores, got ample=%.2f unknown=%.2f starved=%.2f",
			bwAmple, bwUnknown, bwStarved)
	}
}

func TestSchedulerLatencySourcePriorityAndAPIDampening(t *testing.T) {
	// Verified media TTFB (80ms) must beat an unverified source with only fast API RTT (20ms).
	mediaFast := makeBaseCandidate("u-media", "MediaTTFB")
	mediaFast.TTFBMS = int64Ptr(80)
	mediaFast.APILatencyMS = int64Ptr(250)

	apiOnlyFast := makeBaseCandidate("u-api", "APIOnly")
	apiOnlyFast.APILatencyMS = int64Ptr(20)

	dec, err := Select(Policy{Mode: ModeSpeedFirst}, []Candidate{apiOnlyFast, mediaFast})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	if dec.Selected.Authorized.Upstream.ID != "u-media" {
		t.Fatalf("expected verified media TTFB (80ms) to beat dampened API-only (20ms), got %s (evals=%+v)",
			dec.Selected.Authorized.Upstream.ID, dec.Evaluations)
	}
	if !strings.Contains(dec.Reason, "latency_source=media_ttfb") {
		t.Fatalf("expected latency_source=media_ttfb in reason, got %q", dec.Reason)
	}

	// Verify fallback chain: Health.MediaTTFBMS -> APILatencyMS -> Health.APILatencyMS -> Health.LatencyMS.
	cHealthMedia := makeBaseCandidate("u-hm", "HM")
	cHealthMedia.Authorized.Health.MediaTTFBMS = 120
	cHealthMedia.APILatencyMS = int64Ptr(30)
	decHM, _ := Select(Policy{Mode: ModeBalanced}, []Candidate{cHealthMedia})
	if !strings.Contains(decHM.Reason, "latency_source=health_media_ttfb") {
		t.Fatalf("expected health_media_ttfb, got %q", decHM.Reason)
	}

	cAPI := makeBaseCandidate("u-a", "A")
	cAPI.APILatencyMS = int64Ptr(50)
	cAPI.Authorized.Health.APILatencyMS = 90
	decA, _ := Select(Policy{Mode: ModeBalanced}, []Candidate{cAPI})
	if !strings.Contains(decA.Reason, "latency_source=api_latency") {
		t.Fatalf("expected api_latency, got %q", decA.Reason)
	}

	cHealthAPI := makeBaseCandidate("u-ha", "HA")
	cHealthAPI.Authorized.Health.APILatencyMS = 70
	cHealthAPI.Authorized.Health.LatencyMS = 100
	decHA, _ := Select(Policy{Mode: ModeBalanced}, []Candidate{cHealthAPI})
	if !strings.Contains(decHA.Reason, "latency_source=health_api_latency") {
		t.Fatalf("expected health_api_latency, got %q", decHA.Reason)
	}
}

func TestSchedulerQualityTiersAndCompatibilityAdjustments(t *testing.T) {
	c8K := makeBaseCandidate("u-8k", "8K")
	c8K.Height = 4320
	c8K.VideoCodec = "av1"
	c8K.SupportsDirectPlay = boolPtr(true)

	c4KScope := makeBaseCandidate("u-4k-scope", "4K-Scope")
	c4KScope.Width = 3840
	c4KScope.Height = 1600 // 2.39:1 ultrawide 4K
	c4KScope.HDRFormat = "HDR10+"
	c4KScope.VideoCodec = "hevc"
	c4KScope.Bitrate = 30_000_000

	c1080Scope := makeBaseCandidate("u-1080-scope", "1080-Scope")
	c1080Scope.Width = 1920
	c1080Scope.Height = 800 // 2.39:1 ultrawide 1080p
	c1080Scope.VideoCodec = "h264"
	c1080Scope.AudioCodec = "aac"
	c1080Scope.Container = "mp4"
	c1080Scope.SupportsDirectPlay = boolPtr(false)

	cSD := makeBaseCandidate("u-sd", "SD")
	cSD.Height = 480
	cSD.VideoCodec = "mpeg2"
	cSD.AudioCodec = "dts"
	cSD.Container = "avi"
	cSD.SupportsDirectPlay = boolPtr(false)

	dec, err := Select(Policy{Mode: ModeBalanced}, []Candidate{c8K, c4KScope, c1080Scope, cSD})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	q8K := dec.Evaluations[0].Breakdown["quality"]
	q4K := dec.Evaluations[1].Breakdown["quality"]
	q1080 := dec.Evaluations[2].Breakdown["quality"]
	qSD := dec.Evaluations[3].Breakdown["quality"]

	// 8K (96) + AV1 (+5) -> clamped 100
	assertAlmostEqual(t, "8K quality", q8K, 100.0, 0.01)
	// 4K scope (82) + HDR10+ (+8) + HEVC (+4) + 30Mbps (+3) -> 97
	assertAlmostEqual(t, "4K scope quality", q4K, 97.0, 0.01)
	// 1080p scope (58) + H264 (+2) -> 60
	assertAlmostEqual(t, "1080p scope quality", q1080, 60.0, 0.01)
	// SD (28) -> 28
	assertAlmostEqual(t, "SD quality", qSD, 28.0, 0.01)

	// Compatibility ordering: DirectPlay true (100) > nil (72 w/ HEVC) > DirectStream H264/AAC/MP4 (63) > DirectStream MPEG2/DTS/AVI (44)
	compat8K := dec.Evaluations[0].Breakdown["compatibility"]
	compat4K := dec.Evaluations[1].Breakdown["compatibility"]
	compat1080 := dec.Evaluations[2].Breakdown["compatibility"]
	compatSD := dec.Evaluations[3].Breakdown["compatibility"]
	assertAlmostEqual(t, "compat DirectPlay true", compat8K, 100.0, 0.01)
	assertAlmostEqual(t, "compat nil + hevc", compat4K, 72.0, 0.01)
	assertAlmostEqual(t, "compat false + h264/aac/mp4", compat1080, 63.0, 0.01)
	assertAlmostEqual(t, "compat false + mpeg2/dts/avi", compatSD, 44.0, 0.01)
}

func TestSchedulerStabilityHealthFailuresAndPlaybackRatio(t *testing.T) {
	proven := makeBaseCandidate("u-proven", "ProvenOnline")
	proven.Authorized.Health.Status = "online"
	proven.Authorized.Health.PlaybackSuccessCount = 19
	proven.Authorized.Health.PlaybackFailureCount = 1

	flaky := makeBaseCandidate("u-flaky", "FlakyOnline")
	flaky.Authorized.Health.Status = "online"
	flaky.Authorized.Health.ConsecutiveFailures = 2
	flaky.Authorized.Health.PlaybackSuccessCount = 10 // should be overridden by candidate counts below!
	flaky.PlaybackSuccessCount = 0
	flaky.PlaybackFailureCount = 5

	degraded := makeBaseCandidate("u-degraded", "Degraded")
	degraded.Authorized.Health.Status = "degraded"

	dec, err := Select(Policy{Mode: ModeBalanced}, []Candidate{flaky, degraded, proven})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	if dec.Selected.Authorized.Upstream.ID != "u-proven" {
		t.Fatalf("expected u-proven selected, got %s", dec.Selected.Authorized.Upstream.ID)
	}
	sFlaky := dec.Evaluations[0].Breakdown["stability"]
	sDegraded := dec.Evaluations[1].Breakdown["stability"]
	sProven := dec.Evaluations[2].Breakdown["stability"]

	if !(sProven > 85.0 && sFlaky < 50.0 && sDegraded == 30.0) {
		t.Fatalf("unexpected stability scores: proven=%.2f flaky=%.2f degraded=%.2f", sProven, sFlaky, sDegraded)
	}
}

func TestSchedulerCustomWeightsAndLegacyModes(t *testing.T) {
	// Custom weights heavily favoring Bandwidth (normalized from 1:9 -> 10:90).
	cHighQual := makeBaseCandidate("u-hq", "HighQual")
	cHighQual.Height = 2160
	cHighQual.HDRFormat = "Dolby Vision"
	cHighQual.VideoCodec = "hevc"

	cDirect := makeBaseCandidate("u-dir", "DirectRedirect")
	cDirect.Height = 720
	cDirect.DirectRedirectEligible = true
	cDirect.DirectRedirectStatus = "conditional"

	decCustom, err := Select(Policy{
		Mode: ModeBalanced,
		Weights: config.SchedulerWeights{
			Quality:   1,
			Bandwidth: 9,
		},
	}, []Candidate{cHighQual, cDirect})
	if err != nil {
		t.Fatalf("Select custom weights failed: %v", err)
	}
	if decCustom.Selected.Authorized.Upstream.ID != "u-dir" {
		t.Fatalf("expected bandwidth-heavy custom weights to pick u-dir, got %s", decCustom.Selected.Authorized.Upstream.ID)
	}
	assertAlmostEqual(t, "conditional direct redirect bandwidth", decCustom.Evaluations[1].Breakdown["bandwidth"], 78.0, 0.01)

	// Negative / NaN weights fall back to DefaultWeights cleanly without NaN scores.
	decNaN, err := Select(Policy{
		Mode: ModeBalanced,
		Weights: config.SchedulerWeights{
			Quality:   math.NaN(),
			Latency:   -10,
			Stability: math.Inf(1),
		},
	}, []Candidate{cHighQual, cDirect})
	if err != nil {
		t.Fatalf("Select NaN weights failed: %v", err)
	}
	if math.IsNaN(decNaN.Evaluations[0].Score) || math.IsInf(decNaN.Evaluations[0].Score, 0) {
		t.Fatalf("score must never be NaN/Inf, got %v", decNaN.Evaluations[0].Score)
	}

	// Legacy ModeSelect picks only SelectedUpstreamID.
	decSel, err := Select(Policy{Mode: ModeSelect, SelectedUpstreamID: "u-dir"}, []Candidate{cHighQual, cDirect})
	if err != nil || decSel.Selected.Authorized.Upstream.ID != "u-dir" {
		t.Fatalf("ModeSelect failed: err=%v sel=%+v", err, decSel.Selected)
	}

	// Legacy ModeFallback follows explicit Priority order among eligible candidates.
	cHighQual.Authorized.Upstream.Priority = 50
	cDirect.Authorized.Upstream.Priority = 1
	decFB, err := Select(Policy{Mode: ModeFallback}, []Candidate{cHighQual, cDirect})
	if err != nil || decFB.Selected.Authorized.Upstream.ID != "u-dir" {
		t.Fatalf("ModeFallback expected priority-1 u-dir, got err=%v sel=%+v", err, decFB.Selected)
	}

	// Verify all 6 required breakdown keys exist on eligible evaluations.
	expectedKeys := []string{"quality", "compatibility", "latency", "stability", "bandwidth", "primary_bonus"}
	for _, k := range expectedKeys {
		if _, ok := decCustom.Evaluations[0].Breakdown[k]; !ok {
			t.Errorf("missing breakdown key %q in %+v", k, decCustom.Evaluations[0].Breakdown)
		}
	}
}

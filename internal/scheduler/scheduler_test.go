package scheduler

import (
	"testing"

	"relay/internal/storage"
)

func TestSchedulerHardConstraintsAndExplainability(t *testing.T) {
	cFull := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u1", Name: "Primary", Enabled: true, Priority: 1, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a1", Enabled: true, Status: "active", MaxPlaybackSessions: 1},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 10},
		},
		ActiveAccountSessions: 1, // quota full!
	}
	cUnauthDev := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u2", Name: "UnauthDev", Enabled: true, Priority: 2, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a2", Enabled: true, Status: "active", MaxPlaybackSessions: 5},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 15},
		},
		DeviceAuth: &storage.DeviceAuthorization{Status: "unauthorized"},
	}
	cBackup := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u3", Name: "Backup", Enabled: true, Priority: 10, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a3", Enabled: true, Status: "active", MaxPlaybackSessions: 3},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 45},
		},
	}

	dec, err := Select(Policy{Mode: ModeAuto}, []Candidate{cFull, cUnauthDev, cBackup})
	if err != nil {
		t.Fatalf("Select failed: %v", err)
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
}

func TestSchedulerPrefersVerifiedDirectRedirectWithoutOverridingHardConstraints(t *testing.T) {
	proxyOnly := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u-proxy", Name: "ProxyOnly", Enabled: true, Priority: 100, MaxPlaybackSessions: 5},
			Account:    storage.UpstreamAccount{ID: "a1", Enabled: true, Status: "active", MaxPlaybackSessions: 5},
			Health:     storage.UpstreamHealth{Status: "online", LatencyMS: 30},
		},
		DirectRedirectEligible: false,
		DirectRedirectStatus:   "unsupported",
	}
	directReady := Candidate{
		Authorized: storage.AuthorizedUpstream{
			Permission: storage.UserPermission{Enabled: true, CanPlayback: true},
			Upstream:   storage.Upstream{ID: "u-direct", Name: "CDNDirect", Enabled: true, Priority: 100, MaxPlaybackSessions: 5},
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

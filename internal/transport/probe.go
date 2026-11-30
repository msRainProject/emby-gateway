package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"relay/internal/storage"
	"relay/internal/upstream"
)

const (
	probeRangeHeader         = "bytes=0-65535"
	probeRangeReadLimit      = 65536
	probeItemPageLimit       = "8"
	probeItemPages           = 2
	probePlaybackItemTimeout = 6 * time.Second
	probeSystemInfoTimeout   = 3 * time.Second
	probeMaxPlaybackAttempts = 6
)

// ProbeOptions customizes a controlled diagnostic transport probe against an upstream Emby server.
type ProbeOptions struct {
	ItemID        string
	ItemTitle     string
	ClientUA      string
	PersistResult bool
}

type probeItem struct {
	id    string
	title string
}

// ProbeHop describes one sanitized redirect hop observed during a transport diagnostic probe.
type ProbeHop struct {
	Hop           int      `json:"hop"`
	StatusCode    int      `json:"status_code"`
	TargetScheme  string   `json:"target_scheme"`
	TargetHost    string   `json:"target_host"`
	TargetPath    string   `json:"target_path"`
	QueryKeys     []string `json:"query_keys,omitempty"`
	SameOrigin    bool     `json:"same_origin"`
	SafeForClient bool     `json:"safe_for_client"`
	HasSetCookie  bool     `json:"has_set_cookie"`
	Note          string   `json:"note,omitempty"`
}

// DiagnosticReport contains the full sanitized results of a controlled transport capability probe.
// It NEVER includes passwords, access tokens, cookies, or complete signed URLs.
type DiagnosticReport struct {
	UpstreamID           string     `json:"upstream_id"`
	UpstreamName         string     `json:"upstream_name"`
	Status               string     `json:"status"`           // supported | unsupported | conditional | unknown | failed
	RecommendedMode      string     `json:"recommended_mode"` // auto | redirect | direct | proxy
	AuthOK               bool       `json:"auth_ok"`
	PlaybackInfoOK       bool       `json:"playback_info_ok"`
	TestedItemID         string     `json:"tested_item_id"`
	TestedItemTitle      string     `json:"tested_item_title"`
	MediaSourceContainer string     `json:"media_source_container,omitempty"`
	HasDirectStreamURL   bool       `json:"has_direct_stream_url"`
	HasDirectPlayURL     bool       `json:"has_direct_play_url"`
	HasTranscodingURL    bool       `json:"has_transcoding_url"`
	InitialStatusCode    int        `json:"initial_status_code"`
	RedirectHops         int        `json:"redirect_hops"`
	Hops                 []ProbeHop `json:"hops,omitempty"`
	HasCDNRedirect       bool       `json:"has_cdn_redirect"`
	SafeRedirectURL      bool       `json:"safe_redirect_url"`
	RequiresAuthHeader   bool       `json:"requires_auth_header"`
	ContainsLongTermCred bool       `json:"contains_long_term_cred"`
	IPBoundSuspected     bool       `json:"ip_bound_suspected"`
	RangeSupported       bool       `json:"range_supported"`
	RangeStatusCode      int        `json:"range_status_code"`
	ContentRange         string     `json:"content_range,omitempty"`
	ContentLength        string     `json:"content_length,omitempty"`
	AcceptRanges         string     `json:"accept_ranges,omitempty"`
	ContentType          string     `json:"content_type,omitempty"`
	BytesRead            int64      `json:"bytes_read"`
	ServerRedirectReady  bool       `json:"server_redirect_ready"`
	ClientDirectVerified bool       `json:"client_direct_verified"` // Always false for server-side probe (honesty policy!)
	FailureReason        string     `json:"failure_reason,omitempty"`
	FallbackReason       string     `json:"fallback_reason,omitempty"`
	CheckedAt            time.Time  `json:"checked_at"`
	ExpiresAt            time.Time  `json:"expires_at"`
}

// ProbeUpstream runs a controlled, small-traffic (<= 64 KiB Range, <= 1 MiB hard cap) transport
// compatibility test against an authorized upstream Emby server, optionally persisting the
// sanitized result into SQLite.
func (m *Manager) ProbeUpstream(ctx context.Context, cc upstream.CallContext, opts ProbeOptions) (*DiagnosticReport, *storage.UpstreamTransportCheck, error) {
	m.invalidateCompatCache(cc.Upstream.ID)
	now := time.Now().UTC()
	ttl := m.cfg.CheckCacheTTL
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	expiresAt := now.Add(ttl)

	report := &DiagnosticReport{
		UpstreamID:           cc.Upstream.ID,
		UpstreamName:         cc.Upstream.Name,
		Status:               StatusFailed,
		RecommendedMode:      PolicyProxy,
		ClientDirectVerified: false, // Server-side probe cannot prove external client egress path.
		CheckedAt:            now,
		ExpiresAt:            expiresAt,
	}

	probeTimeout := m.cfg.ProbeTimeout
	if probeTimeout < 20*time.Second {
		probeTimeout = 20 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	// Stage 1: Reachability is optional. GET /System/Info 5xx/invalid JSON is common on
	// custom gateways (emos) that still play and 302/307 correctly. Hard-fail only on auth.
	sysCtx, sysCancel := context.WithTimeout(probeCtx, probeSystemInfoTimeout)
	_, sysErr := m.upClient.GetSystemInfo(sysCtx, cc)
	sysCancel()
	if sysErr != nil && isHardAuthFailure(sysErr) {
		report.FailureReason = fmt.Sprintf("upstream auth/system check failed: %s", upstream.CategoryOf(sysErr))
		report.FallbackReason = sysErr.Error()
		return m.finishProbe(ctx, report, opts.PersistResult)
	}
	if sysErr == nil {
		report.AuthOK = true
	}

	seen := map[string]struct{}{}
	var (
		itemID     string
		itemTitle  string
		rawSources []any
		lastPBErr  error
	)
	pbBody := []byte(`{"IsPlayback":true,"AutoOpenLiveStream":false,"EnableDirectPlay":true,"EnableDirectStream":true,"DeviceProfile":{"MaxStreamingBitrate":120000000,"DirectPlayProfiles":[{"Type":"Video"}]}}`)
	pbQuery := url.Values{
		"IsPlayback":         {"true"},
		"EnableDirectPlay":   {"true"},
		"EnableDirectStream": {"true"},
	}
	pick := func(items []probeItem) bool {
		hit, srcs, err, ok := m.tryPlaybackItems(probeCtx, cc, items, pbQuery, pbBody)
		if hit.id != "" {
			itemID, itemTitle = hit.id, hit.title
		}
		if err != nil {
			lastPBErr = err
		}
		if ok {
			rawSources = srcs
			lastPBErr = nil
		}
		return ok
	}

	// Prefer an item that already played so we skip Recursive GetItems (emos plugin
	// libraries make DateCreated listings hang past the probe budget).
	if strings.TrimSpace(opts.ItemID) == "" && m.store != nil {
		if id, title := m.store.LatestUpstreamPlaybackItem(probeCtx, cc.Upstream.ID); id != "" {
			seen[id] = struct{}{}
			_ = pick([]probeItem{{id: id, title: title}})
		}
	}

	if len(rawSources) == 0 {
		candidateItems, listErr := m.collectProbeItems(probeCtx, cc, opts, "DateCreated", "Descending", seen, 0)
		if listErr != nil && len(seen) == 0 {
			report.FailureReason = fmt.Sprintf("list playable items failed: %s", upstream.CategoryOf(listErr))
			report.FallbackReason = listErr.Error()
			return m.finishProbe(ctx, report, opts.PersistResult)
		}
		report.AuthOK = true
		if listErr == nil && !pick(candidateItems) && strings.TrimSpace(opts.ItemID) == "" {
			pageSize, _ := strconv.Atoi(probeItemPageLimit)
			if pageSize <= 0 {
				pageSize = 8
			}
			for page := 1; page < probeItemPages && len(rawSources) == 0 && probeCtx.Err() == nil; page++ {
				more, moreErr := m.collectProbeItems(probeCtx, cc, ProbeOptions{}, "DateCreated", "Descending", seen, page*pageSize)
				if moreErr != nil || len(more) == 0 {
					break
				}
				if pick(more) {
					break
				}
			}
			if len(rawSources) == 0 && probeCtx.Err() == nil {
				if extra, extraErr := m.collectProbeItems(probeCtx, cc, ProbeOptions{}, "Random", "", seen, 0); extraErr == nil && len(extra) > 0 {
					_ = pick(extra)
				}
			}
		} else if listErr != nil && lastPBErr == nil {
			lastPBErr = listErr
		}
	}
	report.AuthOK = true
	report.TestedItemID = itemID
	report.TestedItemTitle = itemTitle
	if len(rawSources) == 0 {
		report.Status = StatusUnknown
		if lastPBErr != nil {
			report.FailureReason = fmt.Sprintf("PlaybackInfo failed: %s", upstream.CategoryOf(lastPBErr))
			report.FallbackReason = lastPBErr.Error()
		} else {
			report.FailureReason = "PlaybackInfo returned zero MediaSources"
			report.FallbackReason = "no media source returned by upstream"
		}
		return m.finishProbe(ctx, report, opts.PersistResult)
	}
	report.PlaybackInfoOK = true

	msMap, _ := rawSources[0].(map[string]any)
	msID := strVal(msMap["Id"])
	if msID == "" {
		msID = itemID
	}
	container := strings.ToLower(strings.TrimSpace(strVal(msMap["Container"])))
	report.MediaSourceContainer = container
	rawDirectStream := strings.TrimSpace(strVal(msMap["DirectStreamUrl"]))
	rawDirectPlay := strings.TrimSpace(strVal(msMap["DirectPlayUrl"]))
	rawTranscoding := strings.TrimSpace(strVal(msMap["TranscodingUrl"]))
	report.HasDirectStreamURL = rawDirectStream != ""
	report.HasDirectPlayURL = rawDirectPlay != ""
	report.HasTranscodingURL = rawTranscoding != ""

	extraHeaders := extractProbeHeaders(msMap)
	cc.ExtraStreamHeaders = extraHeaders
	if reqAuth, why := RequiresExtraAuthHeaders(extraHeaders); reqAuth {
		report.RequiresAuthHeader = true
		report.Status = StatusUnsupported
		report.RecommendedMode = PolicyProxy
		report.FallbackReason = why
		return m.finishProbe(ctx, report, opts.PersistResult)
	}

	originURL, err := upstream.ValidateUpstreamURL(cc.Upstream.BaseURL)
	if err != nil {
		report.FailureReason = err.Error()
		return m.finishProbe(ctx, report, opts.PersistResult)
	}

	// Build initial stream URL candidate.
	probeSess := &storage.PlaybackSession{
		UpstreamItemID:        itemID,
		UpstreamMediaSourceID: msID,
		UpstreamPlaySessionID: "",
		StreamContainer:       container,
	}
	candidates := buildStreamCandidateURLs(probeSess, cc.Upstream.BaseURL, rawDirectStream, container, nil)
	if len(candidates) == 0 {
		report.FailureReason = "could not construct stream candidate URL"
		return m.finishProbe(ctx, report, opts.PersistResult)
	}

	// Stage 3: Controlled small-traffic Range probe (bytes=0-65535) with manual redirect tracing.
	probeHeaders := http.Header{
		"Range": {probeRangeHeader},
	}
	if ua := strings.TrimSpace(opts.ClientUA); ua != "" {
		probeHeaders.Set("User-Agent", ua)
	}

	var cand candidateTarget
	var resp *http.Response
	jar, _ := cookiejar.New(nil)
	maxHops := m.cfg.MaxRedirectHops
	if maxHops <= 0 {
		maxHops = 6
	}
	maxBytes := m.cfg.ProbeMaxBytes
	if maxBytes <= 0 || maxBytes > probeRangeReadLimit {
		maxBytes = probeRangeReadLimit
	}

	allowTokenRedirect := CanAllowTokenRedirect(cc.Upstream, cc.Account)
	// Pick first reachable candidate. Unsafe PlaybackInfo DirectStreamUrl (token in query)
	// is recorded then skipped so /Videos/stream* can still 302 to a client-safe CDN.
	var startErr error
	for idx, c := range candidates {
		cand = c
		if !c.SameOrigin {
			assessment := InspectRedirectURLWithOptions(originURL, c.URL, false, cc.AccessToken, cc.Password, extraHeaders, false, allowTokenRedirect)
			if assessment.Safe {
				if ssrfErr := m.checkClientRedirectHostSSRF(probeCtx, cc.Upstream, c.URL.Hostname()); ssrfErr != nil {
					assessment.Safe = false
					assessment.Reason = "redirect host failed public SSRF check"
				}
			}
			directNote := "PlaybackInfo DirectStreamUrl"
			if !assessment.Safe && assessment.Reason != "" {
				directNote += ": " + assessment.Reason
			}
			report.Hops = append(report.Hops, ProbeHop{
				Hop:           len(report.Hops) + 1,
				StatusCode:    http.StatusFound,
				TargetScheme:  c.URL.Scheme,
				TargetHost:    c.URL.Host,
				TargetPath:    SanitizePathForDiagnostics(c.URL.Path, assessment.ContainsLongTermCred, cc.AccessToken, cc.Password),
				QueryKeys:     sortedQueryKeys(c.URL),
				SameOrigin:    false,
				SafeForClient: assessment.Safe,
				Note:          directNote,
			})
			if assessment.Safe {
				report.HasCDNRedirect = true
				report.ContainsLongTermCred = assessment.ContainsLongTermCred
				report.RequiresAuthHeader = assessment.RequiresAuthHeader
				m.verifyDirectRangeTarget(probeCtx, cc, c.URL, opts.ClientUA, maxBytes, report)
				if allowTokenRedirect && report.ContainsLongTermCred &&
					(report.Status == StatusSupported || report.Status == StatusConditional) {
					m.checkProbeForeignAuthHeaderCompat(probeCtx, cc, originURL, c.URL, opts.ClientUA, report)
				}
				return m.finishProbe(ctx, report, opts.PersistResult)
			}
			continue
		}
		r, _, err := m.upClient.DoStreamHop(probeCtx, cc, http.MethodGet, c.URL, true, probeHeaders, jar)
		if err != nil {
			startErr = err
			continue
		}
		if r.StatusCode == http.StatusNotFound || r.StatusCode == http.StatusMethodNotAllowed ||
			(r.StatusCode == http.StatusForbidden && idx < len(candidates)-1) {
			_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxDrainBytes))
			_ = r.Body.Close()
			startErr = upstream.ClassifyHTTPResponse(r.StatusCode, "", r.Header)
			continue
		}
		resp = r
		startErr = nil
		break
	}

	if resp == nil {
		if startErr != nil {
			report.FailureReason = fmt.Sprintf("initial stream probe failed: %s", upstream.CategoryOf(startErr))
			report.FallbackReason = startErr.Error()
		} else {
			report.FailureReason = "initial stream probe returned no response"
		}
		return m.finishProbe(ctx, report, opts.PersistResult)
	}

	// Case 3B: Walk redirects step-by-step starting from resp.
	visited := map[string]struct{}{cand.URL.String(): {}}
	currURL := cand.URL
	currSameOrig := true
	originSetCookie := len(resp.Header.Values("Set-Cookie")) > 0
	report.InitialStatusCode = resp.StatusCode

	var safeDirectCandidate *url.URL
	for hop := 0; hop <= maxHops; hop++ {
		if hop > 0 {
			var hopErr error
			resp, _, hopErr = m.upClient.DoStreamHop(probeCtx, cc, http.MethodGet, currURL, currSameOrig, probeHeaders, jar)
			if hopErr != nil {
				report.FailureReason = fmt.Sprintf("hop %d failed: %s", hop, upstream.CategoryOf(hopErr))
				report.FallbackReason = hopErr.Error()
				return m.finishProbe(ctx, report, opts.PersistResult)
			}
			if currSameOrig && len(resp.Header.Values("Set-Cookie")) > 0 {
				originSetCookie = true
			}
		}

		if IsRedirectStatus(resp.StatusCode) {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			hasCookie := len(resp.Header.Values("Set-Cookie")) > 0
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
			_ = resp.Body.Close()

			if loc == "" {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.FallbackReason = fmt.Sprintf("upstream returned HTTP %d without Location header", resp.StatusCode)
				return m.finishProbe(ctx, report, opts.PersistResult)
			}
			if hop == maxHops {
				report.Status = StatusFailed
				report.RecommendedMode = PolicyProxy
				report.FailureReason = ErrTooManyRedirects.Error()
				report.FallbackReason = ErrTooManyRedirects.Error()
				return m.finishProbe(ctx, report, opts.PersistResult)
			}

			nextURL, resErr := resolveRedirectLocation(currURL, originURL, loc)
			if resErr != nil {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.FallbackReason = resErr.Error()
				return m.finishProbe(ctx, report, opts.PersistResult)
			}
			if _, seen := visited[nextURL.String()]; seen {
				report.Status = StatusFailed
				report.RecommendedMode = PolicyProxy
				report.FailureReason = ErrRedirectLoop.Error()
				report.FallbackReason = ErrRedirectLoop.Error()
				return m.finishProbe(ctx, report, opts.PersistResult)
			}
			visited[nextURL.String()] = struct{}{}

			nextSameOrig := upstream.IsSameOriginForCredentials(originURL, nextURL)
			if !nextSameOrig {
				report.HasCDNRedirect = true
			}
			assessment := InspectRedirectURLWithOptions(originURL, nextURL, nextSameOrig, cc.AccessToken, cc.Password, extraHeaders, originSetCookie, allowTokenRedirect)
			if assessment.ContainsLongTermCred {
				report.ContainsLongTermCred = true
			}
			if assessment.RequiresAuthHeader {
				report.RequiresAuthHeader = true
			}
			if assessment.Safe {
				if ssrfErr := m.checkClientRedirectHostSSRF(probeCtx, cc.Upstream, nextURL.Hostname()); ssrfErr != nil {
					assessment.Safe = false
					assessment.Reason = "redirect target blocked by public SSRF policy"
				}
			}

			report.RedirectHops = hop + 1
			report.Hops = append(report.Hops, ProbeHop{
				Hop:           hop + 1,
				StatusCode:    resp.StatusCode,
				TargetScheme:  nextURL.Scheme,
				TargetHost:    nextURL.Host,
				TargetPath:    SanitizePathForDiagnostics(nextURL.Path, assessment.ContainsLongTermCred, cc.AccessToken, cc.Password),
				QueryKeys:     sortedQueryKeys(nextURL),
				SameOrigin:    nextSameOrig,
				SafeForClient: assessment.Safe,
				HasSetCookie:  hasCookie,
				Note:          assessment.Reason,
			})

			if assessment.Safe {
				report.FallbackReason = ""
				safeDirectCandidate = nextURL
				break
			}
			// Follow internally (same-origin /play/video gates AND credentialed CDN hops).
			// A later hop is often a short-lived signed URL the player CAN receive.
			if !assessment.IsLoginRedirect {
				if report.FallbackReason == "" {
					report.FallbackReason = assessment.Reason
				}
				currURL = nextURL
				currSameOrig = nextSameOrig
				continue
			}

			report.Status = StatusUnsupported
			report.RecommendedMode = PolicyProxy
			report.FallbackReason = assessment.Reason
			return m.finishProbe(ctx, report, opts.PersistResult)
		}

		// Non-redirect response directly from upstream origin!
		report.RangeStatusCode = resp.StatusCode
		report.ContentRange = resp.Header.Get("Content-Range")
		report.ContentLength = resp.Header.Get("Content-Length")
		report.AcceptRanges = resp.Header.Get("Accept-Ranges")
		report.ContentType = resp.Header.Get("Content-Type")

		if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK {
			n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, maxBytes))
			report.BytesRead = n
			report.RangeSupported = resp.StatusCode == http.StatusPartialContent ||
				strings.EqualFold(strings.TrimSpace(report.AcceptRanges), "bytes")
			_ = resp.Body.Close()

			if !currSameOrig {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				if report.ContainsLongTermCred || report.HasCDNRedirect {
					if report.FallbackReason == "" {
						report.FallbackReason = "redirect target is not safe to hand to clients; media is reachable only via Proxy Pass"
					}
				} else {
					report.FallbackReason = fmt.Sprintf("cross-origin hop served HTTP %d without a client-safe URL", resp.StatusCode)
				}
				return m.finishProbe(ctx, report, opts.PersistResult)
			}

			var probeTarget *url.URL
			if allowTokenRedirect {
				var buildReason string
				probeTarget, buildReason = buildTokenOriginDirectURL(originURL, currURL, cc.AccessToken, cc.Password)
				if probeTarget == nil {
					report.Status = StatusUnsupported
					report.RecommendedMode = PolicyProxy
					report.FallbackReason = buildReason
					return m.finishProbe(ctx, report, opts.PersistResult)
				}
				assessment := InspectRedirectURLWithOptions(originURL, probeTarget, true, cc.AccessToken, cc.Password, extraHeaders, false, true)
				if assessment.ContainsLongTermCred {
					report.ContainsLongTermCred = true
				}
				if !assessment.Safe {
					report.Status = StatusUnsupported
					report.RecommendedMode = PolicyProxy
					report.FallbackReason = assessment.Reason
					return m.finishProbe(ctx, report, opts.PersistResult)
				}
			} else {
				probeTarget = StripClientUnsafeQuery(currURL, cc.AccessToken, cc.Password)
				assessment := AssessOriginDirectHandoff(originURL, probeTarget, cc.AccessToken, cc.Password, extraHeaders)
				if assessment.ContainsLongTermCred {
					report.ContainsLongTermCred = true
					report.Status = StatusUnsupported
					report.RecommendedMode = PolicyProxy
					report.FallbackReason = assessment.Reason
					return m.finishProbe(ctx, report, opts.PersistResult)
				}
				if probeTarget == nil {
					report.Status = StatusUnsupported
					report.RecommendedMode = PolicyProxy
					report.FallbackReason = "origin direct target URL is empty"
					return m.finishProbe(ctx, report, opts.PersistResult)
				}
				if !assessment.Safe && !assessment.NeedsUnauthProbe {
					report.Status = StatusUnsupported
					report.RecommendedMode = PolicyProxy
					report.FallbackReason = assessment.Reason
					return m.finishProbe(ctx, report, opts.PersistResult)
				}
			}
			if ssrfErr := m.checkClientRedirectHostSSRF(probeCtx, cc.Upstream, probeTarget.Hostname()); ssrfErr != nil {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.FallbackReason = "origin direct target blocked by public SSRF policy"
				return m.finishProbe(ctx, report, opts.PersistResult)
			}

			// verifyDirectRangeTarget uses sameOrigin=false (zero Emby auth headers) and caps
			// the response body read to maxBytes (at most 64 KiB).
			report.BytesRead = 0
			m.verifyDirectRangeTarget(probeCtx, cc, probeTarget, opts.ClientUA, maxBytes, report)
			if (report.RangeStatusCode == http.StatusPartialContent || report.RangeStatusCode == http.StatusOK) &&
				(report.Status == StatusSupported || report.Status == StatusConditional) {
				if allowTokenRedirect {
					m.checkProbeForeignAuthHeaderCompat(probeCtx, cc, originURL, probeTarget, opts.ClientUA, report)
					if report.Status != StatusConditional {
						report.Status = StatusSupported
						report.RecommendedMode = PolicyAuto
						report.FallbackReason = ""
					}
				} else {
					report.Status = StatusConditional
					report.RecommendedMode = PolicyDirect
					report.FallbackReason = fmt.Sprintf(
						"unauthenticated origin Range request returned HTTP %d from Relay IP; client reachability is not verified",
						report.RangeStatusCode,
					)
				}
			} else if report.RangeStatusCode == http.StatusUnauthorized || report.RangeStatusCode == http.StatusForbidden {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.RequiresAuthHeader = true
				if allowTokenRedirect {
					report.FailureReason = fmt.Sprintf("origin rejected headerless tokenized Range request (HTTP %d; requires auth headers or proxy pass)", report.RangeStatusCode)
				} else {
					report.FailureReason = fmt.Sprintf("origin requires authentication (unauthenticated Range returned HTTP %d)", report.RangeStatusCode)
				}
				report.FallbackReason = report.FailureReason
			}
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
			_ = resp.Body.Close()
			report.Status = StatusFailed
			report.RecommendedMode = PolicyProxy
			report.FailureReason = fmt.Sprintf("upstream stream returned HTTP %d", resp.StatusCode)
			if resp.StatusCode == http.StatusForbidden {
				report.IPBoundSuspected = true
				report.FallbackReason = "upstream rejected stream request (HTTP 403; possible CDN/IP or UA policy)"
			} else {
				report.FallbackReason = report.FailureReason
			}
		}
		return m.finishProbe(ctx, report, opts.PersistResult)
	}

	if safeDirectCandidate != nil {
		m.verifyDirectRangeTarget(probeCtx, cc, safeDirectCandidate, opts.ClientUA, maxBytes, report)
		if allowTokenRedirect && report.ContainsLongTermCred &&
			(report.Status == StatusSupported || report.Status == StatusConditional) {
			m.checkProbeForeignAuthHeaderCompat(probeCtx, cc, originURL, safeDirectCandidate, opts.ClientUA, report)
		}
	}
	return m.finishProbe(ctx, report, opts.PersistResult)
}

// checkProbeForeignAuthHeaderCompat tests whether a token-carrying redirect target still serves
// media when an Emby player forwards Relay's X-Emby-Token / X-Emby-Authorization headers across
// an HTTP 302 redirect (simulated using a synthetic non-secret token). If the target rejects
// forwarded auth headers with 401/403, the report is honestly downgraded to StatusConditional so
// operators see why header-auth players (e.g. SenPlayer/mpv/FFmpeg) will auto-fallback to Proxy.
func (m *Manager) checkProbeForeignAuthHeaderCompat(
	ctx context.Context,
	cc upstream.CallContext,
	originURL *url.URL,
	target *url.URL,
	clientUA string,
	report *DiagnosticReport,
) {
	if target == nil || report == nil {
		return
	}
	for _, hdrs := range [][]string{
		{"X-Emby-Token"},
		{"X-Emby-Authorization"},
	} {
		ok, statusCode, _, _ := m.probeRedirectTargetCompat(
			ctx,
			cc,
			originURL,
			target,
			"bytes=0-1023",
			redirectCompatProbeMaxBytes,
			clientUA,
			hdrs,
			true,
		)
		if !ok && (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden) {
			report.Status = StatusConditional
			report.RecommendedMode = PolicyAuto
			report.FallbackReason = fmt.Sprintf(
				"tokenized direct URL works without auth headers (HTTP %d), but rejects forwarded client %s header (HTTP %d); Smart Auto redirects query-auth players and falls back to Proxy Pass for header-auth players",
				report.RangeStatusCode,
				hdrs[0],
				statusCode,
			)
			return
		}
	}
}

// verifyDirectRangeTarget tests the candidate redirect URL with ZERO Emby auth headers and ZERO
// cookies using a bounded 64 KiB Range request to confirm unauthenticated direct playback + Range.
func (m *Manager) verifyDirectRangeTarget(
	ctx context.Context,
	cc upstream.CallContext,
	target *url.URL,
	clientUA string,
	maxBytes int64,
	report *DiagnosticReport,
) {
	hdr := http.Header{"Range": {probeRangeHeader}}
	if ua := strings.TrimSpace(clientUA); ua != "" {
		hdr.Set("User-Agent", ua)
	}
	// Follow up to 2 CDN-internal redirects (e.g. geo-edge CDN hop) without sending any origin credentials.
	curr := target
	visited := map[string]struct{}{curr.String(): {}}
	var resp *http.Response
	var err error
	for step := 0; step < 3; step++ {
		resp, _, err = m.upClient.DoStreamHop(ctx, cc, http.MethodGet, curr, false, hdr, nil)
		if err != nil {
			report.Status = StatusFailed
			report.RecommendedMode = PolicyProxy
			report.FailureReason = fmt.Sprintf("direct CDN range probe failed: %s", upstream.CategoryOf(err))
			report.FallbackReason = err.Error()
			return
		}
		if IsRedirectStatus(resp.StatusCode) {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
			_ = resp.Body.Close()
			resp = nil
			if loc == "" {
				report.Status = StatusFailed
				report.RecommendedMode = PolicyProxy
				report.FailureReason = "CDN redirect missing Location"
				return
			}
			next, resErr := resolveRedirectLocation(curr, nil, loc)
			if resErr != nil {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.FallbackReason = resErr.Error()
				return
			}
			if _, seen := visited[next.String()]; seen {
				report.Status = StatusFailed
				report.RecommendedMode = PolicyProxy
				report.FailureReason = ErrRedirectLoop.Error()
				return
			}
			nextAssessment := InspectRedirectURLWithOptions(curr, next, false, cc.AccessToken, cc.Password, nil, false, CanAllowTokenRedirect(cc.Upstream, cc.Account))
			if !nextAssessment.Safe {
				if nextAssessment.ContainsLongTermCred {
					report.ContainsLongTermCred = true
				}
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.FallbackReason = nextAssessment.Reason
				return
			}
			if ssrfErr := m.checkClientRedirectHostSSRF(ctx, cc.Upstream, next.Hostname()); ssrfErr != nil {
				report.Status = StatusUnsupported
				report.RecommendedMode = PolicyProxy
				report.FallbackReason = "CDN redirect hop blocked by public SSRF policy"
				return
			}
			visited[next.String()] = struct{}{}
			curr = next
			continue
		}
		break
	}
	if resp == nil {
		report.Status = StatusFailed
		report.RecommendedMode = PolicyProxy
		report.FailureReason = "CDN exceeded verification hops"
		return
	}
	defer resp.Body.Close()

	report.RangeStatusCode = resp.StatusCode
	report.ContentRange = resp.Header.Get("Content-Range")
	report.ContentLength = resp.Header.Get("Content-Length")
	report.AcceptRanges = resp.Header.Get("Accept-Ranges")
	report.ContentType = resp.Header.Get("Content-Type")

	ctLower := strings.ToLower(report.ContentType)
	if strings.HasPrefix(ctLower, "text/html") || strings.Contains(ctLower, "application/json") {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		report.Status = StatusUnsupported
		report.RecommendedMode = PolicyProxy
		report.FallbackReason = fmt.Sprintf("redirect target returned non-media Content-Type %q", report.ContentType)
		return
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, maxBytes))
		report.BytesRead = n
		report.SafeRedirectURL = true
		report.RangeSupported = true
		report.ServerRedirectReady = true
		report.Status = StatusSupported
		report.RecommendedMode = PolicyAuto
	case http.StatusOK:
		// Upstream ignored Range or returned full file; stop reading immediately after maxBytes!
		n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, maxBytes))
		report.BytesRead = n
		report.SafeRedirectURL = true
		report.RangeSupported = strings.EqualFold(strings.TrimSpace(report.AcceptRanges), "bytes")
		report.ServerRedirectReady = true
		if report.RangeSupported {
			report.Status = StatusSupported
			report.RecommendedMode = PolicyAuto
		} else {
			report.Status = StatusConditional
			report.RecommendedMode = PolicyAuto
			report.FallbackReason = "redirect target returned HTTP 200 without 206 Partial Content"
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		report.RequiresAuthHeader = true
		report.IPBoundSuspected = resp.StatusCode == http.StatusForbidden
		report.Status = StatusUnsupported
		report.RecommendedMode = PolicyProxy
		report.FailureReason = fmt.Sprintf("unauthenticated redirect target returned HTTP %d", resp.StatusCode)
		report.FallbackReason = "redirect target rejected unauthenticated request (possible auth header, UA, or IP binding)"
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		report.Status = StatusFailed
		report.RecommendedMode = PolicyProxy
		report.FailureReason = fmt.Sprintf("redirect target returned HTTP %d", resp.StatusCode)
		report.FallbackReason = report.FailureReason
	}
}

func (m *Manager) finishProbe(ctx context.Context, report *DiagnosticReport, persist bool) (*DiagnosticReport, *storage.UpstreamTransportCheck, error) {
	detailsBytes, _ := json.Marshal(map[string]any{
		"auth_ok":                report.AuthOK,
		"playback_info_ok":       report.PlaybackInfoOK,
		"media_source_container": report.MediaSourceContainer,
		"has_direct_stream_url":  report.HasDirectStreamURL,
		"has_direct_play_url":    report.HasDirectPlayURL,
		"has_transcoding_url":    report.HasTranscodingURL,
		"hops":                   report.Hops,
		"content_range":          report.ContentRange,
		"content_length":         report.ContentLength,
		"accept_ranges":          report.AcceptRanges,
		"content_type":           report.ContentType,
		"bytes_read":             report.BytesRead,
		"server_redirect_ready":  report.ServerRedirectReady,
		"client_direct_verified": report.ClientDirectVerified,
	})
	exp := report.ExpiresAt
	chk := &storage.UpstreamTransportCheck{
		UpstreamID:           report.UpstreamID,
		Status:               report.Status,
		TestedItemID:         report.TestedItemID,
		TestedItemTitle:      report.TestedItemTitle,
		InitialStatusCode:    report.InitialStatusCode,
		RedirectHops:         report.RedirectHops,
		HasCDNRedirect:       report.HasCDNRedirect,
		SafeRedirectURL:      report.SafeRedirectURL,
		RequiresAuthHeader:   report.RequiresAuthHeader,
		ContainsLongTermCred: report.ContainsLongTermCred,
		IPBoundSuspected:     report.IPBoundSuspected,
		RangeSupported:       report.RangeSupported,
		RangeStatusCode:      report.RangeStatusCode,
		RecommendedMode:      report.RecommendedMode,
		FailureReason:        report.FailureReason,
		FallbackReason:       report.FallbackReason,
		DetailsJSON:          string(detailsBytes),
		CheckedAt:            report.CheckedAt,
		ExpiresAt:            &exp,
	}
	if persist && m.store != nil && report.UpstreamID != "" {
		if err := m.store.SaveUpstreamTransportCheck(ctx, chk); err != nil && m.logger != nil {
			m.logger.Warn("save upstream transport check failed", "upstream_id", report.UpstreamID, "err", err)
		}
	}
	return report, chk, nil
}

func sortedQueryKeys(u *url.URL) []string {
	if u == nil {
		return nil
	}
	q := u.Query()
	if len(q) == 0 {
		return nil
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func extractProbeHeaders(ms map[string]any) http.Header {
	raw, ok := ms["RequiredHttpHeaders"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	hdr := make(http.Header, len(raw))
	for k, v := range raw {
		ks := strings.TrimSpace(k)
		vs := strings.TrimSpace(strVal(v))
		if ks != "" && vs != "" {
			hdr.Set(ks, vs)
		}
	}
	return hdr
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func (m *Manager) collectProbeItems(
	ctx context.Context,
	cc upstream.CallContext,
	opts ProbeOptions,
	sortBy, sortOrder string,
	seen map[string]struct{},
	startIndex int,
) ([]probeItem, error) {
	if id := strings.TrimSpace(opts.ItemID); id != "" {
		return []probeItem{{id: id, title: strings.TrimSpace(opts.ItemTitle)}}, nil
	}
	if seen == nil {
		seen = map[string]struct{}{}
	}
	if startIndex < 0 {
		startIndex = 0
	}
	q := url.Values{
		"Recursive":            {"true"},
		"IncludeItemTypes":     {"Movie,Episode"},
		"Limit":                {probeItemPageLimit},
		"SortBy":               {sortBy},
		"StartIndex":           {strconv.Itoa(startIndex)},
		"Fields":               {"RunTimeTicks,Type"},
		"ExcludeLocationTypes": {"Virtual"},
	}
	if strings.TrimSpace(sortOrder) != "" {
		q.Set("SortOrder", sortOrder)
	}
	itemsRes, err := m.upClient.GetItems(ctx, cc, true, q)
	if err != nil {
		return nil, err
	}
	rawItems, _ := itemsRes["Items"].([]any)
	out := make([]probeItem, 0, len(rawItems))
	for _, elem := range rawItems {
		im, ok := elem.(map[string]any)
		if !ok {
			continue
		}
		id := strVal(im["Id"])
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if ticks, hasTicks := jsonInt64(im["RunTimeTicks"]); hasTicks && ticks <= 0 {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, probeItem{id: id, title: strVal(im["Name"])})
	}
	return out, nil
}

func (m *Manager) tryPlaybackItems(
	ctx context.Context,
	cc upstream.CallContext,
	items []probeItem,
	pbQuery url.Values,
	pbBody []byte,
) (last probeItem, sources []any, lastErr error, ok bool) {
	attempts := 0
	for _, ci := range items {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			return last, nil, lastErr, false
		}
		if attempts >= probeMaxPlaybackAttempts {
			break
		}
		attempts++
		last = ci
		itemCtx, cancel := context.WithTimeout(ctx, probePlaybackItemTimeout)
		respPB, err := m.upClient.GetPlaybackInfo(itemCtx, cc, ci.id, pbQuery, pbBody)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		srcs, _ := respPB["MediaSources"].([]any)
		if len(srcs) == 0 {
			lastErr = nil
			continue
		}
		return ci, srcs, nil, true
	}
	return last, nil, lastErr, false
}

func isHardAuthFailure(err error) bool {
	switch upstream.CategoryOf(err) {
	case upstream.CategoryAuthFailed, upstream.CategoryTokenExpired, upstream.CategoryDeviceUnauthorized:
		return true
	default:
		return false
	}
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		return i, err == nil
	default:
		return 0, false
	}
}

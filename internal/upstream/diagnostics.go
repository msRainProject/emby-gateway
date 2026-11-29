package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"relay/internal/clientip"
)

const observedClientIPHeader = "X-Relay-Observed-Client-IP"

// TestStep captures the real measured outcome of an individual upstream diagnostic step.
type TestStep struct {
	OK            bool   `json:"ok"`
	StatusCode    int    `json:"status_code,omitempty"`
	LatencyMS     int64  `json:"latency_ms"`
	Message       string `json:"message"`
	ErrorCategory string `json:"error_category,omitempty"`
}

// IPForwardDiagnostic reports honest client IP forwarding status without ever fabricating verification.
type IPForwardDiagnostic struct {
	Mode               string `json:"mode"`
	ForwardRealIP      bool   `json:"forward_real_ip"`
	VerificationStatus string `json:"verification_status"`
	ClientRealIP       string `json:"client_real_ip"`
	RelayInboundIP     string `json:"relay_inbound_ip"`
	RelayOutboundIP    string `json:"relay_outbound_ip"`
	ForwardedClientIP  string `json:"forwarded_client_ip"`
	UpstreamObservedIP string `json:"upstream_observed_ip"`
	Note               string `json:"note"`
}

// DiagnosticReport aggregates connection, auth, API, Range, and IP-forwarding diagnostic results.
type DiagnosticReport struct {
	Connection    TestStep            `json:"connection"`
	Auth          TestStep            `json:"auth"`
	API           TestStep            `json:"api"`
	Range         TestStep            `json:"range"`
	IPForward     IPForwardDiagnostic `json:"ip_forward"`
	ErrorCategory string              `json:"error_category,omitempty"`
	LatencyMS     int64               `json:"latency_ms"`
	PublicInfo    *PublicInfo         `json:"public_info,omitempty"`
	AuthResult    *AuthResponse       `json:"auth_result,omitempty"`
}

// RunDiagnostics executes the 5-step upstream connectivity and policy verification workflow:
//  1. Connection test (GET /System/Info/Public)
//  2. Authentication test (GET /System/Info or POST /Users/AuthenticateByName)
//  3. API availability test (GET /Users/{uid}/Views)
//  4. Streaming Range test (up to 3 playable items -> PlaybackInfo + ordered stream candidates with Range: bytes=0-1023)
//  5. Honest IP forwarding verification check
func (c *Client) RunDiagnostics(ctx context.Context, cc CallContext) DiagnosticReport {
	var report DiagnosticReport

	var (
		traceMu          sync.Mutex
		relayOutboundIP  string
		forwardedIP      string
		observedHeaderIP string
	)

	traceCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn == nil || info.Conn.LocalAddr() == nil {
				return
			}
			if ip := extractAddrIP(info.Conn.LocalAddr().String()); ip != "" {
				traceMu.Lock()
				relayOutboundIP = ip
				traceMu.Unlock()
			}
		},
	})

	captureIPHeaders := func(hdr http.Header, fwd string) {
		if fwd != "" {
			forwardedIP = fwd
		}
		if hdr != nil {
			if v := strings.TrimSpace(hdr.Get(observedClientIPHeader)); v != "" {
				observedHeaderIP = v
			}
		}
	}

	finalize := func() DiagnosticReport {
		traceMu.Lock()
		outbound := relayOutboundIP
		traceMu.Unlock()
		report.IPForward = evaluateIPForwardDiagnostic(cc, outbound, forwardedIP, observedHeaderIP)
		return report
	}

	// Step 1: Connection test — GET /System/Info/Public
	t0 := time.Now()
	var pubInfo PublicInfo
	hdr, fwd, err := c.DoJSON(traceCtx, cc, http.MethodGet, "/System/Info/Public", nil, nil, &pubInfo)
	connLatency := time.Since(t0).Milliseconds()
	report.LatencyMS = connLatency
	captureIPHeaders(hdr, fwd)
	if err != nil {
		cat := string(CategoryOf(err))
		report.Connection = TestStep{
			OK:            false,
			StatusCode:    statusCodeOf(err),
			LatencyMS:     connLatency,
			Message:       err.Error(),
			ErrorCategory: cat,
		}
		report.Auth = TestStep{OK: false, Message: "Skipped: connection test failed"}
		report.API = TestStep{OK: false, Message: "Skipped: connection test failed"}
		report.Range = TestStep{OK: false, Message: "Skipped: connection test failed"}
		report.ErrorCategory = cat
		return finalize()
	}

	report.PublicInfo = &pubInfo
	report.Connection = TestStep{
		OK:         true,
		StatusCode: http.StatusOK,
		LatencyMS:  connLatency,
		Message:    formatPublicInfoMessage(pubInfo),
	}

	// Step 2: Auth test — /System/Info if token present, else AuthenticateByName if credentials present
	authCC := cc
	t1 := time.Now()
	switch {
	case strings.TrimSpace(authCC.AccessToken) != "":
		var sysInfo map[string]any
		hdr, fwd, err = c.DoJSON(traceCtx, authCC, http.MethodGet, "/System/Info", nil, nil, &sysInfo)
		authLatency := time.Since(t1).Milliseconds()
		captureIPHeaders(hdr, fwd)
		if err != nil {
			cat := string(CategoryOf(err))
			report.Auth = TestStep{
				OK:            false,
				StatusCode:    statusCodeOf(err),
				LatencyMS:     authLatency,
				Message:       err.Error(),
				ErrorCategory: cat,
			}
			report.API = TestStep{OK: false, Message: "Skipped: authentication test failed"}
			report.Range = TestStep{OK: false, Message: "Skipped: authentication test failed"}
			report.ErrorCategory = cat
			return finalize()
		}
		report.Auth = TestStep{
			OK:         true,
			StatusCode: http.StatusOK,
			LatencyMS:  authLatency,
			Message:    "Access token verified via /System/Info",
		}

	case strings.TrimSpace(authCC.Account.UpstreamUsername) != "":
		loginCC := authCC
		loginCC.AccessToken = ""
		payload := map[string]string{
			"Username": authCC.Account.UpstreamUsername,
			"Pw":       authCC.Password,
		}
		var authResp AuthResponse
		hdr, fwd, err = c.DoJSON(traceCtx, loginCC, http.MethodPost, "/Users/AuthenticateByName", nil, payload, &authResp)
		authLatency := time.Since(t1).Milliseconds()
		captureIPHeaders(hdr, fwd)
		if err != nil {
			cat := string(CategoryOf(err))
			report.Auth = TestStep{
				OK:            false,
				StatusCode:    statusCodeOf(err),
				LatencyMS:     authLatency,
				Message:       err.Error(),
				ErrorCategory: cat,
			}
			report.API = TestStep{OK: false, Message: "Skipped: authentication test failed"}
			report.Range = TestStep{OK: false, Message: "Skipped: authentication test failed"}
			report.ErrorCategory = cat
			return finalize()
		}
		report.AuthResult = &authResp
		authCC.AccessToken = authResp.AccessToken
		if strings.TrimSpace(authCC.Account.UpstreamUserID) == "" && strings.TrimSpace(authResp.User.ID) != "" {
			authCC.Account.UpstreamUserID = authResp.User.ID
		}
		report.Auth = TestStep{
			OK:         true,
			StatusCode: http.StatusOK,
			LatencyMS:  authLatency,
			Message:    fmt.Sprintf("Authenticated as %s (UserId=%s)", authResp.User.Name, authResp.User.ID),
		}

	default:
		cat := string(CategoryAuthFailed)
		report.Auth = TestStep{
			OK:            false,
			Message:       "No access token or username provided for authentication test",
			ErrorCategory: cat,
		}
		report.API = TestStep{OK: false, Message: "Skipped: authentication credentials not provided"}
		report.Range = TestStep{OK: false, Message: "Skipped: authentication credentials not provided"}
		report.ErrorCategory = cat
		return finalize()
	}

	// Step 3: API availability test — GET /Users/{uid}/Views
	uid := strings.TrimSpace(authCC.Account.UpstreamUserID)
	if uid == "" {
		cat := string(CategoryAuthFailed)
		report.API = TestStep{
			OK:            false,
			Message:       "Missing upstream_user_id; cannot test /Users/{uid}/Views",
			ErrorCategory: cat,
		}
		report.Range = TestStep{OK: false, Message: "Skipped: missing upstream_user_id"}
		report.ErrorCategory = cat
		return finalize()
	}

	t2 := time.Now()
	var viewsResp map[string]any
	hdr, fwd, err = c.DoJSON(traceCtx, authCC, http.MethodGet, fmt.Sprintf("/Users/%s/Views", url.PathEscape(uid)), nil, nil, &viewsResp)
	apiLatency := time.Since(t2).Milliseconds()
	captureIPHeaders(hdr, fwd)
	if err != nil {
		cat := string(CategoryOf(err))
		report.API = TestStep{
			OK:            false,
			StatusCode:    statusCodeOf(err),
			LatencyMS:     apiLatency,
			Message:       err.Error(),
			ErrorCategory: cat,
		}
		report.Range = TestStep{OK: false, Message: "Skipped: API availability test failed"}
		report.ErrorCategory = cat
		return finalize()
	}

	viewCount := countItemsSlice(viewsResp)
	report.API = TestStep{
		OK:         true,
		StatusCode: http.StatusOK,
		LatencyMS:  apiLatency,
		Message:    fmt.Sprintf("Retrieved %d library view(s)", viewCount),
	}

	// Step 4: Range test — query up to 3 playable items, consult PlaybackInfo, and probe bytes=0-1023
	t3 := time.Now()
	probeQuery := url.Values{
		"Recursive":        {"true"},
		"IncludeItemTypes": {"Movie,Episode"},
		"Limit":            {"3"},
	}
	var itemsResp map[string]any
	hdr, fwd, err = c.DoJSON(traceCtx, authCC, http.MethodGet, fmt.Sprintf("/Users/%s/Items", url.PathEscape(uid)), probeQuery, nil, &itemsResp)
	captureIPHeaders(hdr, fwd)
	if err != nil {
		cat := string(CategoryOf(err))
		report.Range = TestStep{
			OK:            false,
			StatusCode:    statusCodeOf(err),
			LatencyMS:     time.Since(t3).Milliseconds(),
			Message:       fmt.Sprintf("Failed to query playable item for Range test: %s", err.Error()),
			ErrorCategory: cat,
		}
		report.ErrorCategory = cat
		return finalize()
	}

	items := extractPlayableItems(itemsResp, 3)
	if len(items) == 0 {
		report.Range = TestStep{
			OK:         false,
			StatusCode: 0,
			LatencyMS:  time.Since(t3).Milliseconds(),
			Message:    "Skipped: no playable item in library to verify Range support",
		}
		return finalize()
	}

	rangeHeaders := http.Header{"Range": {"bytes=0-1023"}}
	var (
		lastProbeErr   error
		lastProbeStage string
		non206Step     *TestStep
	)

	for _, item := range items {
		var (
			psID            string
			msID            string
			container       = normalizeProbeContainer(item.Container)
			directStreamURL string
		)

		var pbResp playbackInfoProbeResponse
		pbPayload := map[string]any{
			"UserId":              uid,
			"MaxStreamingBitrate": 140000000,
			"IsPlayback":          true,
			"AutoOpenLiveStream":  true,
			"DeviceProfile": map[string]any{
				"MaxStreamingBitrate": 140000000,
				"DirectPlayProfiles": []map[string]any{
					{"Type": "Video"},
					{"Type": "Audio"},
				},
			},
		}
		pbPath := fmt.Sprintf("/Items/%s/PlaybackInfo", url.PathEscape(item.ID))
		pbQuery := url.Values{"UserId": {uid}}
		hdr, fwd, pbErr := c.DoJSON(traceCtx, authCC, http.MethodPost, pbPath, pbQuery, pbPayload, &pbResp)
		captureIPHeaders(hdr, fwd)
		if pbErr != nil {
			pbStatus := statusCodeOf(pbErr)
			if pbStatus == http.StatusForbidden || pbStatus == http.StatusMethodNotAllowed {
				var getResp playbackInfoProbeResponse
				getHdr, getFwd, getErr := c.DoJSON(traceCtx, authCC, http.MethodGet, pbPath, pbQuery, nil, &getResp)
				captureIPHeaders(getHdr, getFwd)
				if getErr == nil {
					pbResp = getResp
					pbErr = nil
				} else {
					getStatus := statusCodeOf(getErr)
					if pbStatus == http.StatusMethodNotAllowed || (getStatus != http.StatusMethodNotAllowed && getStatus != http.StatusNotFound) {
						pbErr = getErr
					}
				}
			}
		}
		if pbErr != nil {
			pbStatus := statusCodeOf(pbErr)
			pbCat := CategoryOf(pbErr)
			if pbCat != CategoryNotFound && pbStatus != http.StatusNotFound && pbStatus != http.StatusMethodNotAllowed {
				if isFatalRangeProbeError(pbErr) {
					cat := string(pbCat)
					report.Range = TestStep{
						OK:            false,
						StatusCode:    pbStatus,
						LatencyMS:     time.Since(t3).Milliseconds(),
						Message:       fmt.Sprintf("[PlaybackInfo] %s", pbErr.Error()),
						ErrorCategory: cat,
					}
					report.ErrorCategory = cat
					return finalize()
				}
				if lastProbeErr == nil {
					lastProbeErr = pbErr
					lastProbeStage = "PlaybackInfo"
				}
			}
		} else {
			psID = strings.TrimSpace(pbResp.PlaySessionID)
			if len(pbResp.MediaSources) > 0 {
				msID = strings.TrimSpace(pbResp.MediaSources[0].ID)
				if c := normalizeProbeContainer(pbResp.MediaSources[0].Container); c != "" {
					container = c
				}
				directStreamURL = strings.TrimSpace(pbResp.MediaSources[0].DirectStreamURL)
			}
		}

		candidates := buildRangeProbeCandidates(authCC.Upstream.BaseURL, item.ID, container, msID, psID, directStreamURL)
		for _, cand := range candidates {
			resp, fwd, probeErr := c.OpenStreamURL(traceCtx, authCC, http.MethodGet, cand, rangeHeaders)
			if fwd != "" {
				forwardedIP = fwd
			}
			if probeErr != nil {
				if IsRetryableBoundStreamError(probeErr) {
					lastProbeErr = probeErr
					lastProbeStage = "Stream"
					continue
				}
				catStr := string(CategoryOf(probeErr))
				report.Range = TestStep{
					OK:            false,
					StatusCode:    statusCodeOf(probeErr),
					LatencyMS:     time.Since(t3).Milliseconds(),
					Message:       fmt.Sprintf("[Stream] %s", probeErr.Error()),
					ErrorCategory: catStr,
				}
				report.ErrorCategory = catStr
				return finalize()
			}

			// Always read at most 1 KiB and close resp.Body immediately on every probe attempt.
			captureIPHeaders(resp.Header, fwd)
			sample, readErr := io.ReadAll(io.LimitReader(resp.Body, 1024))
			_ = resp.Body.Close()

			contentRange := strings.TrimSpace(resp.Header.Get("Content-Range"))
			validRangeHeader := strings.HasPrefix(strings.ToLower(contentRange), "bytes 0-")
			if resp.StatusCode == http.StatusPartialContent && validRangeHeader && readErr == nil && len(sample) > 0 {
				report.Range = TestStep{
					OK:         true,
					StatusCode: resp.StatusCode,
					LatencyMS:  time.Since(t3).Milliseconds(),
					Message:    fmt.Sprintf("Range verified (206 Partial Content, %d bytes read, Content-Range: %s)", len(sample), contentRange),
				}
				return finalize()
			}

			if non206Step == nil {
				detail := fmt.Sprintf("[Stream] Expected HTTP 206 Partial Content with valid bytes 0-* Content-Range and body, got HTTP %d (bytes=%d, Content-Range=%q)", resp.StatusCode, len(sample), contentRange)
				if readErr != nil {
					detail = fmt.Sprintf("[Stream] Range stream body read failed: %v", readErr)
				}
				non206Step = &TestStep{
					OK:            false,
					StatusCode:    resp.StatusCode,
					LatencyMS:     time.Since(t3).Milliseconds(),
					Message:       detail,
					ErrorCategory: string(CategoryUpstreamServer),
				}
			}
		}
	}

	if non206Step != nil {
		non206Step.LatencyMS = time.Since(t3).Milliseconds()
		report.Range = *non206Step
		report.ErrorCategory = non206Step.ErrorCategory
		return finalize()
	}

	if lastProbeErr != nil {
		cat := string(CategoryOf(lastProbeErr))
		msg := lastProbeErr.Error()
		if lastProbeStage != "" {
			msg = fmt.Sprintf("[%s] %s", lastProbeStage, msg)
		}
		report.Range = TestStep{
			OK:            false,
			StatusCode:    statusCodeOf(lastProbeErr),
			LatencyMS:     time.Since(t3).Milliseconds(),
			Message:       msg,
			ErrorCategory: cat,
		}
		report.ErrorCategory = cat
		return finalize()
	}

	report.Range = TestStep{
		OK:            false,
		StatusCode:    0,
		LatencyMS:     time.Since(t3).Milliseconds(),
		Message:       "[Stream] Range probe failed: no stream candidate succeeded",
		ErrorCategory: string(CategoryUpstreamServer),
	}
	report.ErrorCategory = string(CategoryUpstreamServer)
	return finalize()
}

func evaluateIPForwardDiagnostic(cc CallContext, relayOutboundIP, forwardedClientIP, observedHeaderIP string) IPForwardDiagnostic {
	mode := strings.TrimSpace(cc.Upstream.ClientIPMode)
	if mode == "" {
		mode = clientip.ModeStandard
	}

	diag := IPForwardDiagnostic{
		Mode:              mode,
		ForwardRealIP:     cc.Upstream.ForwardRealIP,
		ClientRealIP:      cc.ClientIP.ClientRealIP,
		RelayInboundIP:    cc.ClientIP.RelayInboundIP,
		RelayOutboundIP:   relayOutboundIP,
		ForwardedClientIP: forwardedClientIP,
	}

	if mode != clientip.ModeTrustedForward || !cc.Upstream.ForwardRealIP {
		diag.VerificationStatus = clientip.VerifyNotApplicable
		diag.Note = "Standard proxy mode: Relay connects using its own outbound TCP source IP without forwarding client IP headers."
		return diag
	}

	observedRaw := strings.TrimSpace(observedHeaderIP)
	if observedRaw == "" {
		diag.VerificationStatus = clientip.VerifyUnverified
		diag.Note = "Upstream did not echo observed client IP; verify in upstream server logs. HTTP headers do not change TCP source IP."
		return diag
	}

	observedCanon := canonicalizeIPString(observedRaw)
	if observedCanon == "" {
		diag.UpstreamObservedIP = observedRaw
		diag.VerificationStatus = clientip.VerifyRejected
		diag.Note = fmt.Sprintf("Upstream returned an invalid %s header value (%q).", observedClientIPHeader, observedRaw)
		return diag
	}

	diag.UpstreamObservedIP = observedCanon
	forwardedCanon := canonicalizeIPString(forwardedClientIP)
	if forwardedCanon != "" && observedCanon == forwardedCanon {
		diag.VerificationStatus = clientip.VerifyVerified
		diag.Note = fmt.Sprintf("Verified via explicit upstream echo header %s matching ForwardedClientIP (%s).", observedClientIPHeader, forwardedCanon)
		return diag
	}

	diag.VerificationStatus = clientip.VerifyRejected
	diag.Note = fmt.Sprintf("Upstream observed IP (%s) does not match ForwardedClientIP (%s). Verify trusted proxy configuration on upstream.", observedCanon, forwardedCanon)
	return diag
}

func formatPublicInfoMessage(info PublicInfo) string {
	name := strings.TrimSpace(info.ServerName)
	if name == "" {
		name = "Emby"
	}
	parts := []string{fmt.Sprintf("Connected to %s", name)}
	if v := strings.TrimSpace(info.Version); v != "" {
		parts = append(parts, "v"+v)
	}
	if id := strings.TrimSpace(info.ID); id != "" {
		parts = append(parts, "ServerId="+id)
	}
	return strings.Join(parts, " ")
}

func countItemsSlice(m map[string]any) int {
	if m == nil {
		return 0
	}
	items, ok := m["Items"].([]any)
	if !ok {
		return 0
	}
	return len(items)
}

type playbackInfoProbeResponse struct {
	PlaySessionID string `json:"PlaySessionId"`
	MediaSources  []struct {
		ID              string `json:"Id"`
		Container       string `json:"Container"`
		DirectStreamURL string `json:"DirectStreamUrl"`
	} `json:"MediaSources"`
}

type playableItem struct {
	ID        string
	Container string
}

func extractPlayableItems(m map[string]any, limit int) []playableItem {
	if m == nil || limit <= 0 {
		return nil
	}
	items, ok := m["Items"].([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, limit)
	out := make([]playableItem, 0, min(len(items), limit))
	for _, raw := range items {
		obj, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		id, _ := obj["Id"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		container, _ := obj["Container"].(string)
		out = append(out, playableItem{
			ID:        id,
			Container: strings.TrimSpace(container),
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

func normalizeProbeContainer(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	s = strings.TrimPrefix(s, ".")
	if s == "" || len(s) > 16 {
		return ""
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')) {
			return ""
		}
	}
	return s
}

func buildRangeProbeCandidates(baseURL, itemID, container, msID, psID, directStreamURL string) []string {
	escapedID := url.PathEscape(itemID)
	var raw []string

	if ds := strings.TrimSpace(directStreamURL); ds != "" {
		raw = append(raw, ds)
	}

	buildWithQuery := func(path string, includeIDs bool) string {
		q := url.Values{"Static": {"true"}}
		if includeIDs {
			if msID != "" {
				q.Set("MediaSourceId", msID)
			}
			if psID != "" {
				q.Set("PlaySessionId", psID)
			}
		}
		return path + "?" + q.Encode()
	}

	if container != "" {
		raw = append(raw, buildWithQuery(fmt.Sprintf("/Videos/%s/stream.%s", escapedID, container), true))
		raw = append(raw, buildWithQuery(fmt.Sprintf("/videos/%s/original.%s", escapedID, container), true))
	}

	if msID != "" || psID != "" {
		raw = append(raw, buildWithQuery(fmt.Sprintf("/Videos/%s/stream", escapedID), true))
	}
	raw = append(raw, buildWithQuery(fmt.Sprintf("/Videos/%s/stream", escapedID), false))

	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, cand := range raw {
		key := canonicalProbeCandidateKey(baseURL, cand)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, cand)
	}
	return out
}

func canonicalProbeCandidateKey(baseURL, cand string) string {
	trimmed := strings.TrimSpace(cand)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "//") {
		if parsed, err := url.Parse(trimmed); err == nil && parsed.Scheme == "" {
			rel := trimmed
			if idx := strings.IndexByte(rel, '#'); idx >= 0 {
				rel = rel[:idx]
			}
			if isStandardEmbyRelativePath(rel) {
				if resolved, err := buildUpstreamURL(baseURL, rel, nil); err == nil {
					return resolved.String()
				}
			} else if origBase, err := ValidateUpstreamURL(baseURL); err == nil {
				if resolved, err := resolveOriginRelativeURL(origBase, rel); err == nil {
					return resolved.String()
				}
			}
		}
	}
	return trimmed
}

func isFatalRangeProbeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrSSRFBlocked) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch CategoryOf(err) {
	case CategoryAuthFailed,
		CategoryTokenExpired,
		CategoryDeviceUnauthorized,
		CategoryQuotaExceeded,
		CategoryRateLimited,
		CategoryIPPolicyRejected,
		CategoryNetwork:
		return true
	default:
		return false
	}
}

func extractAddrIP(addr string) string {
	s := strings.TrimSpace(addr)
	if s == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	return canonicalizeIPString(s)
}

func canonicalizeIPString(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	if idx := strings.IndexByte(s, '%'); idx > 0 {
		s = s[:idx]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}

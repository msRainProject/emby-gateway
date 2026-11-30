package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"relay/internal/metrics"
	"relay/internal/session"
	"relay/internal/storage"
	"relay/internal/transport"
	"relay/internal/upstream"
)

const (
	streamBufferSize      = 64 * 1024
	sessionTouchTimeout   = 2 * time.Second
	redirectBindingTTL    = 90 * time.Second
	maxDrainErrorBytes    = 512
	maxTokenLength        = 32
	maxDigitsLength       = 10
	maxUpstreamIDLength   = 256
)

var bufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, streamBufferSize)
		return &buf
	},
}

var (
	videoSafeQueryParams    = []string{"AudioStreamIndex", "SubtitleStreamIndex", "StartTimeTicks", "Tag"}
	subtitleSafeQueryParams = []string{"StartPositionTicks"}
	imageSafeQueryParams    = []string{"MaxWidth", "MaxHeight", "Width", "Height", "Quality", "Tag", "Format", "FillWidth", "FillHeight"}

	streamSafeResponseHeaders = []string{
		"Content-Type",
		"Content-Length",
		"Content-Range",
		"Accept-Ranges",
		"ETag",
		"Last-Modified",
		"Content-Disposition",
	}

	imageSafeResponseHeaders = []string{
		"Content-Type",
		"Content-Length",
		"ETag",
		"Last-Modified",
	}
)

type errorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// Streamer proxies media streams, subtitles, and images from authorized upstream Emby servers
// using bounded 64 KiB pooled buffers, strict session affinity, and request-scoped cancellation.
type Streamer struct {
	upClient     *upstream.Client
	sessions     *session.Manager
	collector    *metrics.Collector
	transportMgr *transport.Manager
	store        *storage.Store
	logger       *slog.Logger
}

// NewStreamer creates a new streaming data-plane proxy backed by upstream.Client, session.Manager,
// metrics.Collector, and structured logging.
func NewStreamer(upClient *upstream.Client, sessions *session.Manager, collector *metrics.Collector, logger *slog.Logger) *Streamer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Streamer{
		upClient:  upClient,
		sessions:  sessions,
		collector: collector,
		logger:    logger,
	}
}

// SetTransportManager attaches an optional Transport Manager enabling Smart Auto / Direct Redirect
// while preserving 100% of existing Streaming Proxy Pass behavior when nil or in Proxy mode.
func (s *Streamer) SetTransportManager(tm *transport.Manager) {
	if s != nil {
		s.transportMgr = tm
	}
}

// SetStore attaches an optional storage.Store so Proxy Pass records real media TTFB and
// playback stream success/failure telemetry separately from Emby control-plane API latency.
func (s *Streamer) SetStore(st *storage.Store) {
	if s != nil {
		s.store = st
	}
}

// StreamOptions controls per-request streaming behavior such as forcing Proxy Pass for ephemeral
// (no PlaySessionId) or download requests that must keep quota reservations held for the full stream.
type StreamOptions struct {
	ForceProxy bool
}

// ServeVideoStream streams a bound playback session's media file from its assigned upstream Emby server.
// It supports GET and HEAD, preserves HTTP Range/206/304/416 semantics, propagates client disconnects
// immediately via r.Context(), tracks HTTP connections separately from active playback sessions,
// and persists final transferred bytes on completion via a short detached context.
func (s *Streamer) ServeVideoStream(w http.ResponseWriter, r *http.Request, sess *storage.PlaybackSession, cc upstream.CallContext, container string) {
	s.ServeVideoStreamWithOptions(w, r, sess, cc, container, StreamOptions{})
}

// ServeVideoStreamWithOptions streams a bound playback session with explicit transport options.
func (s *Streamer) ServeVideoStreamWithOptions(w http.ResponseWriter, r *http.Request, sess *storage.PlaybackSession, cc upstream.CallContext, container string, opts StreamOptions) {
	if !requireGetOrHead(w, r) {
		return
	}
	if s.upClient == nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "upstream client unavailable")
		return
	}
	if sess == nil || !isValidUpstreamID(sess.UpstreamItemID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_session", "invalid playback session binding")
		return
	}
	if container != "" && !isAlphanumeric(container) {
		writeJSONError(w, http.StatusBadRequest, "invalid_container", "invalid stream container")
		return
	}

	fallbackContainer := strings.ToLower(container)
	if fallbackContainer == "" && isAlphanumeric(sess.StreamContainer) {
		fallbackContainer = strings.ToLower(sess.StreamContainer)
	}

	apiPath := fmt.Sprintf("/Videos/%s/stream", url.PathEscape(sess.UpstreamItemID))
	if container != "" {
		apiPath = fmt.Sprintf("/Videos/%s/stream.%s", url.PathEscape(sess.UpstreamItemID), container)
	}

	q := url.Values{}
	if r.URL != nil {
		copyAllowedQueryParams(q, r.URL.Query(), videoSafeQueryParams)
	}
	q.Set("Static", "true")
	if sess.UpstreamMediaSourceID != "" {
		q.Set("MediaSourceId", sess.UpstreamMediaSourceID)
	}
	if sess.UpstreamPlaySessionID != "" {
		q.Set("PlaySessionId", sess.UpstreamPlaySessionID)
	}

	streamCtx := r.Context()
	if s.sessions != nil && sess.ID != "" {
		var release func()
		streamCtx, release = s.sessions.RegisterStream(sess.ID, r.Context())
		defer release()
	}

	if s.collector != nil {
		s.collector.IncHTTPConn(sess.ID)
		defer s.collector.DecHTTPConn(sess.ID)
	}

	var (
		resp *http.Response
		err  error
	)

	boundURL := ""
	if s.sessions != nil && sess.ID != "" {
		boundURL = strings.TrimSpace(s.sessions.UpstreamStreamURL(sess.ID))
		if hdr := s.sessions.UpstreamStreamHeaders(sess.ID); len(hdr) > 0 {
			cc.ExtraStreamHeaders = hdr
		}
	}

	var (
		proxyFallbackReason string
		recordProxySuccess  bool
	)

	// Transport Manager: evaluate Smart Auto / Direct Redirect / Proxy Pass before streaming bytes.
	if s.transportMgr != nil {
		streamReqKey := buildRedirectRequestKey(container, boundURL, q, r.Header)

		// Reuse short-lived verified redirect binding on subsequent Range requests for the exact same
		// PlaySessionId and stream parameters without re-probing upstream on every seek.
		if !opts.ForceProxy && s.sessions != nil && sess.ID != "" {
			if rb, ok := s.sessions.GetRedirectBinding(sess.ID); ok && rb.RequestKey == streamReqKey {
				effMode, disabledReason := s.transportMgr.EffectivePolicy(cc.Upstream, sess.ClientName)
				if disabledReason == "" && (effMode == transport.PolicyAuto || effMode == transport.PolicyRedirect || effMode == transport.PolicyDirect) {
					if streamCtx.Err() != nil {
						return
					}
					if ssrfErr := s.transportMgr.CheckClientRedirectHost(streamCtx, cc.Upstream, rb.URL); ssrfErr == nil {
						touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
						recErr := s.sessions.RecordTransportDecision(touchCtx, sess.ID, rb.Mode, rb.Reason, "", "")
						cancel()
						if errors.Is(recErr, storage.ErrNotFound) {
							writeJSONError(w, http.StatusGone, "session_terminated", "playback session is no longer active")
							return
						}
						w.Header().Set("Location", rb.URL)
						w.Header().Set("Cache-Control", "private, no-store")
						w.Header().Set("Referrer-Policy", "no-referrer")
						statusCode := rb.StatusCode
						if statusCode != http.StatusTemporaryRedirect {
							statusCode = http.StatusFound
						}
						w.WriteHeader(statusCode)
						return
					}
				}
			}
		}

		var clientQ url.Values
		if r.URL != nil {
			clientQ = r.URL.Query()
		}
		dec, decErr := s.transportMgr.ResolveStream(streamCtx, transport.ResolveStreamRequest{
			Session:        sess,
			CallContext:    cc,
			Method:         r.Method,
			Container:      container,
			ClientName:     sess.ClientName,
			ClientHeaders:  r.Header,
			ClientQuery:    clientQ,
			BoundStreamURL: boundURL,
			ForceProxy:     opts.ForceProxy,
		})
		if decErr != nil {
			if errors.Is(streamCtx.Err(), context.Canceled) {
				return
			}
			if errors.Is(decErr, transport.ErrDirectRedirectUnsupported) ||
				errors.Is(decErr, transport.ErrRedirectLoop) ||
				errors.Is(decErr, transport.ErrTooManyRedirects) {
				s.logger.Warn("direct redirect rejected",
					"session_id", sess.ID,
					"upstream_id", sess.UpstreamID,
					"err", decErr.Error(),
				)
				writeJSONError(w, http.StatusBadGateway, "direct_redirect_unavailable", decErr.Error())
				return
			}
			s.writeUpstreamError(w, decErr, "video_stream", sess.UpstreamID)
			return
		}

		if dec.Mode == transport.ModeCDNRedirect || dec.Mode == transport.ModeDirect {
			if streamCtx.Err() != nil {
				return
			}
			touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
			if s.sessions != nil && sess.ID != "" {
				recErr := s.sessions.RecordTransportDecision(touchCtx, sess.ID, dec.Mode, dec.Reason, "", "")
				if errors.Is(recErr, storage.ErrNotFound) {
					cancel()
					writeJSONError(w, http.StatusGone, "session_terminated", "playback session is no longer active")
					return
				}
				if r.Method == http.MethodGet {
					if parsedTarget, parseErr := url.Parse(dec.RedirectURL); parseErr == nil {
						if ttl := transport.InferRedirectBindingTTL(parsedTarget, redirectBindingTTL); ttl > 0 {
							s.sessions.SetRedirectBinding(sess.ID, session.RedirectBinding{
								URL:        dec.RedirectURL,
								StatusCode: dec.RedirectStatusCode,
								Mode:       dec.Mode,
								Reason:     dec.Reason,
								RequestKey: streamReqKey,
								ExpiresAt:  time.Now().UTC().Add(ttl),
							})
						}
					}
				}
			}
			s.transportMgr.RecordUpstreamSuccess(touchCtx, sess.UpstreamID, dec.Mode, "")
			if s.store != nil {
				// Record redirect dispatch success only; leave ttfbMS=0 because Relay does not
				// observe the client's direct-to-CDN media TTFB (never fabricate client latency).
				s.store.RecordUpstreamMediaTelemetry(touchCtx, sess.UpstreamID, 0, true)
			}
			cancel()

			s.logger.Info("video stream redirected directly to authorized target",
				"session_id", sess.ID,
				"upstream_id", sess.UpstreamID,
				"transport_mode", dec.Mode,
				"status_code", dec.RedirectStatusCode,
				"hops", dec.RedirectHops,
				"client_auth_headers", transport.ClientAuthHeaderSignature(r.Header),
				"redacted_target", dec.RedactedURL,
			)
			w.Header().Set("Location", dec.RedirectURL)
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			statusCode := dec.RedirectStatusCode
			if statusCode != http.StatusTemporaryRedirect {
				statusCode = http.StatusFound
			}
			w.WriteHeader(statusCode)
			return
		}

		// ModeProxy: record honest transport_mode & fallback_reason; if ResolveStream already opened
		// the upstream streaming response, reuse it directly to avoid a duplicate upstream round-trip.
		proxyFallbackReason = dec.FallbackReason
		recordProxySuccess = true
		if s.sessions != nil && sess.ID != "" {
			touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
			_ = s.sessions.RecordTransportDecision(touchCtx, sess.ID, transport.ModeProxy, dec.Reason, dec.FallbackReason, "")
			cancel()
		}
		if dec.OpenResponse != nil {
			resp = dec.OpenResponse
		}
	}

	streamOpenStart := time.Now()
	needFallback := resp == nil
	if resp == nil && boundURL != "" {
		resp, _, err = s.upClient.OpenStreamURL(streamCtx, cc, r.Method, boundURL, r.Header)
		if err == nil || streamCtx.Err() != nil {
			needFallback = false
		} else if !upstream.IsRetryableBoundStreamError(err) {
			needFallback = false
		}
	}

	if needFallback {
		candidates := make([]string, 0, 3)
		candidates = append(candidates, apiPath)
		if fallbackContainer != "" {
			if container == "" {
				candidates = append(candidates, fmt.Sprintf("/Videos/%s/stream.%s", url.PathEscape(sess.UpstreamItemID), fallbackContainer))
			}
			candidates = append(candidates, fmt.Sprintf("/videos/%s/original.%s", url.PathEscape(sess.UpstreamItemID), fallbackContainer))
		}
		if container != "" {
			candidates = append(candidates, fmt.Sprintf("/Videos/%s/stream", url.PathEscape(sess.UpstreamItemID)))
		}
		for i, candPath := range candidates {
			resp, _, err = s.upClient.OpenStream(streamCtx, cc, r.Method, candPath, q, r.Header)
			if err == nil || streamCtx.Err() != nil || i == len(candidates)-1 {
				break
			}
			if !upstream.IsRetryableBoundStreamError(err) {
				break
			}
		}
	}
	if err != nil {
		if errors.Is(streamCtx.Err(), context.Canceled) {
			s.logger.Debug("video stream canceled before upstream response",
				"session_id", sess.ID,
				"upstream_id", sess.UpstreamID,
			)
			return
		}
		if s.store != nil {
			touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
			s.store.RecordUpstreamMediaTelemetry(touchCtx, sess.UpstreamID, 0, false)
			cancel()
		}
		s.writeUpstreamError(w, err, "video_stream", sess.UpstreamID)
		return
	}
	defer resp.Body.Close()

	if s.store != nil {
		ttfbMS := int(time.Since(streamOpenStart).Milliseconds())
		if ttfbMS < 1 {
			ttfbMS = 1
		}
		touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
		s.store.RecordUpstreamMediaTelemetry(touchCtx, sess.UpstreamID, ttfbMS, true)
		cancel()
	}

	if recordProxySuccess && s.transportMgr != nil {
		touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
		s.transportMgr.RecordUpstreamSuccess(touchCtx, sess.UpstreamID, transport.ModeProxy, proxyFallbackReason)
		cancel()
	}

	trafficKey := metrics.TrafficKey{
		UserID:            sess.UserID,
		UpstreamID:        sess.UpstreamID,
		UpstreamAccountID: sess.UpstreamAccountID,
	}
	if s.collector != nil {
		s.collector.RecordBytes(trafficKey, 0, 0, true)
	}

	sendBody := shouldSendBody(r.Method, resp.StatusCode)
	copySafeHeaders(w.Header(), resp.Header, streamSafeResponseHeaders, resp.StatusCode)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(resp.StatusCode)

	var totalWritten int64
	if sendBody {
		var copyErr error
		totalWritten, copyErr = s.copyStream(streamCtx, w, resp.Body, trafficKey)
		if copyErr != nil && !errors.Is(copyErr, context.Canceled) {
			s.logger.Debug("video stream ended early",
				"session_id", sess.ID,
				"upstream_id", sess.UpstreamID,
				"bytes_written", totalWritten,
				"error", copyErr,
			)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainErrorBytes))
	}

	if s.sessions != nil && sess.ID != "" {
		touchCtx, cancel := context.WithTimeout(context.Background(), sessionTouchTimeout)
		defer cancel()
		if touchErr := s.sessions.RecordStreamBytes(touchCtx, sess.ID, totalWritten); touchErr != nil {
			s.logger.Debug("record stream bytes failed",
				"session_id", sess.ID,
				"bytes_written", totalWritten,
				"error", touchErr,
			)
		}
	}
}

// ServeSubtitle proxies an upstream Emby subtitle stream using bounded 64 KiB buffers.
func (s *Streamer) ServeSubtitle(w http.ResponseWriter, r *http.Request, userID string, cc upstream.CallContext, upstreamItemID, upstreamMSID, index, format string) {
	if !requireGetOrHead(w, r) {
		return
	}
	if s.upClient == nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "upstream client unavailable")
		return
	}
	if !isValidUpstreamID(upstreamItemID) || !isValidUpstreamID(upstreamMSID) {
		writeJSONError(w, http.StatusBadRequest, "invalid_item", "invalid subtitle item or media source identifier")
		return
	}
	if !isDigits(index) {
		writeJSONError(w, http.StatusBadRequest, "invalid_subtitle_index", "invalid subtitle stream index")
		return
	}
	if !isAlphanumeric(format) {
		writeJSONError(w, http.StatusBadRequest, "invalid_subtitle_format", "invalid subtitle format")
		return
	}

	apiPath := fmt.Sprintf("/Videos/%s/%s/Subtitles/%s/Stream.%s",
		url.PathEscape(upstreamItemID),
		url.PathEscape(upstreamMSID),
		index,
		format,
	)

	q := url.Values{}
	if r.URL != nil {
		copyAllowedQueryParams(q, r.URL.Query(), subtitleSafeQueryParams)
	}

	if s.collector != nil {
		s.collector.IncHTTPConn("")
		defer s.collector.DecHTTPConn("")
	}

	resp, _, err := s.upClient.OpenStream(r.Context(), cc, r.Method, apiPath, q, r.Header)
	if err != nil {
		if errors.Is(r.Context().Err(), context.Canceled) {
			return
		}
		s.writeUpstreamError(w, err, "subtitle_stream", cc.Upstream.ID)
		return
	}
	defer resp.Body.Close()

	trafficKey := metrics.TrafficKey{
		UserID:            userID,
		UpstreamID:        cc.Upstream.ID,
		UpstreamAccountID: cc.Account.ID,
	}
	if s.collector != nil {
		s.collector.RecordBytes(trafficKey, 0, 0, true)
	}

	sendBody := shouldSendBody(r.Method, resp.StatusCode)
	copySafeHeaders(w.Header(), resp.Header, streamSafeResponseHeaders, resp.StatusCode)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(resp.StatusCode)

	if sendBody {
		if _, copyErr := s.copyStream(r.Context(), w, resp.Body, trafficKey); copyErr != nil && !errors.Is(copyErr, context.Canceled) {
			s.logger.Debug("subtitle stream ended early",
				"upstream_id", cc.Upstream.ID,
				"error", copyErr,
			)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainErrorBytes))
	}
}

// ImageCandidate identifies one upstream item image source for multi-upstream failover.
type ImageCandidate struct {
	CallContext    upstream.CallContext
	UpstreamItemID string
}

// ServeImage proxies an upstream Emby image resource using bounded 64 KiB buffers.
func (s *Streamer) ServeImage(w http.ResponseWriter, r *http.Request, userID string, cc upstream.CallContext, upstreamItemID, imageType, imageIndex string) {
	s.ServeImageCandidates(w, r, userID, []ImageCandidate{{
		CallContext:    cc,
		UpstreamItemID: upstreamItemID,
	}}, imageType, imageIndex)
}

// ServeImageCandidates tries health-ordered upstream image candidates in sequence and proxies
// the first successful response using bounded 64 KiB buffers.
func (s *Streamer) ServeImageCandidates(w http.ResponseWriter, r *http.Request, userID string, candidates []ImageCandidate, imageType, imageIndex string) {
	if !requireGetOrHead(w, r) {
		return
	}
	if s.upClient == nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "upstream client unavailable")
		return
	}
	if len(candidates) == 0 {
		writeJSONError(w, http.StatusNotFound, "item_not_found", "no image source available")
		return
	}
	if !isAlphanumeric(imageType) {
		writeJSONError(w, http.StatusBadRequest, "invalid_image_type", "invalid image type")
		return
	}
	if imageIndex != "" && !isDigits(imageIndex) {
		writeJSONError(w, http.StatusBadRequest, "invalid_image_index", "invalid image index")
		return
	}

	q := url.Values{}
	if r.URL != nil {
		copyAllowedQueryParams(q, r.URL.Query(), imageSafeQueryParams)
	}

	if s.collector != nil {
		s.collector.IncHTTPConn("")
		defer s.collector.DecHTTPConn("")
	}

	var (
		resp     *http.Response
		chosenCC upstream.CallContext
		lastErr  error
	)
	for i, cand := range candidates {
		if !isValidUpstreamID(cand.UpstreamItemID) {
			if len(candidates) == 1 {
				writeJSONError(w, http.StatusBadRequest, "invalid_item", "invalid item identifier")
				return
			}
			continue
		}
		apiPath := fmt.Sprintf("/Items/%s/Images/%s", url.PathEscape(cand.UpstreamItemID), imageType)
		if imageIndex != "" {
			apiPath = fmt.Sprintf("/Items/%s/Images/%s/%s", url.PathEscape(cand.UpstreamItemID), imageType, imageIndex)
		}
		attemptResp, _, attemptErr := s.upClient.OpenStream(r.Context(), cand.CallContext, r.Method, apiPath, q, r.Header)
		if attemptErr != nil {
			if errors.Is(r.Context().Err(), context.Canceled) {
				return
			}
			lastErr = attemptErr
			chosenCC = cand.CallContext
			continue
		}
		// If this upstream returned 4xx/5xx and we have more fallback upstreams, try the next one.
		if attemptResp.StatusCode >= 400 && i < len(candidates)-1 {
			_, _ = io.Copy(io.Discard, io.LimitReader(attemptResp.Body, maxDrainErrorBytes))
			_ = attemptResp.Body.Close()
			continue
		}
		resp = attemptResp
		chosenCC = cand.CallContext
		lastErr = nil
		break
	}
	if resp == nil {
		if lastErr != nil {
			s.writeUpstreamError(w, lastErr, "image_stream", chosenCC.Upstream.ID)
			return
		}
		writeJSONError(w, http.StatusNotFound, "image_not_found", "requested image was not found")
		return
	}
	defer resp.Body.Close()

	trafficKey := metrics.TrafficKey{
		UserID:            userID,
		UpstreamID:        chosenCC.Upstream.ID,
		UpstreamAccountID: chosenCC.Account.ID,
	}
	if s.collector != nil {
		s.collector.RecordBytes(trafficKey, 0, 0, true)
	}

	sendBody := shouldSendBody(r.Method, resp.StatusCode)
	copySafeHeaders(w.Header(), resp.Header, imageSafeResponseHeaders, resp.StatusCode)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Add("Vary", "Authorization, X-Emby-Token")
	w.WriteHeader(resp.StatusCode)

	if sendBody {
		if _, copyErr := s.copyStream(r.Context(), w, resp.Body, trafficKey); copyErr != nil && !errors.Is(copyErr, context.Canceled) {
			s.logger.Debug("image stream ended early",
				"upstream_id", chosenCC.Upstream.ID,
				"error", copyErr,
			)
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainErrorBytes))
	}
}

// ServeHLSNotImplemented returns an honest HTTP 501 response for Phase 2 HLS rewriting endpoints.
func (s *Streamer) ServeHLSNotImplemented(w http.ResponseWriter, r *http.Request) {
	writeJSONError(w, http.StatusNotImplemented, "not_implemented", "HLS playlist rewriting is scheduled for Phase 2")
}

func (s *Streamer) copyStream(ctx context.Context, w http.ResponseWriter, body io.Reader, key metrics.TrafficKey) (int64, error) {
	bufPtr := bufferPool.Get().(*[]byte)
	buf := *bufPtr
	defer bufferPool.Put(bufPtr)

	rc := http.NewResponseController(w)
	var totalWritten int64

	for {
		if err := ctx.Err(); err != nil {
			return totalWritten, err
		}

		nr, readErr := body.Read(buf)
		if nr > 0 {
			if err := ctx.Err(); err != nil {
				if s.collector != nil {
					s.collector.RecordBytes(key, int64(nr), 0, false)
				}
				return totalWritten, err
			}
			nw, writeErr := w.Write(buf[:nr])
			if nw > 0 {
				totalWritten += int64(nw)
			}
			if s.collector != nil {
				s.collector.RecordBytes(key, int64(nr), int64(nw), false)
			}
			if writeErr != nil {
				return totalWritten, writeErr
			}
			if nw != nr {
				return totalWritten, io.ErrShortWrite
			}
			if err := ctx.Err(); err != nil {
				return totalWritten, err
			}
			_ = rc.Flush()
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return totalWritten, nil
			}
			return totalWritten, readErr
		}
	}
}

func (s *Streamer) writeUpstreamError(w http.ResponseWriter, err error, operation, upstreamID string) {
	cat := upstream.CategoryOf(err)
	var ue *upstream.UpstreamError
	errors.As(err, &ue)

	status := http.StatusBadGateway
	errCode := string(cat)
	if errCode == "" {
		errCode = string(upstream.CategoryUnknown)
	}
	msg := "upstream media stream error"

	switch cat {
	case upstream.CategoryNotFound:
		status = http.StatusNotFound
		msg = "requested media resource was not found on upstream"
	case upstream.CategoryDeviceUnauthorized:
		status = http.StatusForbidden
		msg = "device is not authorized on upstream"
	case upstream.CategoryIPPolicyRejected:
		status = http.StatusForbidden
		msg = "request rejected by upstream IP policy"
	case upstream.CategoryQuotaExceeded:
		status = http.StatusTooManyRequests
		msg = "upstream playback quota exceeded"
	case upstream.CategoryRateLimited:
		status = http.StatusTooManyRequests
		msg = "upstream rate limit exceeded"
	case upstream.CategoryAuthFailed, upstream.CategoryTokenExpired:
		// Upstream HTTP 403 on a media stream open (after PlaybackInfo already succeeded)
		// indicates the upstream origin/CDN refused the media stream rather than broken Relay
		// gateway auth; return honest 403 so clients do not endlessly retry 502s.
		if ue != nil && ue.StatusCode == http.StatusForbidden && cat == upstream.CategoryAuthFailed {
			status = http.StatusForbidden
			errCode = "stream_forbidden"
			msg = "upstream refused the media stream (HTTP 403)"
		} else {
			status = http.StatusBadGateway
			msg = "upstream account authentication failed"
		}
	case upstream.CategoryUpstreamServer:
		if ue != nil && ue.StatusCode == http.StatusGatewayTimeout {
			status = http.StatusGatewayTimeout
			msg = "upstream server timed out"
		} else {
			status = http.StatusBadGateway
			msg = "upstream server error"
		}
	case upstream.CategoryNetwork:
		if isTimeoutError(err) {
			status = http.StatusGatewayTimeout
			msg = "upstream connection timed out"
		} else {
			status = http.StatusBadGateway
			msg = "failed to reach upstream server"
		}
	default:
		status = http.StatusBadGateway
		msg = "unexpected upstream error"
	}

	if ue != nil && ue.RetryAfter > 0 && status == http.StatusTooManyRequests {
		secs := int(math.Ceil(ue.RetryAfter.Seconds()))
		if secs > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
	}

	upStatus := 0
	if ue != nil {
		upStatus = ue.StatusCode
	}
	s.logger.Warn("upstream stream request failed",
		"operation", operation,
		"upstream_id", upstreamID,
		"category", cat,
		"upstream_status", upStatus,
		"http_status", status,
	)

	writeJSONError(w, status, errCode, msg)
}

func buildRedirectRequestKey(container, boundURL string, q url.Values, clientHeaders http.Header) string {
	return strings.Join([]string{
		strings.ToLower(strings.TrimSpace(container)),
		strings.TrimSpace(boundURL),
		q.Get("AudioStreamIndex"),
		q.Get("SubtitleStreamIndex"),
		q.Get("StartTimeTicks"),
		transport.ClientAuthHeaderSignature(clientHeaders),
		transport.NormalizeClientUAFamily(clientHeaders.Get("User-Agent")),
	}, "|")
}

func requireGetOrHead(w http.ResponseWriter, r *http.Request) bool {
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET and HEAD are supported")
		return false
	}
	return true
}

func shouldSendBody(method string, statusCode int) bool {
	if method != http.MethodGet {
		return false
	}
	return statusCode != http.StatusNotModified && statusCode != http.StatusRequestedRangeNotSatisfiable
}

func copySafeHeaders(dst, src http.Header, allowlist []string, statusCode int) {
	if dst == nil || src == nil {
		return
	}
	// Preserve Content-Length on HEAD/GET 200/206 responses; omit Content-Length on 304/416
	// where Relay intentionally sends no body so HTTP framing stays valid.
	omitContentLength := statusCode == http.StatusNotModified || statusCode == http.StatusRequestedRangeNotSatisfiable

	for _, name := range allowlist {
		if omitContentLength && strings.EqualFold(name, "Content-Length") {
			continue
		}
		vals := src.Values(name)
		if len(vals) == 0 {
			continue
		}
		dst.Del(name)
		for _, v := range vals {
			if !containsCRLF(v) {
				dst.Add(name, v)
			}
		}
	}
}

func copyAllowedQueryParams(dst, src url.Values, allowed []string) {
	if len(src) == 0 {
		return
	}
	for _, canonical := range allowed {
		if vals, ok := src[canonical]; ok {
			if v := firstSafeValue(vals); v != "" {
				dst.Set(canonical, v)
				continue
			}
		}
		for k, vals := range src {
			if strings.EqualFold(k, canonical) {
				if v := firstSafeValue(vals); v != "" {
					dst.Set(canonical, v)
					break
				}
			}
		}
	}
}

func firstSafeValue(vals []string) string {
	for _, v := range vals {
		if v != "" && !hasControlChars(v) {
			return v
		}
	}
	return ""
}

func isAlphanumeric(s string) bool {
	if len(s) == 0 || len(s) > maxTokenLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isUpper && !isDigit {
			return false
		}
	}
	return true
}

func isDigits(s string) bool {
	if len(s) == 0 || len(s) > maxDigitsLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidUpstreamID(s string) bool {
	if len(s) == 0 || len(s) > maxUpstreamIDLength {
		return false
	}
	if s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '/', '\\', '?', '#':
			return false
		}
	}
	return true
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func containsCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorResponse{
		Error:   code,
		Message: message,
	})
}

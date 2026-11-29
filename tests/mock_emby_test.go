package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	mockUpstreamServerID   = "mock-upstream-emby-server-001"
	mockUpstreamServerName = "Mock Upstream Emby"
	mockUpstreamVersion    = "4.8.10.0"
	mockUpstreamUsername   = "emby_upstream_user"
	mockUpstreamPassword   = "UpstreamSecretPass123!"
	mockUpstreamUserID     = "up-user-001"

	mockLibMoviesID  = "up-lib-movies"
	mockLibShowsID   = "up-lib-shows"
	mockMovie1ID     = "up-movie-andor"
	mockMovie1MSID   = "up-ms-movie-andor"
	mockMovie2ID     = "up-movie-br2049"
	mockMovie2MSID   = "up-ms-movie-br2049"
	mockSeriesID     = "up-series-andor"
	mockSeason1ID    = "up-season-andor-1"
	mockEpisode1ID   = "up-ep-andor-s01e01"
	mockEpisode1MSID = "up-ms-ep-andor-s01e01"
	mockEpisode2ID   = "up-ep-andor-s01e02"
	mockEpisode2MSID = "up-ms-ep-andor-s01e02"

	mockVideoSizeBytes = 2 * 1024 * 1024 // Deterministic 2 MiB payload
)

// faultInjection configures thread-safe HTTP fault injection on mockEmbyUpstream.
type faultInjection struct {
	StatusCode    int
	Body          string
	Headers       map[string]string
	MatchPath     string // Optional case-insensitive substring filter on normalized path (empty = all)
	IncludeAuth   bool   // Apply fault to /Users/AuthenticateByName as well
	IncludePublic bool   // Apply fault to /System/Info/Public as well
	Remaining     int    // 0 = disabled, < 0 = persistent/infinite, > 0 = trigger N times then clear
}

type capturedRequest struct {
	Method          string
	RawPath         string
	NormPath        string
	RawQuery        string
	Query           url.Values
	Headers         http.Header
	Body            []byte
	EmbyAuthHeader  string
	EmbyToken       string
	ParsedDeviceID  string
	XRealIP         string
	XForwardedFor   string
	XForwardedProto string
	Forwarded       string
	Range           string
	Timestamp       time.Time
}

type capturedPlaybackEvent struct {
	SubPath       string // "", "/Progress", "/Stopped"
	ItemID        string
	MediaSourceID string
	PlaySessionID string
	PositionTicks int64
	IsPaused      bool
	Raw           map[string]any
}

// mockEmbyUpstream is a configurable httptest Emby server with thread-safe fault injection,
// deterministic 2 MiB video payload, subtitles, poster image, Movie + TV hierarchy,
// request capture, slow streaming cancellation tracking, TCP hijack/reset, and optional
// X-Relay-Observed-Client-IP echo support.
type mockEmbyUpstream struct {
	Server *httptest.Server
	URL    string

	videoPayload    []byte
	subtitlePayload []byte
	imagePayload    []byte
	contentModTime  time.Time

	mu                   sync.Mutex
	serverID             string
	validUsername        string
	validPassword        string
	upstreamUserID       string
	tokenSeq             int
	playSessionSeq       int
	activeTokens         map[string]bool
	latestIssuedToken    string
	favorites            map[string]bool
	played               map[string]bool
	fault                faultInjection
	delay                time.Duration
	slowStream           bool
	slowChunkSize        int
	slowInterval         time.Duration
	hijackMode           string // "", "before_headers", "mid_stream"
	echoObservedIP       bool
	echoObservedIPForced string
	requests             []capturedRequest
	playbackEvents       []capturedPlaybackEvent
	authCalls            int
	streamCanceledCount  atomic.Int64
	streamCanceledCh     chan struct{}
}

func newMockEmbyUpstream() *mockEmbyUpstream {
	m := &mockEmbyUpstream{
		videoPayload:     generateDeterministicVideo(mockVideoSizeBytes),
		subtitlePayload:  []byte("1\n00:00:01,000 --> 00:00:04,500\nWelcome to Relay Emby Federation Gateway.\n\n2\n00:00:05,000 --> 00:00:09,000\nDirect stream verification subtitle.\n"),
		imagePayload:     minimalValidPNG(),
		contentModTime:   time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		serverID:         mockUpstreamServerID,
		validUsername:    mockUpstreamUsername,
		validPassword:    mockUpstreamPassword,
		upstreamUserID:   mockUpstreamUserID,
		activeTokens:     make(map[string]bool),
		favorites:        make(map[string]bool),
		played:           make(map[string]bool),
		slowChunkSize:    16 * 1024,
		slowInterval:     40 * time.Millisecond,
		streamCanceledCh: make(chan struct{}, 32),
	}
	m.Server = httptest.NewServer(m)
	m.URL = m.Server.URL
	return m
}

func (m *mockEmbyUpstream) Close() {
	if m.Server != nil {
		m.Server.Close()
	}
}

func (m *mockEmbyUpstream) SetFault(f faultInjection) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fault = f
}

func (m *mockEmbyUpstream) ClearFault() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fault = faultInjection{}
}

func (m *mockEmbyUpstream) SetDelay(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.delay = d
}

func (m *mockEmbyUpstream) SetSlowStream(enabled bool, chunkSize int, interval time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.slowStream = enabled
	if chunkSize > 0 {
		m.slowChunkSize = chunkSize
	}
	if interval > 0 {
		m.slowInterval = interval
	}
}

func (m *mockEmbyUpstream) SetHijackMode(mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hijackMode = mode
}

func (m *mockEmbyUpstream) SetEchoObservedClientIP(enabled bool, forcedOverride string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.echoObservedIP = enabled
	m.echoObservedIPForced = forcedOverride
}

func (m *mockEmbyUpstream) ResetRequests() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests = nil
}

func (m *mockEmbyUpstream) Requests() []capturedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]capturedRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

func (m *mockEmbyUpstream) PlaybackEvents() []capturedPlaybackEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]capturedPlaybackEvent, len(m.playbackEvents))
	copy(out, m.playbackEvents)
	return out
}

func (m *mockEmbyUpstream) LatestIssuedToken() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.latestIssuedToken
}

func (m *mockEmbyUpstream) AuthCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.authCalls
}

func (m *mockEmbyUpstream) StreamCanceledCount() int64 {
	return m.streamCanceledCount.Load()
}

func (m *mockEmbyUpstream) StreamCanceledCh() <-chan struct{} {
	return m.streamCanceledCh
}

func (m *mockEmbyUpstream) recordStreamCancel() {
	m.streamCanceledCount.Add(1)
	select {
	case m.streamCanceledCh <- struct{}{}:
	default:
	}
}

func (m *mockEmbyUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rawBody, _ := io.ReadAll(r.Body)
	normPath := normalizeMockPath(r.URL.Path)

	rec := capturedRequest{
		Method:          r.Method,
		RawPath:         r.URL.Path,
		NormPath:        normPath,
		RawQuery:        r.URL.RawQuery,
		Query:           cloneURLValues(r.URL.Query()),
		Headers:         r.Header.Clone(),
		Body:            rawBody,
		EmbyAuthHeader:  r.Header.Get("X-Emby-Authorization"),
		EmbyToken:       extractMockToken(r),
		ParsedDeviceID:  extractMockDeviceID(r.Header.Get("X-Emby-Authorization")),
		XRealIP:         r.Header.Get("X-Real-IP"),
		XForwardedFor:   r.Header.Get("X-Forwarded-For"),
		XForwardedProto: r.Header.Get("X-Forwarded-Proto"),
		Forwarded:       r.Header.Get("Forwarded"),
		Range:           r.Header.Get("Range"),
		Timestamp:       time.Now().UTC(),
	}

	m.mu.Lock()
	m.requests = append(m.requests, rec)
	delay := m.delay
	hijackMode := m.hijackMode
	echoEnabled := m.echoObservedIP
	echoForced := m.echoObservedIPForced
	m.mu.Unlock()

	// Optional context-aware latency injection.
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	// Abrupt TCP connection reset before sending any HTTP headers.
	if hijackMode == "before_headers" {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		return
	}

	// Optional X-Relay-Observed-Client-IP echo header for honest trusted_forward verification.
	if echoEnabled {
		observed := echoForced
		if observed == "" {
			if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
				observed = xrip
			} else if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
				observed = host
			} else {
				observed = r.RemoteAddr
			}
		}
		if observed != "" {
			w.Header().Set("X-Relay-Observed-Client-IP", observed)
		}
	}

	isPublic := strings.EqualFold(normPath, "/System/Info/Public")
	isAuth := strings.EqualFold(normPath, "/Users/AuthenticateByName")

	// Check configurable fault injection.
	if f, triggered := m.consumeFault(normPath, isPublic, isAuth); triggered {
		for k, v := range f.Headers {
			w.Header().Set(k, v)
		}
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
		}
		w.WriteHeader(f.StatusCode)
		if f.Body != "" {
			_, _ = io.WriteString(w, f.Body)
		}
		return
	}

	// 1. Public discovery endpoint.
	if isPublic && r.Method == http.MethodGet {
		writeMockJSON(w, http.StatusOK, map[string]any{
			"ServerName":   mockUpstreamServerName,
			"Version":      mockUpstreamVersion,
			"Id":           m.serverID,
			"LocalAddress": m.URL,
			"WanAddress":   m.URL,
		})
		return
	}

	// 2. Upstream authentication endpoint.
	if isAuth && r.Method == http.MethodPost {
		m.handleAuth(w, rawBody)
		return
	}

	// 3. Enforce valid upstream token on all other endpoints.
	if !m.isValidToken(rec.EmbyToken) {
		writeMockJSON(w, http.StatusUnauthorized, map[string]any{
			"Message": "Token expired or invalid",
		})
		return
	}

	// 4. Authenticated endpoints dispatch.
	lowerPath := strings.ToLower(normPath)
	segs := splitNonEmpty(normPath)

	switch {
	case lowerPath == "/system/info" && r.Method == http.MethodGet:
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Id":              m.serverID,
			"ServerName":      mockUpstreamServerName,
			"Version":         mockUpstreamVersion,
			"OperatingSystem": "Linux",
		})
		return

	case len(segs) == 3 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "Views") && r.Method == http.MethodGet:
		views := m.buildViews()
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Items":            views,
			"TotalRecordCount": len(views),
		})
		return

	case len(segs) == 4 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "Items") && strings.EqualFold(segs[3], "Latest") && r.Method == http.MethodGet:
		writeMockJSON(w, http.StatusOK, m.buildLatestItems(r.URL.Query()))
		return

	case len(segs) == 4 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "Items") && strings.EqualFold(segs[3], "Resume") && r.Method == http.MethodGet:
		items := m.buildResumeItems()
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Items":            items,
			"TotalRecordCount": len(items),
		})
		return

	case (len(segs) == 3 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "Items") && r.Method == http.MethodGet) ||
		(len(segs) == 1 && strings.EqualFold(segs[0], "Items") && r.Method == http.MethodGet):
		items := m.queryItems(r.URL.Query())
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Items":            items,
			"TotalRecordCount": len(items),
		})
		return

	case (len(segs) == 4 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "Items") && r.Method == http.MethodGet) ||
		(len(segs) == 2 && strings.EqualFold(segs[0], "Items") && r.Method == http.MethodGet):
		itemID := segs[len(segs)-1]
		item, ok := m.buildItemByID(itemID)
		if !ok {
			writeMockJSON(w, http.StatusNotFound, map[string]any{"Message": "Item not found"})
			return
		}
		writeMockJSON(w, http.StatusOK, item)
		return

	case len(segs) == 3 && strings.EqualFold(segs[0], "Shows") && strings.EqualFold(segs[2], "Seasons") && r.Method == http.MethodGet:
		if segs[1] != mockSeriesID {
			writeMockJSON(w, http.StatusNotFound, map[string]any{"Message": "Series not found"})
			return
		}
		season, _ := m.buildItemByID(mockSeason1ID)
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Items":            []map[string]any{season},
			"TotalRecordCount": 1,
		})
		return

	case len(segs) == 3 && strings.EqualFold(segs[0], "Shows") && strings.EqualFold(segs[2], "Episodes") && r.Method == http.MethodGet:
		if segs[1] != mockSeriesID {
			writeMockJSON(w, http.StatusNotFound, map[string]any{"Message": "Series not found"})
			return
		}
		seasonFilter := queryCI(r.URL.Query(), "SeasonId")
		if seasonFilter != "" && seasonFilter != mockSeason1ID {
			writeMockJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
			return
		}
		ep1, _ := m.buildItemByID(mockEpisode1ID)
		ep2, _ := m.buildItemByID(mockEpisode2ID)
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Items":            []map[string]any{ep1, ep2},
			"TotalRecordCount": 2,
		})
		return

	case len(segs) == 2 && strings.EqualFold(segs[0], "Shows") && strings.EqualFold(segs[1], "NextUp") && r.Method == http.MethodGet:
		ep2, _ := m.buildItemByID(mockEpisode2ID)
		writeMockJSON(w, http.StatusOK, map[string]any{
			"Items":            []map[string]any{ep2},
			"TotalRecordCount": 1,
		})
		return

	case len(segs) == 2 && strings.EqualFold(segs[0], "Search") && strings.EqualFold(segs[1], "Hints") && r.Method == http.MethodGet:
		hints := m.searchHints(queryCI(r.URL.Query(), "searchTerm"))
		writeMockJSON(w, http.StatusOK, map[string]any{
			"SearchHints":      hints,
			"TotalRecordCount": len(hints),
		})
		return

	case len(segs) == 3 && strings.EqualFold(segs[0], "Items") && strings.EqualFold(segs[2], "PlaybackInfo") &&
		(r.Method == http.MethodPost || r.Method == http.MethodGet):
		m.handlePlaybackInfo(w, segs[1])
		return

	case len(segs) == 3 && strings.EqualFold(segs[0], "Videos") &&
		(strings.EqualFold(segs[2], "stream") || strings.HasPrefix(strings.ToLower(segs[2]), "stream.")) &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead):
		m.handleVideoStream(w, r, segs[1])
		return

	case len(segs) == 6 && strings.EqualFold(segs[0], "Videos") && strings.EqualFold(segs[3], "Subtitles") &&
		strings.HasPrefix(strings.ToLower(segs[5]), "stream.") &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead):
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeContent(w, r, "subtitle.srt", m.contentModTime, bytes.NewReader(m.subtitlePayload))
		return

	case (len(segs) == 4 || len(segs) == 5) && strings.EqualFold(segs[0], "Items") && strings.EqualFold(segs[2], "Images") &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead):
		if _, ok := m.buildItemByID(segs[1]); !ok {
			writeMockJSON(w, http.StatusNotFound, map[string]any{"Message": "Item not found"})
			return
		}
		w.Header().Set("Content-Type", "image/png")
		http.ServeContent(w, r, "primary.png", m.contentModTime, bytes.NewReader(m.imagePayload))
		return

	case len(segs) >= 2 && strings.EqualFold(segs[0], "Sessions") && strings.EqualFold(segs[1], "Playing") && r.Method == http.MethodPost:
		subPath := ""
		if len(segs) >= 3 {
			subPath = "/" + segs[2]
		}
		m.handlePlaybackEvent(w, subPath, rawBody)
		return

	case len(segs) == 4 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "FavoriteItems") &&
		(r.Method == http.MethodPost || r.Method == http.MethodDelete):
		fav := r.Method == http.MethodPost
		m.handleSetFavorite(w, segs[3], fav)
		return

	case len(segs) == 4 && strings.EqualFold(segs[0], "Users") && strings.EqualFold(segs[2], "PlayedItems") &&
		(r.Method == http.MethodPost || r.Method == http.MethodDelete):
		played := r.Method == http.MethodPost
		m.handleSetPlayed(w, segs[3], played)
		return
	}

	writeMockJSON(w, http.StatusNotFound, map[string]any{
		"Message": fmt.Sprintf("Mock Emby route not found: %s %s", r.Method, normPath),
	})
}

func (m *mockEmbyUpstream) consumeFault(normPath string, isPublic, isAuth bool) (faultInjection, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fault.Remaining == 0 || m.fault.StatusCode == 0 {
		return faultInjection{}, false
	}
	if isPublic && !m.fault.IncludePublic {
		return faultInjection{}, false
	}
	if isAuth && !m.fault.IncludeAuth {
		return faultInjection{}, false
	}
	if m.fault.MatchPath != "" && !strings.Contains(strings.ToLower(normPath), strings.ToLower(m.fault.MatchPath)) {
		return faultInjection{}, false
	}
	triggered := m.fault
	if m.fault.Remaining > 0 {
		m.fault.Remaining--
	}
	return triggered, true
}

func (m *mockEmbyUpstream) handleAuth(w http.ResponseWriter, rawBody []byte) {
	var body struct {
		Username string `json:"Username"`
		Pw       string `json:"Pw"`
		Password string `json:"Password"`
	}
	_ = json.Unmarshal(rawBody, &body)
	pw := body.Pw
	if pw == "" {
		pw = body.Password
	}

	m.mu.Lock()
	m.authCalls++
	valid := body.Username == m.validUsername && pw == m.validPassword
	if !valid {
		m.mu.Unlock()
		writeMockJSON(w, http.StatusUnauthorized, map[string]any{
			"Message": "Invalid credentials",
		})
		return
	}
	m.tokenSeq++
	tok := fmt.Sprintf("mock-upstream-token-%03d", m.tokenSeq)
	m.activeTokens[tok] = true
	m.latestIssuedToken = tok
	uid := m.upstreamUserID
	sid := m.serverID
	m.mu.Unlock()

	writeMockJSON(w, http.StatusOK, map[string]any{
		"AccessToken": tok,
		"ServerId":    sid,
		"User": map[string]any{
			"Id":   uid,
			"Name": body.Username,
		},
	})
}

func (m *mockEmbyUpstream) isValidToken(tok string) bool {
	if tok == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.activeTokens[tok]
}

func (m *mockEmbyUpstream) handlePlaybackInfo(w http.ResponseWriter, itemID string) {
	ms, ok := m.buildMediaSourceForItem(itemID)
	if !ok {
		writeMockJSON(w, http.StatusNotFound, map[string]any{"Message": "Playable item not found"})
		return
	}

	m.mu.Lock()
	m.playSessionSeq++
	psID := fmt.Sprintf("up-ps-%04d", m.playSessionSeq)
	m.mu.Unlock()

	writeMockJSON(w, http.StatusOK, map[string]any{
		"PlaySessionId": psID,
		"MediaSources":  []map[string]any{ms},
	})
}

func (m *mockEmbyUpstream) handleVideoStream(w http.ResponseWriter, r *http.Request, itemID string) {
	if _, ok := m.buildMediaSourceForItem(itemID); !ok {
		writeMockJSON(w, http.StatusNotFound, map[string]any{"Message": "Video item not found"})
		return
	}

	m.mu.Lock()
	slow := m.slowStream
	chunkSize := m.slowChunkSize
	interval := m.slowInterval
	hijackMode := m.hijackMode
	m.mu.Unlock()

	if hijackMode == "mid_stream" {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, bufw, err := hj.Hijack(); err == nil {
				_, _ = bufw.WriteString(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: video/x-matroska\r\nContent-Length: %d\r\n\r\n", len(m.videoPayload)))
				_, _ = bufw.Write(m.videoPayload[:16384])
				_ = bufw.Flush()
				_ = conn.Close()
				return
			}
		}
		return
	}

	if slow && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		for off := 0; off < len(m.videoPayload); off += chunkSize {
			if r.Context().Err() != nil {
				m.recordStreamCancel()
				return
			}
			end := off + chunkSize
			if end > len(m.videoPayload) {
				end = len(m.videoPayload)
			}
			if _, err := w.Write(m.videoPayload[off:end]); err != nil {
				m.recordStreamCancel()
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			timer := time.NewTimer(interval)
			select {
			case <-r.Context().Done():
				timer.Stop()
				m.recordStreamCancel()
				return
			case <-timer.C:
			}
		}
		return
	}

	w.Header().Set("Content-Type", "video/x-matroska")
	http.ServeContent(w, r, "video.mkv", m.contentModTime, bytes.NewReader(m.videoPayload))
}

func (m *mockEmbyUpstream) handlePlaybackEvent(w http.ResponseWriter, subPath string, rawBody []byte) {
	payload := map[string]any{}
	if len(bytes.TrimSpace(rawBody)) > 0 {
		_ = json.Unmarshal(rawBody, &payload)
	}

	ev := capturedPlaybackEvent{
		SubPath:       subPath,
		ItemID:        anyString(payload["ItemId"]),
		MediaSourceID: anyString(payload["MediaSourceId"]),
		PlaySessionID: anyString(payload["PlaySessionId"]),
		PositionTicks: anyInt64(payload["PositionTicks"]),
		IsPaused:      anyBool(payload["IsPaused"]),
		Raw:           payload,
	}

	m.mu.Lock()
	m.playbackEvents = append(m.playbackEvents, ev)
	m.mu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

func (m *mockEmbyUpstream) handleSetFavorite(w http.ResponseWriter, itemID string, fav bool) {
	m.mu.Lock()
	m.favorites[itemID] = fav
	played := m.played[itemID]
	m.mu.Unlock()

	writeMockJSON(w, http.StatusOK, map[string]any{
		"IsFavorite":            fav,
		"Played":                played,
		"PlaybackPositionTicks": int64(0),
	})
}

func (m *mockEmbyUpstream) handleSetPlayed(w http.ResponseWriter, itemID string, played bool) {
	m.mu.Lock()
	m.played[itemID] = played
	fav := m.favorites[itemID]
	m.mu.Unlock()

	writeMockJSON(w, http.StatusOK, map[string]any{
		"IsFavorite":            fav,
		"Played":                played,
		"PlaybackPositionTicks": int64(0),
	})
}

func (m *mockEmbyUpstream) buildViews() []map[string]any {
	return []map[string]any{
		{
			"Id":             mockLibMoviesID,
			"Name":           "Movies",
			"ServerId":       m.serverID,
			"Type":           "CollectionFolder",
			"CollectionType": "movies",
			"Path":           "/mnt/secret-nas/movies",
		},
		{
			"Id":             mockLibShowsID,
			"Name":           "TV Shows",
			"ServerId":       m.serverID,
			"Type":           "CollectionFolder",
			"CollectionType": "tvshows",
			"Path":           "/mnt/secret-nas/shows",
		},
	}
}

func (m *mockEmbyUpstream) buildItemByID(itemID string) (map[string]any, bool) {
	m.mu.Lock()
	fav := m.favorites[itemID]
	played := m.played[itemID]
	m.mu.Unlock()

	userData := func(posTicks int64) map[string]any {
		return map[string]any{
			"IsFavorite":            fav,
			"Played":                played,
			"PlaybackPositionTicks": posTicks,
			"PlayCount":             0,
		}
	}

	switch itemID {
	case mockLibMoviesID:
		return m.buildViews()[0], true
	case mockLibShowsID:
		return m.buildViews()[1], true
	case mockMovie1ID:
		ms, _ := m.buildMediaSourceForItem(mockMovie1ID)
		return map[string]any{
			"Id":             mockMovie1ID,
			"Name":           "Andor: A Star Wars Story",
			"OriginalTitle":  "Andor: A Star Wars Story",
			"ServerId":       m.serverID,
			"Type":           "Movie",
			"MediaType":      "Video",
			"ParentId":       mockLibMoviesID,
			"ProductionYear": 2022,
			"RunTimeTicks":   int64(72000000000),
			"Path":           "/mnt/secret-nas/movies/andor.mkv",
			"ProviderIds":    map[string]any{"Tmdb": "100001", "Imdb": "tt9000001"},
			"ImageTags":      map[string]any{"Primary": "img-tag-movie-1"},
			"MediaSources":   []map[string]any{ms},
			"UserData":       userData(0),
		}, true
	case mockMovie2ID:
		ms, _ := m.buildMediaSourceForItem(mockMovie2ID)
		return map[string]any{
			"Id":             mockMovie2ID,
			"Name":           "Blade Runner 2049",
			"OriginalTitle":  "Blade Runner 2049",
			"ServerId":       m.serverID,
			"Type":           "Movie",
			"MediaType":      "Video",
			"ParentId":       mockLibMoviesID,
			"ProductionYear": 2017,
			"RunTimeTicks":   int64(98400000000),
			"Path":           "/mnt/secret-nas/movies/br2049.mkv",
			"ProviderIds":    map[string]any{"Tmdb": "335984", "Imdb": "tt1856101"},
			"ImageTags":      map[string]any{"Primary": "img-tag-movie-2"},
			"MediaSources":   []map[string]any{ms},
			"UserData":       userData(0),
		}, true
	case mockSeriesID:
		return map[string]any{
			"Id":             mockSeriesID,
			"Name":           "Andor",
			"OriginalTitle":  "Andor",
			"ServerId":       m.serverID,
			"Type":           "Series",
			"ParentId":       mockLibShowsID,
			"ProductionYear": 2022,
			"Path":           "/mnt/secret-nas/shows/Andor",
			"ProviderIds":    map[string]any{"Tmdb": "83867", "Tvdb": "391502"},
			"ImageTags":      map[string]any{"Primary": "img-tag-series-andor"},
			"UserData":       userData(0),
		}, true
	case mockSeason1ID:
		return map[string]any{
			"Id":          mockSeason1ID,
			"Name":        "Season 1",
			"ServerId":    m.serverID,
			"Type":        "Season",
			"ParentId":    mockSeriesID,
			"SeriesId":    mockSeriesID,
			"SeriesName":  "Andor",
			"IndexNumber": 1,
			"Path":        "/mnt/secret-nas/shows/Andor/Season 01",
			"UserData":    userData(0),
		}, true
	case mockEpisode1ID:
		ms, _ := m.buildMediaSourceForItem(mockEpisode1ID)
		return map[string]any{
			"Id":                mockEpisode1ID,
			"Name":              "Kassa",
			"ServerId":          m.serverID,
			"Type":              "Episode",
			"MediaType":         "Video",
			"ParentId":          mockSeason1ID,
			"SeriesId":          mockSeriesID,
			"SeriesName":        "Andor",
			"SeasonId":          mockSeason1ID,
			"SeasonName":        "Season 1",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"RunTimeTicks":      int64(25200000000),
			"Path":              "/mnt/secret-nas/shows/Andor/Season 01/S01E01.mkv",
			"MediaSources":      []map[string]any{ms},
			"UserData":          userData(12000000000),
		}, true
	case mockEpisode2ID:
		ms, _ := m.buildMediaSourceForItem(mockEpisode2ID)
		return map[string]any{
			"Id":                mockEpisode2ID,
			"Name":              "That Would Be Me",
			"ServerId":          m.serverID,
			"Type":              "Episode",
			"MediaType":         "Video",
			"ParentId":          mockSeason1ID,
			"SeriesId":          mockSeriesID,
			"SeriesName":        "Andor",
			"SeasonId":          mockSeason1ID,
			"SeasonName":        "Season 1",
			"ParentIndexNumber": 1,
			"IndexNumber":       2,
			"RunTimeTicks":      int64(22800000000),
			"Path":              "/mnt/secret-nas/shows/Andor/Season 01/S01E02.mkv",
			"MediaSources":      []map[string]any{ms},
			"UserData":          userData(0),
		}, true
	default:
		return nil, false
	}
}

func (m *mockEmbyUpstream) buildMediaSourceForItem(itemID string) (map[string]any, bool) {
	var msID, title, secretPath string
	var runtimeTicks int64

	switch itemID {
	case mockMovie1ID:
		msID = mockMovie1MSID
		title = "Andor.2022.1080p.mkv"
		secretPath = "/mnt/secret-nas/movies/andor.mkv"
		runtimeTicks = 72000000000
	case mockMovie2ID:
		msID = mockMovie2MSID
		title = "BladeRunner2049.2017.1080p.mkv"
		secretPath = "/mnt/secret-nas/movies/br2049.mkv"
		runtimeTicks = 98400000000
	case mockEpisode1ID:
		msID = mockEpisode1MSID
		title = "Andor.S01E01.mkv"
		secretPath = "/mnt/secret-nas/shows/Andor/Season 01/S01E01.mkv"
		runtimeTicks = 25200000000
	case mockEpisode2ID:
		msID = mockEpisode2MSID
		title = "Andor.S01E02.mkv"
		secretPath = "/mnt/secret-nas/shows/Andor/Season 01/S01E02.mkv"
		runtimeTicks = 22800000000
	default:
		return nil, false
	}

	return map[string]any{
		"Id":                   msID,
		"Name":                 title,
		"Container":            "mkv",
		"Protocol":             "File",
		"Path":                 secretPath,
		"Bitrate":              int64(8000000),
		"Size":                 int64(len(m.videoPayload)),
		"RunTimeTicks":         runtimeTicks,
		"SupportsDirectPlay":   true,
		"SupportsDirectStream": true,
		"SupportsTranscoding":  true,
		"DirectStreamUrl":      fmt.Sprintf("%s/emby/Videos/%s/stream.mkv?Static=true&MediaSourceId=%s&api_key=UPSTREAM_LEAK_TOKEN", m.URL, itemID, msID),
		"TranscodingUrl":       fmt.Sprintf("%s/emby/Videos/%s/master.m3u8?api_key=UPSTREAM_LEAK_TOKEN", m.URL, itemID),
		"OpenToken":            "upstream-secret-open-token",
		"MediaStreams": []map[string]any{
			{
				"Index":      0,
				"Type":       "Video",
				"Codec":      "h264",
				"Width":      1920,
				"Height":     1080,
				"VideoRange": "SDR",
			},
			{
				"Index":    1,
				"Type":     "Audio",
				"Codec":    "aac",
				"Language": "eng",
			},
			{
				"Index":       2,
				"Type":        "Subtitle",
				"Codec":       "srt",
				"Language":    "eng",
				"IsExternal":  true,
				"Path":        secretPath + ".en.srt",
				"DeliveryUrl": fmt.Sprintf("/Videos/%s/%s/Subtitles/2/Stream.srt?api_key=UPSTREAM_LEAK_TOKEN", itemID, msID),
			},
		},
	}, true
}

func (m *mockEmbyUpstream) queryItems(q url.Values) []map[string]any {
	parentID := queryCI(q, "ParentId")
	recursive := strings.EqualFold(queryCI(q, "Recursive"), "true")
	includeTypesRaw := queryCI(q, "IncludeItemTypes")
	idsRaw := queryCI(q, "Ids")
	limit := 0
	if rawLimit := queryCI(q, "Limit"); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			limit = n
		}
	}

	var allIDs []string
	if idsRaw != "" {
		for _, id := range strings.Split(idsRaw, ",") {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				allIDs = append(allIDs, trimmed)
			}
		}
	} else {
		switch parentID {
		case mockLibMoviesID:
			allIDs = []string{mockMovie1ID, mockMovie2ID}
		case mockLibShowsID:
			if recursive {
				allIDs = []string{mockSeriesID, mockSeason1ID, mockEpisode1ID, mockEpisode2ID}
			} else {
				allIDs = []string{mockSeriesID}
			}
		case mockSeriesID:
			if recursive {
				allIDs = []string{mockSeason1ID, mockEpisode1ID, mockEpisode2ID}
			} else {
				allIDs = []string{mockSeason1ID}
			}
		case mockSeason1ID:
			allIDs = []string{mockEpisode1ID, mockEpisode2ID}
		default:
			allIDs = []string{mockMovie1ID, mockMovie2ID, mockSeriesID, mockSeason1ID, mockEpisode1ID, mockEpisode2ID}
		}
	}

	allowedTypes := map[string]bool{}
	if includeTypesRaw != "" {
		for _, t := range strings.Split(includeTypesRaw, ",") {
			if cleaned := strings.ToLower(strings.TrimSpace(t)); cleaned != "" {
				allowedTypes[cleaned] = true
			}
		}
	}

	out := make([]map[string]any, 0, len(allIDs))
	for _, id := range allIDs {
		item, ok := m.buildItemByID(id)
		if !ok {
			continue
		}
		if len(allowedTypes) > 0 {
			if !allowedTypes[strings.ToLower(anyString(item["Type"]))] {
				continue
			}
		}
		out = append(out, item)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (m *mockEmbyUpstream) buildLatestItems(q url.Values) []map[string]any {
	parentID := queryCI(q, "ParentId")
	var ids []string
	switch parentID {
	case mockLibMoviesID:
		ids = []string{mockMovie1ID, mockMovie2ID}
	case mockLibShowsID:
		ids = []string{mockEpisode2ID, mockEpisode1ID}
	default:
		ids = []string{mockMovie1ID, mockEpisode2ID, mockMovie2ID}
	}
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if item, ok := m.buildItemByID(id); ok {
			out = append(out, item)
		}
	}
	return out
}

func (m *mockEmbyUpstream) buildResumeItems() []map[string]any {
	ep1, _ := m.buildItemByID(mockEpisode1ID)
	return []map[string]any{ep1}
}

func (m *mockEmbyUpstream) searchHints(term string) []map[string]any {
	needle := strings.ToLower(strings.TrimSpace(term))
	candidateIDs := []string{mockMovie1ID, mockMovie2ID, mockSeriesID, mockEpisode1ID, mockEpisode2ID}
	hints := make([]map[string]any, 0)
	for _, id := range candidateIDs {
		item, ok := m.buildItemByID(id)
		if !ok {
			continue
		}
		name := anyString(item["Name"])
		seriesName := anyString(item["SeriesName"])
		if needle != "" &&
			!strings.Contains(strings.ToLower(name), needle) &&
			!strings.Contains(strings.ToLower(seriesName), needle) {
			continue
		}
		hint := map[string]any{
			"ItemId":         id,
			"Id":             id,
			"Name":           name,
			"Type":           item["Type"],
			"ProductionYear": item["ProductionYear"],
			"RunTimeTicks":   item["RunTimeTicks"],
		}
		if sid := anyString(item["SeriesId"]); sid != "" {
			hint["SeriesId"] = sid
			hint["Series"] = seriesName
		}
		hints = append(hints, hint)
	}
	return hints
}

func generateDeterministicVideo(size int) []byte {
	buf := make([]byte, size)
	for i := 0; i < size; i++ {
		buf[i] = byte((i*31 + (i>>8)*17 + (i>>16)*13 + 0x5a) & 0xff)
	}
	return buf
}

// minimalValidPNG returns a valid 1x1 transparent PNG image.
func minimalValidPNG() []byte {
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
}

func normalizeMockPath(p string) string {
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, "/emby/") {
		return p[len("/emby"):]
	}
	if lower == "/emby" {
		return "/"
	}
	return p
}

func splitNonEmpty(p string) []string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func extractMockToken(r *http.Request) string {
	if tok := strings.TrimSpace(r.Header.Get("X-Emby-Token")); tok != "" {
		return tok
	}
	if tok := strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token")); tok != "" {
		return tok
	}
	if auth := r.Header.Get("X-Emby-Authorization"); auth != "" {
		if tok := extractHeaderKV(auth, "Token"); tok != "" {
			return tok
		}
	}
	for _, key := range []string{"api_key", "X-Emby-Token"} {
		if tok := strings.TrimSpace(r.URL.Query().Get(key)); tok != "" {
			return tok
		}
	}
	return ""
}

func extractMockDeviceID(authHdr string) string {
	return extractHeaderKV(authHdr, "DeviceId")
}

func extractHeaderKV(hdr, key string) string {
	needle := strings.ToLower(key) + "="
	lower := strings.ToLower(hdr)
	idx := strings.Index(lower, needle)
	if idx < 0 {
		return ""
	}
	rest := hdr[idx+len(needle):]
	if strings.HasPrefix(rest, `"`) {
		rest = rest[1:]
		if end := strings.IndexByte(rest, '"'); end >= 0 {
			return rest[:end]
		}
		return rest
	}
	if end := strings.IndexByte(rest, ','); end >= 0 {
		return strings.TrimSpace(rest[:end])
	}
	return strings.TrimSpace(rest)
}

func queryCI(q url.Values, key string) string {
	for k, vals := range q {
		if strings.EqualFold(k, key) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

func cloneURLValues(q url.Values) url.Values {
	out := make(url.Values, len(q))
	for k, vals := range q {
		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}
	return out
}

func writeMockJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func anyString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func anyInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
	}
	return 0
}

func anyBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

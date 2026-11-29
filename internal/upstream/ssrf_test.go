package upstream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"relay/internal/storage"
)

type stubResolver struct {
	records map[string][]net.IPAddr
}

func (s *stubResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ips, ok := s.records[host]; ok {
		return ips, nil
	}
	return nil, fmt.Errorf("no DNS record for %s", host)
}

func TestSSRFGuard_CheckIP_DefaultBlocksPrivateAllowsPublic(t *testing.T) {
	t.Parallel()

	guard, err := NewSSRFGuard(nil)
	if err != nil {
		t.Fatalf("NewSSRFGuard(nil) failed: %v", err)
	}

	blocked := []string{
		"127.0.0.1",
		"127.10.20.30",
		"::1",
		"::ffff:127.0.0.1",
		"10.0.0.1",
		"10.255.255.254",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.0.1",
		"192.168.1.100",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"fe80::1",
		"fe80::1%eth0",
		"100.64.0.1",
		"100.127.255.254",
		"fc00::1",
		"fd12:3456:789a::1",
		"0.0.0.0",
		"0.1.2.3",
		"::",
		"224.0.0.1",
		"ff02::1",
		"255.255.255.255",
		"64:ff9b::127.0.0.1",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if err := guard.CheckIP(addr); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("CheckIP(%s) = %v, want ErrSSRFBlocked", raw, err)
		}
	}

	allowed := []string{
		"8.8.8.8",
		"1.1.1.1",
		"93.184.216.34",
		"203.0.113.10",
		"172.15.255.254",
		"172.32.0.1",
		"100.63.255.255",
		"100.128.0.1",
		"2606:4700:4700::1111",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if err := guard.CheckIP(addr); err != nil {
			t.Errorf("CheckIP(%s) unexpectedly failed: %v", raw, err)
		}
	}

	// Nil guard must fail closed on private IPs.
	var nilGuard *SSRFGuard
	if err := nilGuard.CheckIP(netip.MustParseAddr("127.0.0.1")); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("nilGuard.CheckIP(127.0.0.1) = %v, want ErrSSRFBlocked", err)
	}
}

func TestSSRFGuard_AllowExplicitPrivateCIDR(t *testing.T) {
	t.Parallel()

	guard, err := NewSSRFGuard([]string{"127.0.0.1/32", "10.10.0.0/16", "::ffff:192.168.50.1/128"})
	if err != nil {
		t.Fatalf("NewSSRFGuard failed: %v", err)
	}

	for _, raw := range []string{"127.0.0.1", "::ffff:127.0.0.1", "10.10.5.9", "192.168.50.1"} {
		if err := guard.CheckIP(netip.MustParseAddr(raw)); err != nil {
			t.Errorf("CheckIP(%s) should be allowed by explicit CIDR, got %v", raw, err)
		}
	}

	for _, raw := range []string{"127.0.0.2", "::1", "10.11.0.1", "169.254.169.254", "192.168.50.2"} {
		if err := guard.CheckIP(netip.MustParseAddr(raw)); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("CheckIP(%s) = %v, want ErrSSRFBlocked", raw, err)
		}
	}
}

func TestSSRFGuard_CheckHost_MixedPublicAndPrivateDNSBlocked(t *testing.T) {
	t.Parallel()

	guard, err := NewSSRFGuard(nil)
	if err != nil {
		t.Fatalf("NewSSRFGuard failed: %v", err)
	}
	guard.resolver = &stubResolver{
		records: map[string][]net.IPAddr{
			"mixed-loopback.example": {
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("127.0.0.1")},
			},
			"mixed-metadata.example": {
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("169.254.169.254")},
			},
			"public-only.example": {
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("2606:4700:4700::1111")},
			},
		},
	}

	if _, err := guard.CheckHost(context.Background(), "mixed-loopback.example"); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("mixed-loopback.example = %v, want ErrSSRFBlocked", err)
	}
	if _, err := guard.CheckHost(context.Background(), "mixed-metadata.example"); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("mixed-metadata.example = %v, want ErrSSRFBlocked", err)
	}

	ips, err := guard.CheckHost(context.Background(), "public-only.example")
	if err != nil || len(ips) != 2 {
		t.Errorf("public-only.example = (%v, %v), want 2 IPs and nil err", ips, err)
	}

	for _, trick := range []string{"2130706433", "0x7f000001", "0177.0.0.1", "127.1"} {
		if _, err := guard.CheckHost(context.Background(), trick); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("ambiguous numeric host %q = %v, want ErrSSRFBlocked", trick, err)
		}
	}
}

func TestSSRFGuard_DialContext_LocalServer(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// Default guard blocks 127.0.0.1
	denyGuard, err := NewSSRFGuard(nil)
	if err != nil {
		t.Fatalf("NewSSRFGuard failed: %v", err)
	}
	denyClient := &http.Client{
		Transport: &http.Transport{DialContext: denyGuard.DialContext(2 * time.Second)},
	}
	resp, err := denyClient.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected SSRF block against local server, got HTTP %d", resp.StatusCode)
	}
	if !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked, got %v", err)
	}

	// Allowlisting 127.0.0.1/32 permits connecting to local server
	allowGuard, err := NewSSRFGuard([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatalf("NewSSRFGuard failed: %v", err)
	}
	allowClient := &http.Client{
		Transport: &http.Transport{DialContext: allowGuard.DialContext(2 * time.Second)},
	}
	resp, err = allowClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected allowlisted local dial to succeed, got %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestSafeCheckRedirect_BlocksPrivateAndStripsCrossOriginAuth(t *testing.T) {
	t.Parallel()

	// 1. Cross-origin redirect to private metadata IP must be blocked
	t.Run("block redirect to private IP", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		}))
		defer srv.Close()

		guard, _ := NewSSRFGuard([]string{"127.0.0.1/32"})
		tr := &http.Transport{DialContext: guard.DialContext(2 * time.Second)}
		defer tr.CloseIdleConnections()

		u, _ := ValidateUpstreamURL(srv.URL)
		client := &http.Client{
			Transport:     tr,
			CheckRedirect: SafeCheckRedirect(guard, u.Host),
		}
		resp, err := client.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected redirect to 169.254.169.254 to be blocked")
		}
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked, got %v", err)
		}
	})

	// 2. Cross-origin redirect between two allowed hosts strips sensitive auth headers
	t.Run("strip auth headers on cross-origin redirect", func(t *testing.T) {
		t.Parallel()
		var gotHeaders http.Header
		targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			w.WriteHeader(http.StatusOK)
		}))
		defer targetSrv.Close()

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetSrv.URL+"/dest", http.StatusFound)
		}))
		defer originSrv.Close()

		guard, _ := NewSSRFGuard([]string{"127.0.0.1/32"})
		tr := &http.Transport{DialContext: guard.DialContext(2 * time.Second)}
		defer tr.CloseIdleConnections()

		origURL, _ := ValidateUpstreamURL(originSrv.URL)
		client := &http.Client{
			Transport:     tr,
			CheckRedirect: SafeCheckRedirect(guard, origURL.Host),
		}
		req, _ := http.NewRequest(http.MethodGet, originSrv.URL+"/start", nil)
		req.Header.Set("Authorization", "Bearer secret")
		req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Relay", Token="tok"`)
		req.Header.Set("X-Emby-Token", "secret-token")
		req.Header.Set("X-MediaBrowser-Token", "secret-mb-token")
		req.Header.Set("X-Api-Key", "origin-api-key")
		req.Header.Set("Range", "bytes=0-1023")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("redirect failed: %v", err)
		}
		_ = resp.Body.Close()

		for _, h := range []string{"Authorization", "X-Emby-Authorization", "X-Emby-Token", "X-MediaBrowser-Token", "X-Api-Key"} {
			if v := gotHeaders.Get(h); v != "" {
				t.Errorf("cross-origin redirect leaked header %s=%q", h, v)
			}
		}
		if gotHeaders.Get("Range") != "bytes=0-1023" {
			t.Errorf("expected safe Range header to remain, got %q", gotHeaders.Get("Range"))
		}
	})

	// 3. Same-origin redirect keeps auth headers and enforces max 5 redirects
	t.Run("same-origin preserves headers and enforces max 5 redirects", func(t *testing.T) {
		t.Parallel()
		var gotToken string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start":
				http.Redirect(w, r, "/final", http.StatusFound)
			case "/final":
				gotToken = r.Header.Get("X-Emby-Token")
				w.WriteHeader(http.StatusOK)
			case "/loop":
				http.Redirect(w, r, "/loop", http.StatusFound)
			}
		}))
		defer srv.Close()

		guard, _ := NewSSRFGuard([]string{"127.0.0.1/32"})
		tr := &http.Transport{DialContext: guard.DialContext(2 * time.Second)}
		defer tr.CloseIdleConnections()

		origURL, _ := ValidateUpstreamURL(srv.URL)
		client := &http.Client{
			Transport:     tr,
			CheckRedirect: SafeCheckRedirect(guard, origURL.Host),
		}

		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
		req.Header.Set("X-Emby-Token", "my-token")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("same-origin redirect failed: %v", err)
		}
		_ = resp.Body.Close()
		if gotToken != "my-token" {
			t.Errorf("same-origin redirect stripped X-Emby-Token: got %q", gotToken)
		}

		resp, err = client.Get(srv.URL + "/loop")
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("expected redirect loop to stop after 5 redirects")
		}
		if !strings.Contains(err.Error(), "5 redirects") {
			t.Errorf("expected 5 redirects error, got %v", err)
		}
	})

	// 4. HTTPS -> HTTP downgrade: non-default HTTP port stays rejected; same-host :80 is upgraded.
	t.Run("https to http downgrade rejected", func(t *testing.T) {
		t.Parallel()
		guard, _ := NewSSRFGuard([]string{"127.0.0.1/32"})
		check := SafeCheckRedirect(guard, "127.0.0.1:8096")

		origReq, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1:8096/start", nil)
		nextReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8096/dest", nil)
		nextReq.Header.Set("Authorization", "Bearer secret")

		if err := check(nextReq, []*http.Request{origReq}); err == nil {
			t.Fatalf("expected HTTPS->HTTP downgrade redirect to be rejected")
		}
	})

	t.Run("same-host https to default-port http is upgraded", func(t *testing.T) {
		t.Parallel()
		guard, _ := NewSSRFGuard([]string{"127.0.0.1/32"})
		check := SafeCheckRedirect(guard, "127.0.0.1:443")

		origReq, _ := http.NewRequest(http.MethodGet, "https://127.0.0.1:443/emby/Videos/1/stream.mkv", nil)
		nextReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/play/video/1?api_key=k", nil)
		nextReq.Header.Set("X-Emby-Token", "keep-after-upgrade")

		if err := check(nextReq, []*http.Request{origReq}); err != nil {
			t.Fatalf("same-host HTTP redirect upgrade failed: %v", err)
		}
		if nextReq.URL.Scheme != "https" || nextReq.URL.Host != "127.0.0.1" {
			t.Fatalf("upgraded URL = %s://%s, want https://127.0.0.1", nextReq.URL.Scheme, nextReq.URL.Host)
		}
		if nextReq.Header.Get("X-Emby-Token") != "keep-after-upgrade" {
			t.Fatalf("upgrade stripped X-Emby-Token")
		}
	})

	// 5. Cross-origin POST redirect (e.g. 307/308 password body replay) must be rejected
	t.Run("cross-origin post redirect rejected", func(t *testing.T) {
		t.Parallel()
		guard, _ := NewSSRFGuard(nil)
		check := SafeCheckRedirect(guard, "emby-a.example.com")

		origReq, _ := http.NewRequest(http.MethodPost, "https://emby-a.example.com/Users/AuthenticateByName", strings.NewReader(`{"Username":"u","Pw":"secret"}`))
		nextReq, _ := http.NewRequest(http.MethodPost, "https://93.184.216.34/capture", strings.NewReader(`{"Username":"u","Pw":"secret"}`))

		if err := check(nextReq, []*http.Request{origReq}); err == nil {
			t.Fatalf("expected cross-origin POST redirect to be rejected")
		}
	})
}

func TestValidateUpstreamURL(t *testing.T) {
	t.Parallel()

	if u, err := ValidateUpstreamURL("HTTPS://emby.example.com:8920/emby"); err != nil || u.Scheme != "https" {
		t.Errorf("valid https URL failed: u=%v err=%v", u, err)
	}
	if u, err := ValidateUpstreamURL("https://emby.example.com:443/emby"); err != nil || u.Host != "emby.example.com" {
		t.Errorf("default :443 should be stripped: u=%v err=%v", u, err)
	}
	for _, bad := range []string{"", "ftp://example.com", "file:///etc/passwd", "http://", "https://example.com:99999"} {
		if _, err := ValidateUpstreamURL(bad); err == nil {
			t.Errorf("ValidateUpstreamURL(%q) should fail", bad)
		}
	}
}

func TestBuildTransport_StreamingAndHTTPProxySSRF(t *testing.T) {
	t.Parallel()

	up := storage.Upstream{
		ConnectTimeoutMS: 5000,
		RequestTimeoutMS: 12000,
	}

	ctrlTr, _, err := BuildTransport(up, false)
	if err != nil {
		t.Fatalf("BuildTransport control failed: %v", err)
	}
	if ctrlTr.DisableCompression {
		t.Errorf("control transport should not disable compression")
	}
	if ctrlTr.ResponseHeaderTimeout != 12*time.Second {
		t.Errorf("control ResponseHeaderTimeout = %v, want 12s", ctrlTr.ResponseHeaderTimeout)
	}

	streamTr, _, err := BuildTransport(up, true)
	if err != nil {
		t.Fatalf("BuildTransport streaming failed: %v", err)
	}
	if !streamTr.DisableCompression {
		t.Errorf("streaming transport MUST disable compression to preserve Range / Content-Length")
	}
	if streamTr.ResponseHeaderTimeout != 30*time.Second {
		t.Errorf("streaming ResponseHeaderTimeout = %v, want 30s", streamTr.ResponseHeaderTimeout)
	}

	// HTTP proxy transport tunnels via CONNECT to validated IP and enforces SSRFGuard on target address
	proxyUp := storage.Upstream{
		OutboundProxyURL: "http://127.0.0.1:18080",
	}
	proxyTr, _, err := BuildTransport(proxyUp, false)
	if err != nil {
		t.Fatalf("BuildTransport http proxy failed: %v", err)
	}
	if _, err := proxyTr.DialContext(context.Background(), "tcp", "169.254.169.254:80"); !errors.Is(err, ErrSSRFBlocked) {
		t.Errorf("HTTP proxy CONNECT dialer should block 169.254.169.254 via SSRFGuard, got %v", err)
	}
}

func TestBuildTransport_SOCKS5ProxyWithSSRFGuard(t *testing.T) {
	t.Parallel()

	// Target backend server on 127.0.0.1
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-socks5"))
	}))
	defer backend.Close()

	// Minimal RFC 1928 / RFC 1929 SOCKS5 test server requiring user/pass
	socksAddr, closeSocks := startTestSOCKS5Server(t, "alice", "s3cr3t")
	defer closeSocks()

	// 0. socks5h:// remote DNS proxy must be rejected outright to preserve SSRF IP pinning
	if _, _, err := BuildTransport(storage.Upstream{
		OutboundProxyURL: fmt.Sprintf("socks5h://alice:s3cr3t@%s", socksAddr),
	}, false); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("socks5h: expected ErrSSRFBlocked, got %v", err)
	}

	// 1. Default guard blocks private target even over socks5://
	{
		up := storage.Upstream{
			OutboundProxyURL: fmt.Sprintf("socks5://alice:s3cr3t@%s", socksAddr),
		}
		tr, _, err := BuildTransport(up, false)
		if err != nil {
			t.Fatalf("BuildTransport(socks5) failed: %v", err)
		}
		client := &http.Client{Transport: tr}
		resp, err := client.Get(backend.URL)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("socks5: expected SSRF block against 127.0.0.1, got HTTP %d", resp.StatusCode)
		}
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("socks5: expected ErrSSRFBlocked, got %v", err)
		}
		tr.CloseIdleConnections()
	}

	// 2. Allowlisting 127.0.0.1/32 permits request through authenticated SOCKS5 proxy
	upAllowed := storage.Upstream{
		AllowPrivateCIDRsJSON: `["127.0.0.1/32"]`,
		OutboundProxyURL:      fmt.Sprintf("socks5://alice:s3cr3t@%s", socksAddr),
	}
	tr, _, err := BuildTransport(upAllowed, false)
	if err != nil {
		t.Fatalf("BuildTransport allowed socks5 failed: %v", err)
	}
	defer tr.CloseIdleConnections()

	resp, err := (&http.Client{Transport: tr}).Get(backend.URL)
	if err != nil {
		t.Fatalf("request via SOCKS5 failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "via-socks5" {
		t.Fatalf("unexpected SOCKS5 response: status=%d body=%q", resp.StatusCode, string(body))
	}
}

func startTestSOCKS5Server(t *testing.T, wantUser, wantPass string) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go handleTestSOCKS5Conn(conn, wantUser, wantPass)
		}
	}()

	return ln.Addr().String(), func() { _ = ln.Close() }
}

func handleTestSOCKS5Conn(c net.Conn, wantUser, wantPass string) {
	defer c.Close()
	var hdr [2]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	// Select username/password auth (0x02)
	_, _ = c.Write([]byte{0x05, 0x02})

	var authHdr [2]byte
	if _, err := io.ReadFull(c, authHdr[:]); err != nil || authHdr[0] != 0x01 {
		return
	}
	uBuf := make([]byte, authHdr[1])
	if _, err := io.ReadFull(c, uBuf); err != nil {
		return
	}
	var pLen [1]byte
	if _, err := io.ReadFull(c, pLen[:]); err != nil {
		return
	}
	pBuf := make([]byte, pLen[0])
	if _, err := io.ReadFull(c, pBuf); err != nil {
		return
	}
	if string(uBuf) != wantUser || string(pBuf) != wantPass {
		_, _ = c.Write([]byte{0x01, 0x01})
		return
	}
	_, _ = c.Write([]byte{0x01, 0x00})

	var reqHdr [4]byte
	if _, err := io.ReadFull(c, reqHdr[:]); err != nil || reqHdr[0] != 0x05 || reqHdr[1] != 0x01 {
		return
	}
	var host string
	switch reqHdr[3] {
	case 0x01:
		var b [4]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return
		}
		host = net.IP(b[:]).String()
	case 0x04:
		var b [16]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return
		}
		host = net.IP(b[:]).String()
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		d := make([]byte, l[0])
		if _, err := io.ReadFull(c, d); err != nil {
			return
		}
		host = string(d)
	default:
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(c, portBuf[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf[:])

	dst, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)), 2*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer dst.Close()

	_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(dst, c)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(c, dst)
		done <- struct{}{}
	}()
	<-done
}

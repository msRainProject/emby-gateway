package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"relay/internal/clientip"
	"relay/internal/storage"
)

// ErrSSRFBlocked is returned whenever an upstream target or redirect resolves to a restricted address.
var ErrSSRFBlocked = errors.New("upstream address blocked by SSRF guard")

type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

var blockedPrefixes = mustParsePrefixes([]string{
	"0.0.0.0/8",      // "This network" (RFC 1122)
	"10.0.0.0/8",     // RFC 1918 private
	"100.64.0.0/10",  // CGNAT / Shared Address Space (RFC 6598)
	"127.0.0.0/8",    // IPv4 loopback
	"169.254.0.0/16", // Link-local & cloud metadata (AWS/GCP/Azure/etc.)
	"172.16.0.0/12",  // RFC 1918 private
	"192.168.0.0/16", // RFC 1918 private
	"224.0.0.0/4",    // IPv4 multicast
	"240.0.0.0/4",    // Reserved & broadcast (255.255.255.255)
	"::/128",         // IPv6 unspecified
	"::1/128",        // IPv6 loopback
	"64:ff9b::/96",   // NAT64 well-known prefix (RFC 6052)
	"64:ff9b:1::/48", // NAT64 local-use prefix (RFC 8215)
	"100::/64",       // Discard-only (RFC 6666)
	"fc00::/7",       // IPv6 unique local (ULA)
	"fe80::/10",      // IPv6 link-local
	"fec0::/10",      // Deprecated IPv6 site-local
	"ff00::/8",       // IPv6 multicast
})

func mustParsePrefixes(raw []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			panic(fmt.Sprintf("invalid built-in SSRF prefix %q: %v", s, err))
		}
		out = append(out, p.Masked())
	}
	return out
}

// SSRFGuard validates outbound target IPs and provides a DNS-rebinding-safe DialContext.
type SSRFGuard struct {
	allowedPrefixes []netip.Prefix
	resolver        ipResolver
}

// NewSSRFGuard constructs an SSRFGuard that blocks all private/loopback/link-local/metadata/CGNAT/reserved
// IP ranges unless explicitly allowlisted in allowedPrivateCIDRs.
func NewSSRFGuard(allowedPrivateCIDRs []string) (*SSRFGuard, error) {
	parsed, err := clientip.ParseCIDRs(allowedPrivateCIDRs)
	if err != nil {
		return nil, fmt.Errorf("invalid allow_private_cidrs: %w", err)
	}
	normalized := make([]netip.Prefix, 0, len(parsed))
	for _, p := range parsed {
		// Normalize IPv4-mapped IPv6 prefixes (e.g. ::ffff:127.0.0.1/128 -> 127.0.0.1/32).
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96).Masked()
		}
		normalized = append(normalized, p)
	}
	return &SSRFGuard{
		allowedPrefixes: normalized,
		resolver:        net.DefaultResolver,
	}, nil
}

// CheckIP verifies whether ip is permitted by the SSRF guard.
// Public unicast IPs are allowed; restricted ranges are blocked unless explicitly in allowedPrefixes.
func (g *SSRFGuard) CheckIP(ip netip.Addr) error {
	if !ip.IsValid() {
		return fmt.Errorf("%w: invalid IP address", ErrSSRFBlocked)
	}
	canonical := ip.WithZone("").Unmap()

	if !isBlockedIP(canonical) {
		return nil
	}
	if g != nil {
		for _, p := range g.allowedPrefixes {
			if p.Contains(canonical) {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: %s", ErrSSRFBlocked, canonical.String())
}

func isBlockedIP(ip netip.Addr) bool {
	if ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// CheckHost resolves host (or parses an IP literal) and verifies EVERY resulting IP with CheckIP.
// If any resolved IP is blocked, the entire lookup is rejected with ErrSSRFBlocked.
func (g *SSRFGuard) CheckHost(ctx context.Context, host string) ([]netip.Addr, error) {
	clean := strings.TrimSpace(host)
	if strings.HasPrefix(clean, "[") && strings.HasSuffix(clean, "]") {
		clean = clean[1 : len(clean)-1]
	}
	if clean == "" {
		return nil, fmt.Errorf("%w: empty host", ErrSSRFBlocked)
	}

	// Fast path for IP literals.
	if addr, err := netip.ParseAddr(clean); err == nil {
		if err := g.CheckIP(addr); err != nil {
			return nil, err
		}
		unmapped := addr.Unmap()
		if addr.Zone() != "" && unmapped.Is6() {
			unmapped = unmapped.WithZone(addr.Zone())
		}
		return []netip.Addr{unmapped}, nil
	}

	// Reject non-canonical numeric/octal/hex IP representations that resolvers may treat as private IPs.
	if isAmbiguousNumericHost(clean) {
		return nil, fmt.Errorf("%w: ambiguous numeric host %q", ErrSSRFBlocked, clean)
	}

	res := ipResolver(net.DefaultResolver)
	if g != nil && g.resolver != nil {
		res = g.resolver
	}
	ipAddrs, err := res.LookupIPAddr(ctx, clean)
	if err != nil {
		return nil, err
	}
	if len(ipAddrs) == 0 {
		return nil, fmt.Errorf("no IP addresses resolved for host %q", clean)
	}

	validated := make([]netip.Addr, 0, len(ipAddrs))
	for _, ipAddr := range ipAddrs {
		addr, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok {
			return nil, fmt.Errorf("%w: invalid resolved IP for %q", ErrSSRFBlocked, clean)
		}
		if ipAddr.Zone != "" && addr.Is6() && !addr.Is4In6() {
			addr = addr.WithZone(ipAddr.Zone)
		}
		if err := g.CheckIP(addr); err != nil {
			return nil, err
		}
		unmapped := addr.Unmap()
		if ipAddr.Zone != "" && unmapped.Is6() {
			unmapped = unmapped.WithZone(ipAddr.Zone)
		}
		validated = append(validated, unmapped)
	}
	return validated, nil
}

// DialContext returns a net.Dialer-compatible function that resolves DNS via net.DefaultResolver,
// validates every resolved IP through SSRFGuard, and dials the validated IP directly to prevent DNS rebinding.
func (g *SSRFGuard) DialContext(connectTimeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if connectTimeout <= 0 {
		connectTimeout = 10 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   connectTimeout,
		KeepAlive: 30 * time.Second,
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		validatedIPs, err := g.CheckHost(ctx, host)
		if err != nil {
			return nil, err
		}

		var lastErr error
		for _, ip := range validatedIPs {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("failed to dial %s", addr)
	}
}

// ValidateUpstreamURL checks that rawURL uses http or https and has a non-empty valid host.
func ValidateUpstreamURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, errors.New("upstream URL is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid upstream URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported upstream URL scheme %q (must be http or https)", u.Scheme)
	}
	u.Scheme = scheme
	if strings.TrimSpace(u.Hostname()) == "" {
		return nil, errors.New("upstream URL missing host")
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("invalid upstream URL port %q", portStr)
		}
	}
	u.Host = hostWithoutDefaultPort(u)
	return u, nil
}

// BuildTransport constructs an SSRF-protected *http.Transport for an upstream server.
// When streaming is true, compression is disabled to preserve byte ranges / Content-Length,
// and ResponseHeaderTimeout is 30s without capping total stream body duration.
func BuildTransport(up storage.Upstream, streaming bool) (*http.Transport, *SSRFGuard, error) {
	var allowCIDRs []string
	rawCIDRs := strings.TrimSpace(up.AllowPrivateCIDRsJSON)
	if rawCIDRs != "" && rawCIDRs != "null" {
		if err := json.Unmarshal([]byte(rawCIDRs), &allowCIDRs); err != nil {
			return nil, nil, fmt.Errorf("invalid allow_private_cidrs_json: %w", err)
		}
	}

	guard, err := NewSSRFGuard(allowCIDRs)
	if err != nil {
		return nil, nil, err
	}

	connectTimeout := time.Duration(up.ConnectTimeoutMS) * time.Millisecond
	if connectTimeout <= 0 {
		connectTimeout = 10 * time.Second
	}
	requestTimeout := time.Duration(up.RequestTimeoutMS) * time.Millisecond
	if requestTimeout <= 0 {
		requestTimeout = 30 * time.Second
	}

	respHeaderTimeout := requestTimeout
	if streaming {
		respHeaderTimeout = 30 * time.Second
	}

	tr := &http.Transport{
		DialContext:           guard.DialContext(connectTimeout),
		TLSHandshakeTimeout:   connectTimeout,
		ResponseHeaderTimeout: respHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		ForceAttemptHTTP2:     true,
		DisableCompression:    streaming,
	}

	rawProxy := strings.TrimSpace(up.OutboundProxyURL)
	if rawProxy != "" {
		proxyURL, err := url.Parse(rawProxy)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid outbound_proxy_url: %w", err)
		}
		if strings.TrimSpace(proxyURL.Hostname()) == "" {
			return nil, nil, errors.New("outbound_proxy_url missing host")
		}
		scheme := strings.ToLower(proxyURL.Scheme)
		switch scheme {
		case "socks5":
			tr.Proxy = nil
			tr.DialContext = newSOCKS5DialContext(proxyURL, guard, connectTimeout, false)
		case "socks5h":
			return nil, nil, fmt.Errorf("%w: socks5h remote proxy DNS bypasses SSRF IP pinning; use socks5:// instead", ErrSSRFBlocked)
		case "http", "https":
			// Tunnel through HTTP(S) proxy via CONNECT to validated literal IP addresses so the
			// proxy cannot re-resolve hostnames to private/metadata IPs (while preserving Host & TLS SNI).
			tr.Proxy = nil
			tr.DialContext = newHTTPProxyConnectDialContext(proxyURL, guard, connectTimeout)
		default:
			return nil, nil, fmt.Errorf("unsupported outbound_proxy_url scheme %q", proxyURL.Scheme)
		}
	}

	return tr, guard, nil
}

// SafeCheckRedirect enforces a maximum of 5 redirects, validates http/https schemes,
// verifies redirect target IPs against guard, and strips upstream credentials on cross-origin redirects.
func SafeCheckRedirect(guard *SSRFGuard, origHost string) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		if req == nil || req.URL == nil {
			return errors.New("redirect missing URL")
		}
		scheme := strings.ToLower(req.URL.Scheme)
		if scheme != "http" && scheme != "https" {
			return fmt.Errorf("redirect to disallowed scheme %q", req.URL.Scheme)
		}
		if strings.TrimSpace(req.URL.Hostname()) == "" {
			return errors.New("redirect missing host")
		}

		g := guard
		if g == nil {
			g = &SSRFGuard{}
		}
		if _, err := g.CheckHost(req.Context(), req.URL.Hostname()); err != nil {
			return err
		}

		downgraded := len(via) > 0 && via[0] != nil && via[0].URL != nil &&
			strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https")
		if downgraded {
			orig := via[0].URL
			httpPort := req.URL.Port()
			sameHost := orig != nil && strings.EqualFold(orig.Hostname(), req.URL.Hostname())
			defaultHTTP := httpPort == "" || httpPort == "80"
			if !sameHost || !defaultHTTP {
				return errors.New("refusing HTTPS to HTTP redirect downgrade")
			}
			// Same-host http:// Location from an HTTPS origin (UHD 302 to /play/video):
			// upgrade back to the TLS origin instead of following plaintext or aborting.
			req.URL.Scheme = "https"
			req.URL.Host = hostWithoutDefaultPort(orig)
			req.Host = req.URL.Host
		}
		origScheme := req.URL.Scheme
		if len(via) > 0 && via[0] != nil && via[0].URL != nil && via[0].URL.Scheme != "" {
			origScheme = via[0].URL.Scheme
		}
		sameOrig := origHost != "" &&
			strings.EqualFold(canonicalRedirectHostPort(origScheme, origHost), canonicalHostPort(req.URL))
		if !sameOrig {
			// Reject cross-origin redirects on non-safe methods or body-carrying requests
			// (prevents 307/308 POST password replay across origins).
			if (req.Method != http.MethodGet && req.Method != http.MethodHead) || req.Body != nil || req.GetBody != nil {
				return errors.New("refusing cross-origin redirect for credential-bearing or non-safe request")
			}
			// Strict allowlist on cross-origin redirects: drop all auth, cookie, IP-forward, and
			// custom origin headers (e.g. X-Api-Key) so they never leak to third-party CDNs.
			for name := range req.Header {
				switch strings.ToLower(name) {
				case "range", "if-range", "if-none-match", "if-modified-since", "accept", "accept-encoding", "user-agent":
					// safe streaming header
				default:
					req.Header.Del(name)
				}
			}
		}
		return nil
	}
}

func canonicalRedirectHostPort(scheme, host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	u := &url.URL{Scheme: strings.ToLower(strings.TrimSpace(scheme)), Host: host}
	return canonicalHostPort(u)
}

func newHTTPProxyConnectDialContext(proxyURL *url.URL, guard *SSRFGuard, connectTimeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyAddr := proxyURL.Host
	if proxyURL.Port() == "" {
		defaultPort := "80"
		if strings.EqualFold(proxyURL.Scheme, "https") {
			defaultPort = "443"
		}
		proxyAddr = net.JoinHostPort(proxyURL.Hostname(), defaultPort)
	}
	var proxyAuthHeader string
	if proxyURL.User != nil {
		u := proxyURL.User.Username()
		p, _ := proxyURL.User.Password()
		proxyAuthHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+p))
	}
	proxyDialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	useTLS := strings.EqualFold(proxyURL.Scheme, "https")

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		validatedIPs, err := guard.CheckHost(ctx, host)
		if err != nil {
			return nil, err
		}

		var lastErr error
		for _, ip := range validatedIPs {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			rawConn, err := proxyDialer.DialContext(ctx, "tcp", proxyAddr)
			if err != nil {
				lastErr = err
				continue
			}
			conn := rawConn
			if useTLS {
				tlsConn := tls.Client(rawConn, &tls.Config{ServerName: proxyURL.Hostname(), MinVersion: tls.VersionTLS12})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = rawConn.Close()
					lastErr = err
					continue
				}
				conn = tlsConn
			}
			targetLit := net.JoinHostPort(ip.String(), port)
			if dl, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(dl)
			} else if connectTimeout > 0 {
				_ = conn.SetDeadline(time.Now().Add(connectTimeout))
			}
			reqStr := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n", targetLit, targetLit)
			if proxyAuthHeader != "" {
				reqStr += fmt.Sprintf("Proxy-Authorization: %s\r\n", proxyAuthHeader)
			}
			reqStr += "\r\n"
			if _, err := io.WriteString(conn, reqStr); err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
			if err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				_ = conn.Close()
				lastErr = fmt.Errorf("outbound HTTP proxy CONNECT %s rejected: HTTP %d", targetLit, resp.StatusCode)
				continue
			}
			_ = conn.SetDeadline(time.Time{})
			if br.Buffered() > 0 {
				return &bufferedConn{Conn: conn, br: br}, nil
			}
			return conn, nil
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("outbound HTTP proxy CONNECT failed for %s", addr)
	}
}

type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.br.Read(p)
}

// newSOCKS5DialContext implements an RFC 1928 / RFC 1929 SOCKS5 client dialer using only Go stdlib,
// enforcing SSRFGuard validation on the target host/IP before issuing the SOCKS5 CONNECT command.
func newSOCKS5DialContext(proxyURL *url.URL, guard *SSRFGuard, connectTimeout time.Duration, remoteDNS bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	proxyAddr := proxyURL.Host
	if proxyURL.Port() == "" {
		proxyAddr = net.JoinHostPort(proxyURL.Hostname(), "1080")
	}

	var username, password string
	hasAuth := false
	if proxyURL.User != nil {
		hasAuth = true
		username = proxyURL.User.Username()
		password, _ = proxyURL.User.Password()
	}

	proxyDialer := &net.Dialer{
		Timeout:   connectTimeout,
		KeepAlive: 30 * time.Second,
	}

	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !strings.HasPrefix(network, "tcp") {
			return nil, fmt.Errorf("socks5 proxy supports tcp only, got %q", network)
		}

		targetHost, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("invalid target port %q", portStr)
		}

		// Determine destination(s) to dial through SOCKS5 while enforcing SSRFGuard.
		type socksTarget struct {
			ip     netip.Addr
			domain string
		}
		var targets []socksTarget

		cleanHost := strings.TrimSpace(targetHost)
		if strings.HasPrefix(cleanHost, "[") && strings.HasSuffix(cleanHost, "]") {
			cleanHost = cleanHost[1 : len(cleanHost)-1]
		}

		if ip, parseErr := netip.ParseAddr(cleanHost); parseErr == nil {
			if err := guard.CheckIP(ip); err != nil {
				return nil, err
			}
			targets = []socksTarget{{ip: ip.WithZone("").Unmap()}}
		} else if remoteDNS {
			// For socks5h://, proxy resolves hostnames; still guard against loopback hostnames and ambiguous numeric hosts.
			lowerHost := strings.ToLower(strings.TrimSuffix(cleanHost, "."))
			if lowerHost == "" {
				return nil, fmt.Errorf("%w: empty host", ErrSSRFBlocked)
			}
			if isAmbiguousNumericHost(lowerHost) {
				return nil, fmt.Errorf("%w: ambiguous numeric host %q", ErrSSRFBlocked, cleanHost)
			}
			if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") {
				if err := guard.CheckIP(netip.MustParseAddr("127.0.0.1")); err != nil {
					return nil, err
				}
				if err := guard.CheckIP(netip.MustParseAddr("::1")); err != nil {
					return nil, err
				}
			}
			targets = []socksTarget{{domain: cleanHost}}
		} else {
			// For socks5://, resolve locally and validate every resolved IP before dialing via proxy.
			validatedIPs, err := guard.CheckHost(ctx, cleanHost)
			if err != nil {
				return nil, err
			}
			targets = make([]socksTarget, 0, len(validatedIPs))
			for _, ip := range validatedIPs {
				targets = append(targets, socksTarget{ip: ip.WithZone("").Unmap()})
			}
		}

		var lastErr error
		for _, tgt := range targets {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			conn, dialErr := dialSOCKS5Target(ctx, proxyDialer, proxyAddr, connectTimeout, hasAuth, username, password, tgt.ip, tgt.domain, uint16(portNum))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("socks5 dial failed for %s", addr)
	}
}

func dialSOCKS5Target(
	ctx context.Context,
	proxyDialer *net.Dialer,
	proxyAddr string,
	connectTimeout time.Duration,
	hasAuth bool,
	username, password string,
	targetIP netip.Addr,
	targetDomain string,
	targetPort uint16,
) (net.Conn, error) {
	conn, err := proxyDialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = conn.Close()
		}
	}()

	// Bound handshake duration and immediately abort if ctx is canceled.
	deadline := time.Now().Add(connectTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	// 1. Greeting: version 5 + auth methods.
	var greeting []byte
	if hasAuth {
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greeting = []byte{0x05, 0x01, 0x00}
	}
	if _, err := conn.Write(greeting); err != nil {
		return nil, err
	}

	var methodResp [2]byte
	if _, err := io.ReadFull(conn, methodResp[:]); err != nil {
		return nil, err
	}
	if methodResp[0] != 0x05 {
		return nil, fmt.Errorf("socks5 invalid version %d", methodResp[0])
	}

	switch methodResp[1] {
	case 0x00:
		// No authentication required.
	case 0x02:
		if !hasAuth {
			return nil, errors.New("socks5 proxy requires authentication")
		}
		if len(username) > 255 || len(password) > 255 {
			return nil, errors.New("socks5 credentials exceed 255 bytes")
		}
		authReq := make([]byte, 0, 3+len(username)+len(password))
		authReq = append(authReq, 0x01, byte(len(username)))
		authReq = append(authReq, username...)
		authReq = append(authReq, byte(len(password)))
		authReq = append(authReq, password...)
		if _, err := conn.Write(authReq); err != nil {
			return nil, err
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			return nil, err
		}
		if authResp[1] != 0x00 {
			return nil, errors.New("socks5 username/password authentication failed")
		}
	case 0xFF:
		return nil, errors.New("socks5 proxy rejected authentication methods")
	default:
		return nil, fmt.Errorf("socks5 unsupported auth method %d", methodResp[1])
	}

	// 2. CONNECT request.
	req := make([]byte, 0, 4+256+2)
	req = append(req, 0x05, 0x01, 0x00) // VER=5, CMD=CONNECT, RSV=0
	if targetIP.IsValid() {
		if targetIP.Is4() {
			b4 := targetIP.As4()
			req = append(req, 0x01)
			req = append(req, b4[:]...)
		} else {
			b16 := targetIP.As16()
			req = append(req, 0x04)
			req = append(req, b16[:]...)
		}
	} else {
		if len(targetDomain) == 0 || len(targetDomain) > 255 {
			return nil, fmt.Errorf("socks5 invalid target domain length %d", len(targetDomain))
		}
		req = append(req, 0x03, byte(len(targetDomain)))
		req = append(req, targetDomain...)
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], targetPort)
	req = append(req, portBuf[:]...)

	if _, err := conn.Write(req); err != nil {
		return nil, err
	}

	// 3. CONNECT response header: VER, REP, RSV, ATYP.
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 0x05 {
		return nil, fmt.Errorf("socks5 invalid reply version %d", hdr[0])
	}
	if hdr[1] != 0x00 {
		return nil, fmt.Errorf("socks5 connect failed with reply code 0x%02x", hdr[1])
	}

	// Consume BND.ADDR + BND.PORT.
	var discardLen int
	switch hdr[3] {
	case 0x01:
		discardLen = 4 + 2
	case 0x04:
		discardLen = 16 + 2
	case 0x03:
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return nil, err
		}
		discardLen = int(lenBuf[0]) + 2
	default:
		return nil, fmt.Errorf("socks5 unsupported reply address type 0x%02x", hdr[3])
	}
	discardBuf := make([]byte, discardLen)
	if _, err := io.ReadFull(conn, discardBuf); err != nil {
		return nil, err
	}

	if !stopCancel() {
		// Context was canceled concurrently during handshake.
		return nil, ctx.Err()
	}
	// Clear handshake deadline so streaming connections are never capped by connectTimeout.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}

	cleanup = false
	return conn, nil
}

// isAmbiguousNumericHost detects non-standard numeric IP notations such as decimal integers
// (2130706433), hex (0x7f000001), or dotted octal/hex forms (0177.0.0.1, 127.1) that could
// otherwise evade literal IP parsing before being interpreted by an external resolver.
func isAmbiguousNumericHost(host string) bool {
	if host == "" {
		return false
	}
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return false
	}
	allNumeric := true
	for _, p := range parts {
		if p == "" {
			return false
		}
		if _, err := strconv.ParseUint(p, 0, 64); err != nil {
			allNumeric = false
			break
		}
	}
	return allNumeric
}

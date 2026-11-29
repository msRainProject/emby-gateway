package clientip

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
)

const (
	ModeStandard       = "standard"
	ModeTrustedForward = "trusted_forward"

	VerifyNotApplicable = "not_applicable"
	VerifyUnverified    = "unverified"
	VerifyVerified      = "verified"
	VerifyRejected      = "rejected"
)

// Info describes the resolved client network identity for an inbound request.
type Info struct {
	ClientRealIP     string   `json:"client_real_ip"`
	RelayInboundIP   string   `json:"relay_inbound_ip"`
	Proto            string   `json:"proto"`
	TrustedProxyUsed bool     `json:"trusted_proxy_used"`
	ForwardedChain   []string `json:"forwarded_chain,omitempty"`
}

// ForwardPolicy controls whether and how Relay forwards client IP headers to an upstream.
type ForwardPolicy struct {
	Mode          string
	ForwardRealIP bool
}

// Resolver resolves real client egress IPs strictly respecting configured trusted proxy CIDRs.
type Resolver struct {
	mu       sync.RWMutex
	rawCIDRs []string
	prefixes []netip.Prefix
}

func NewResolver(trustedCIDRs []string) (*Resolver, error) {
	r := &Resolver{}
	if err := r.UpdateTrustedProxies(trustedCIDRs); err != nil {
		return nil, err
	}
	return r, nil
}

func ParseCIDRs(cidrs []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
			}
			// Normalize IPv4-mapped IPv6 prefixes if needed.
			prefixes = append(prefixes, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("invalid IP %q: %w", s, err)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

func (r *Resolver) UpdateTrustedProxies(cidrs []string) error {
	prefixes, err := ParseCIDRs(cidrs)
	if err != nil {
		return err
	}
	copied := make([]string, 0, len(cidrs))
	for _, c := range cidrs {
		if s := strings.TrimSpace(c); s != "" {
			copied = append(copied, s)
		}
	}
	r.mu.Lock()
	r.rawCIDRs = copied
	r.prefixes = prefixes
	r.mu.Unlock()
	return nil
}

func (r *Resolver) TrustedProxies() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.rawCIDRs))
	copy(out, r.rawCIDRs)
	return out
}

func (r *Resolver) isTrusted(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, p := range r.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Resolve computes the canonical ClientRealIP and RelayInboundIP from req.
// If the direct peer is NOT in TrustedProxies, all client-supplied forwarding headers are ignored.
func (r *Resolver) Resolve(req *http.Request) Info {
	inboundAddr := parseRemoteAddr(req.RemoteAddr)
	inboundStr := ""
	if inboundAddr.IsValid() {
		inboundStr = inboundAddr.String()
	}

	proto := "http"
	if req.TLS != nil {
		proto = "https"
	}

	info := Info{
		ClientRealIP:     inboundStr,
		RelayInboundIP:   inboundStr,
		Proto:            proto,
		TrustedProxyUsed: false,
	}

	if !inboundAddr.IsValid() || !r.isTrusted(inboundAddr) {
		return info
	}

	info.TrustedProxyUsed = true

	// Validate X-Forwarded-Proto / Forwarded proto only from trusted proxy.
	// Prefer X-Forwarded-Proto first since common reverse proxies (Nginx/Caddy)
	// set X-Forwarded-Proto without rewriting an inbound Forwarded header.
	if xfp := parseXForwardedProto(req); xfp != "" {
		info.Proto = xfp
	} else if fp := parseForwardedProto(req); fp != "" {
		info.Proto = fp
	}

	// Build candidate chain: prefer X-Forwarded-For first (right-to-left skipping
	// trusted proxies) and only consult RFC 7239 Forwarded if X-Forwarded-For has
	// no valid IPs. This prevents clients behind XFF-only proxies from spoofing
	// their IP via a forged Forwarded header.
	chain := parseXFFChain(req.Header.Values("X-Forwarded-For"))
	if len(chain) == 0 {
		chain = parseForwardedForChain(req.Header.Values("Forwarded"))
	}

	if len(chain) > 0 {
		canonical := make([]string, 0, len(chain))
		for _, a := range chain {
			canonical = append(canonical, a.String())
		}
		info.ForwardedChain = canonical

		// Walk right-to-left: skip hops that belong to trusted proxies until the first untrusted client IP.
		for i := len(chain) - 1; i >= 0; i-- {
			if !r.isTrusted(chain[i]) {
				info.ClientRealIP = chain[i].String()
				return info
			}
		}
		// Every hop in the chain was a trusted proxy; do not trust chain[0]
		// (which may still be client-supplied if a proxy appended to an untrusted header).
		// Keep info.ClientRealIP as the direct trusted peer IP.
		info.ClientRealIP = inboundStr
		return info
	}

	// Fallback to CF-Connecting-IP / True-Client-IP / X-Real-IP when peer is a trusted proxy.
	for _, hdr := range []string{"CF-Connecting-IP", "True-Client-IP", "X-Real-IP"} {
		if addr, ok := parseSingleIP(req.Header.Get(hdr)); ok {
			info.ClientRealIP = addr.String()
			info.ForwardedChain = []string{addr.String()}
			return info
		}
	}

	return info
}

// Middleware resolves client IP, strips forged forwarding headers from untrusted peers, and stores Info in ctx.
func (r *Resolver) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		info := r.Resolve(req)
		if !info.TrustedProxyUsed {
			SanitizeForwardHeaders(req.Header)
		}
		next.ServeHTTP(w, req.WithContext(WithInfo(req.Context(), info)))
	})
}

var forwardHeaderNames = []string{
	"X-Real-IP",
	"X-Forwarded-For",
	"X-Forwarded-Proto",
	"X-Forwarded-Host",
	"Forwarded",
	"CF-Connecting-IP",
	"True-Client-IP",
}

// SanitizeForwardHeaders removes all inbound/outbound proxy forwarding headers.
func SanitizeForwardHeaders(h http.Header) {
	for _, name := range forwardHeaderNames {
		h.Del(name)
	}
}

// ApplyUpstreamForwardHeaders strips any existing forwarding headers on dst and applies canonical
// trusted-forward headers ONLY when policy.Mode == ModeTrustedForward && policy.ForwardRealIP.
// Returns (forwardedClientIP, ipForwardStatus). Note that status is NEVER fabricated as "verified";
// callers must mark "verified" only after authorized upstream confirmation.
func ApplyUpstreamForwardHeaders(dst http.Header, info Info, policy ForwardPolicy) (string, string) {
	SanitizeForwardHeaders(dst)
	if policy.Mode != ModeTrustedForward || !policy.ForwardRealIP {
		return "", VerifyNotApplicable
	}
	addr, ok := parseSingleIP(info.ClientRealIP)
	if !ok {
		return "", VerifyUnverified
	}
	canonicalIP := addr.String()
	proto := info.Proto
	if proto != "http" && proto != "https" {
		proto = "http"
	}

	dst.Set("X-Real-IP", canonicalIP)
	dst.Set("X-Forwarded-For", canonicalIP)
	dst.Set("X-Forwarded-Proto", proto)

	forParam := canonicalIP
	if addr.Is6() {
		forParam = fmt.Sprintf(`"[%s]"`, canonicalIP)
	}
	dst.Set("Forwarded", fmt.Sprintf("for=%s;proto=%s", forParam, proto))
	return canonicalIP, VerifyUnverified
}

// MaskIP masks an IP address for privacy-preserving audit and system logs (/24 for IPv4, /48 for IPv6).
func MaskIP(ip string) string {
	addr, ok := parseSingleIP(ip)
	if !ok {
		return ""
	}
	if addr.Is4() {
		p := netip.PrefixFrom(addr, 24).Masked()
		return p.Addr().String()
	}
	p := netip.PrefixFrom(addr, 48).Masked()
	return p.Addr().String()
}

func parseRemoteAddr(remoteAddr string) netip.Addr {
	s := strings.TrimSpace(remoteAddr)
	if s == "" {
		return netip.Addr{}
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	addr, ok := parseSingleIP(s)
	if !ok {
		return netip.Addr{}
	}
	return addr
}

func parseSingleIP(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"`)
	if strings.HasPrefix(s, "[") {
		if idx := strings.Index(s, "]"); idx > 1 {
			s = s[1:idx]
		}
	} else if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	// Strip IPv6 zone if any
	if idx := strings.IndexByte(s, '%'); idx > 0 {
		s = s[:idx]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func parseXFFChain(values []string) []netip.Addr {
	out := make([]netip.Addr, 0)
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if addr, ok := parseSingleIP(part); ok {
				out = append(out, addr)
			}
		}
	}
	return out
}

func parseForwardedForChain(values []string) []netip.Addr {
	out := make([]netip.Addr, 0)
	for _, v := range values {
		for _, elem := range strings.Split(v, ",") {
			for _, param := range strings.Split(elem, ";") {
				kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
				if len(kv) != 2 {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(kv[0]), "for") {
					if addr, ok := parseSingleIP(kv[1]); ok {
						out = append(out, addr)
					}
				}
			}
		}
	}
	return out
}

func parseXForwardedProto(req *http.Request) string {
	vals := req.Header.Values("X-Forwarded-Proto")
	for i := len(vals) - 1; i >= 0; i-- {
		parts := strings.Split(vals[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			p := strings.ToLower(strings.TrimSpace(parts[j]))
			if p == "" {
				continue
			}
			if p == "http" || p == "https" {
				return p
			}
			return ""
		}
	}
	return ""
}

func parseForwardedProto(req *http.Request) string {
	vals := req.Header.Values("Forwarded")
	for i := len(vals) - 1; i >= 0; i-- {
		elems := strings.Split(vals[i], ",")
		for j := len(elems) - 1; j >= 0; j-- {
			for _, param := range strings.Split(elems[j], ";") {
				kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
				if len(kv) != 2 {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(kv[0]), "proto") {
					p := strings.ToLower(strings.Trim(strings.TrimSpace(kv[1]), `"`))
					if p == "http" || p == "https" {
						return p
					}
				}
			}
		}
	}
	return ""
}

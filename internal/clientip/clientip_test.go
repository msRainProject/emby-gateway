package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolverUntrustedStripsForgedHeaders(t *testing.T) {
	res, err := NewResolver([]string{"127.0.0.1/32", "::1/128"})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://relay.local/System/Info/Public", nil)
	req.RemoteAddr = "198.51.100.25:54321"
	req.Header.Set("X-Real-IP", "1.2.3.4")
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Forwarded", "for=1.2.3.4;proto=https")

	var got Info
	var hdrAfter http.Header
	h := res.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = FromContext(r.Context())
		hdrAfter = r.Header.Clone()
	}))
	h.ServeHTTP(httptest.NewRecorder(), req)

	if got.TrustedProxyUsed {
		t.Fatalf("expected TrustedProxyUsed=false")
	}
	if got.ClientRealIP != "198.51.100.25" || got.RelayInboundIP != "198.51.100.25" {
		t.Fatalf("expected real=inbound=198.51.100.25, got %+v", got)
	}
	if got.Proto != "http" {
		t.Fatalf("expected proto=http (ignoring forged header), got %q", got.Proto)
	}
	if hdrAfter.Get("X-Forwarded-For") != "" || hdrAfter.Get("X-Real-IP") != "" || hdrAfter.Get("Forwarded") != "" {
		t.Fatalf("expected forged headers to be stripped, got %+v", hdrAfter)
	}
}

func TestResolverTrustedProxyChainAndIPv6(t *testing.T) {
	res, err := NewResolver([]string{"127.0.0.1/32", "10.0.0.0/8", "2001:db8:1::/48"})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	// Spoofed left entry + real client + internal proxy -> right-to-left stops at first untrusted IP (203.0.113.42).
	req := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	req.RemoteAddr = "127.0.0.1:44321"
	req.Header.Set("X-Forwarded-For", "8.8.8.8, 203.0.113.42, 10.0.1.5")
	req.Header.Set("X-Forwarded-Proto", "https")

	info := res.Resolve(req)
	if !info.TrustedProxyUsed {
		t.Fatalf("expected TrustedProxyUsed=true")
	}
	if info.ClientRealIP != "203.0.113.42" {
		t.Fatalf("expected 203.0.113.42, got %s", info.ClientRealIP)
	}
	if info.Proto != "https" {
		t.Fatalf("expected https, got %s", info.Proto)
	}

	// IPv6 RFC 7239 Forwarded header
	req6 := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	req6.RemoteAddr = "[::ffff:127.0.0.1]:5000"
	req6.Header.Set("Forwarded", `for="[2001:db8:abcd:0001::9]";proto=https`)
	info6 := res.Resolve(req6)
	if info6.ClientRealIP != "2001:db8:abcd:1::9" {
		t.Fatalf("expected canonical IPv6 2001:db8:abcd:1::9, got %s", info6.ClientRealIP)
	}
	if info6.RelayInboundIP != "127.0.0.1" {
		t.Fatalf("expected unmapped IPv4 127.0.0.1, got %s", info6.RelayInboundIP)
	}
	if info6.Proto != "https" {
		t.Fatalf("expected proto=https from Forwarded when X-Forwarded-Proto is absent, got %q", info6.Proto)
	}
}

func TestResolverPrefersXFFOverForgedForwardedBehindTrustedProxy(t *testing.T) {
	res, err := NewResolver([]string{"127.0.0.1/32", "10.0.0.0/8"})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	req.RemoteAddr = "127.0.0.1:44321"
	req.Header.Set("X-Forwarded-For", "203.0.113.42")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Forwarded", "for=198.51.100.99;proto=http")

	info := res.Resolve(req)
	if !info.TrustedProxyUsed {
		t.Fatalf("expected TrustedProxyUsed=true")
	}
	if info.ClientRealIP != "203.0.113.42" {
		t.Fatalf("expected X-Forwarded-For IP 203.0.113.42 over forged Forwarded, got %s", info.ClientRealIP)
	}
	if info.Proto != "https" {
		t.Fatalf("expected X-Forwarded-Proto https over forged Forwarded proto, got %s", info.Proto)
	}
	if info.RelayInboundIP != "127.0.0.1" {
		t.Fatalf("expected RelayInboundIP=127.0.0.1, got %s", info.RelayInboundIP)
	}

	// Multi-hop XFF with forged leftmost entry + trusted internal proxy + forged Forwarded header.
	reqChain := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	reqChain.RemoteAddr = "127.0.0.1:44322"
	reqChain.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.42, 10.0.0.9")
	reqChain.Header.Set("X-Forwarded-Proto", "https")
	reqChain.Header.Set("Forwarded", "for=198.51.100.99;proto=http")

	infoChain := res.Resolve(reqChain)
	if infoChain.ClientRealIP != "203.0.113.42" {
		t.Fatalf("expected 203.0.113.42, got %s", infoChain.ClientRealIP)
	}
	if infoChain.Proto != "https" {
		t.Fatalf("expected https, got %s", infoChain.Proto)
	}

	// If X-Forwarded-For has NO valid IPs and X-Forwarded-Proto is invalid, fall back to Forwarded.
	reqFallback := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	reqFallback.RemoteAddr = "127.0.0.1:44323"
	reqFallback.Header.Set("X-Forwarded-For", "not-an-ip")
	reqFallback.Header.Set("X-Forwarded-Proto", "ftp")
	reqFallback.Header.Set("Forwarded", "for=203.0.113.88;proto=https")

	infoFallback := res.Resolve(reqFallback)
	if infoFallback.ClientRealIP != "203.0.113.88" {
		t.Fatalf("expected Forwarded fallback IP 203.0.113.88, got %s", infoFallback.ClientRealIP)
	}
	if infoFallback.Proto != "https" {
		t.Fatalf("expected Forwarded fallback proto https, got %s", infoFallback.Proto)
	}
}

func TestResolverAllTrustedHopsFallsBackToInboundIP(t *testing.T) {
	res, err := NewResolver([]string{"127.0.0.1/32", "10.0.0.0/8"})
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	req.RemoteAddr = "127.0.0.1:44321"
	req.Header.Set("X-Forwarded-For", "10.0.1.2, 10.0.1.5")
	req.Header.Set("CF-Connecting-IP", "198.51.100.77")

	info := res.Resolve(req)
	if !info.TrustedProxyUsed {
		t.Fatalf("expected TrustedProxyUsed=true")
	}
	if info.RelayInboundIP != "127.0.0.1" {
		t.Fatalf("expected RelayInboundIP=127.0.0.1, got %s", info.RelayInboundIP)
	}
	if info.ClientRealIP != info.RelayInboundIP {
		t.Fatalf("expected fallback to RelayInboundIP (%s) instead of chain[0], got %s", info.RelayInboundIP, info.ClientRealIP)
	}

	// Same behavior when Forwarded (without X-Forwarded-For) contains only trusted hops.
	reqFwd := httptest.NewRequest(http.MethodGet, "http://relay.local/Items", nil)
	reqFwd.RemoteAddr = "127.0.0.1:44322"
	reqFwd.Header.Set("Forwarded", "for=10.0.1.2, for=10.0.1.5")

	infoFwd := res.Resolve(reqFwd)
	if infoFwd.ClientRealIP != infoFwd.RelayInboundIP {
		t.Fatalf("expected Forwarded all-trusted fallback to RelayInboundIP (%s), got %s", infoFwd.RelayInboundIP, infoFwd.ClientRealIP)
	}
}

func TestApplyUpstreamForwardHeaders(t *testing.T) {
	info := Info{
		ClientRealIP:   "203.0.113.77",
		RelayInboundIP: "127.0.0.1",
		Proto:          "https",
	}

	// Standard mode must strip headers and never forward
	dstStd := http.Header{"X-Forwarded-For": {"9.9.9.9"}}
	fwdIP, status := ApplyUpstreamForwardHeaders(dstStd, info, ForwardPolicy{Mode: ModeStandard, ForwardRealIP: false})
	if fwdIP != "" || status != VerifyNotApplicable {
		t.Fatalf("unexpected standard result: %q %q", fwdIP, status)
	}
	if dstStd.Get("X-Forwarded-For") != "" {
		t.Fatalf("expected X-Forwarded-For cleared in standard mode")
	}

	// Trusted forward mode sets canonical headers and marks unverified until confirmed
	dstFwd := http.Header{}
	fwdIP, status = ApplyUpstreamForwardHeaders(dstFwd, info, ForwardPolicy{Mode: ModeTrustedForward, ForwardRealIP: true})
	if fwdIP != "203.0.113.77" || status != VerifyUnverified {
		t.Fatalf("unexpected trusted_forward result: %q %q", fwdIP, status)
	}
	if dstFwd.Get("X-Real-IP") != "203.0.113.77" || dstFwd.Get("X-Forwarded-For") != "203.0.113.77" ||
		dstFwd.Get("X-Forwarded-Proto") != "https" || dstFwd.Get("Forwarded") != "for=203.0.113.77;proto=https" {
		t.Fatalf("unexpected headers: %+v", dstFwd)
	}
}

func TestMaskIP(t *testing.T) {
	if got := MaskIP("203.0.113.77"); got != "203.0.113.0" {
		t.Fatalf("got %q", got)
	}
	if got := MaskIP("2001:db8:abcd:1234::9"); got != "2001:db8:abcd::" {
		t.Fatalf("got %q", got)
	}
}

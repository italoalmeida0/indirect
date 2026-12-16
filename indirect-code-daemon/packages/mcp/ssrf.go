package mcp

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ssrfPolicy struct {
	AllowLoopback      bool
	AllowPrivateLAN    bool
	AllowInsecureHTTP  bool
	InsecureTLS        bool
	HTTPProxy          string
	ActiveControlPorts func() map[int]struct{}
	LookupIP           func(ctx context.Context, host string) ([]netip.Addr, error)
}

var (
	metadataIPv4AWS     = netip.MustParseAddr("169.254.169.254")
	metadataIPv6AWS     = netip.MustParseAddr("fd00:ec2::254")
	metadataIPv4Alibaba = netip.MustParseAddr("100.100.100.200")
)

func normalizeHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	h = strings.TrimRight(h, ".")
	return h
}

func effectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := strings.TrimSpace(u.Port()); p != "" {
		return p
	}
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		normalizeHost(a.Hostname()) == normalizeHost(b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func isPublicHTTPSURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return false
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	// MCP CIMD requires a non-root path component.
	if u.Path == "" || u.Path == "/" {
		return false
	}
	host := u.Hostname()
	norm := normalizeHost(host)
	if host == "" || norm == "" || !strings.Contains(norm, ".") {
		return false
	}
	if isCloudMetadataHost(host) || isLoopbackHost(host) ||
		strings.HasSuffix(norm, ".localhost") ||
		strings.HasSuffix(norm, ".local") ||
		strings.HasSuffix(norm, ".internal") ||
		strings.HasSuffix(norm, ".home.arpa") {
		return false
	}
	if addr, nonCanon, ok := parseNormalizedAddrWithKind(host); ok {
		if nonCanon || isPrivateOrReservedAddr(addr) {
			return false
		}
	}
	return true
}

func parseCanonicalNormalizedAddr(host string) (netip.Addr, bool) {
	h := strings.TrimSpace(host)
	h = strings.Trim(h, "[]")
	if h == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.WithZone("").Unmap(), true
	}
	if ip := net.ParseIP(h); ip != nil {
		if addr, ok := netip.AddrFromSlice(ip); ok {
			return addr.WithZone("").Unmap(), true
		}
	}
	return netip.Addr{}, false
}

func parseInetAtonPart(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
		if len(part) <= 2 {
			return 0, false
		}
		v, err := strconv.ParseUint(part[2:], 16, 32)
		return v, err == nil
	}
	if len(part) > 1 && part[0] == '0' {
		allOctal := true
		for i := 1; i < len(part); i++ {
			if part[i] < '0' || part[i] > '7' {
				allOctal = false
				break
			}
		}
		if allOctal {
			v, err := strconv.ParseUint(part[1:], 8, 32)
			return v, err == nil
		}
	}
	for i := 0; i < len(part); i++ {
		if part[i] < '0' || part[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(part, 10, 32)
	return v, err == nil
}

func parseInetAtonIPv4(host string) (netip.Addr, bool) {
	h := strings.TrimRight(strings.Trim(strings.TrimSpace(host), "[]"), ".")
	if h == "" || strings.Contains(h, ":") {
		return netip.Addr{}, false
	}
	parts := strings.Split(h, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	var vals [4]uint64
	for i, p := range parts {
		v, ok := parseInetAtonPart(p)
		if !ok {
			return netip.Addr{}, false
		}
		vals[i] = v
	}
	var b [4]byte
	switch len(parts) {
	case 1:
		if vals[0] > 0xffffffff {
			return netip.Addr{}, false
		}
		b = [4]byte{byte(vals[0] >> 24), byte(vals[0] >> 16), byte(vals[0] >> 8), byte(vals[0])}
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return netip.Addr{}, false
		}
		b = [4]byte{byte(vals[0]), byte(vals[1] >> 16), byte(vals[1] >> 8), byte(vals[1])}
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return netip.Addr{}, false
		}
		b = [4]byte{byte(vals[0]), byte(vals[1]), byte(vals[2] >> 8), byte(vals[2])}
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return netip.Addr{}, false
		}
		b = [4]byte{byte(vals[0]), byte(vals[1]), byte(vals[2]), byte(vals[3])}
	}
	return netip.AddrFrom4(b), true
}

func parseNormalizedAddrWithKind(host string) (addr netip.Addr, nonCanonical bool, ok bool) {
	if a, ok := parseCanonicalNormalizedAddr(host); ok {
		return a, false, true
	}
	trimmed := strings.TrimRight(strings.Trim(strings.TrimSpace(host), "[]"), ".")
	if trimmed != "" {
		if a, ok := parseCanonicalNormalizedAddr(trimmed); ok {
			return a, true, true
		}
	}
	if a, ok := parseInetAtonIPv4(host); ok {
		return a, true, true
	}
	return netip.Addr{}, false, false
}

// extractEmbeddedIPv4 extracts an embedded IPv4 address from IPv6 transition/
// translation ranges (deprecated IPv4-compatible ::/96, NAT64 64:ff9b::/96,
// and 6to4 2002::/16). IPv4-mapped ::ffff:0:0/96 is already normalized by Unmap.
func extractEmbeddedIPv4(addr netip.Addr) (v4 netip.Addr, kind string, ok bool) {
	u := addr.WithZone("").Unmap()
	if !u.Is6() {
		return netip.Addr{}, "", false
	}
	b := u.As16()
	// Deprecated IPv4-compatible ::/96 (excluding :: and ::1).
	if b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0 && b[9] == 0 && b[10] == 0 && b[11] == 0 {
		if b[12] == 0 && b[13] == 0 && b[14] == 0 && b[15] <= 1 {
			return netip.Addr{}, "", false
		}
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), "ipv4-compatible", true
	}
	// NAT64 well-known prefix 64:ff9b::/96.
	if b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0 && b[9] == 0 && b[10] == 0 && b[11] == 0 {
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), "nat64", true
	}
	// 6to4 2002::/16 embeds the IPv4 address in bytes 2..5.
	if b[0] == 0x20 && b[1] == 0x02 {
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), "6to4", true
	}
	return netip.Addr{}, "", false
}

func isCloudMetadataAddr(addr netip.Addr) bool {
	u := addr.WithZone("").Unmap()
	if !u.IsValid() {
		return false
	}
	if u == metadataIPv4AWS || u == metadataIPv6AWS || u == metadataIPv4Alibaba {
		return true
	}
	if v4, _, ok := extractEmbeddedIPv4(u); ok {
		return isCloudMetadataAddr(v4)
	}
	return false
}

func isCloudMetadataHost(host string) bool {
	if addr, _, ok := parseNormalizedAddrWithKind(host); ok {
		return isCloudMetadataAddr(addr)
	}
	h := normalizeHost(host)
	switch h {
	case "metadata.google.internal", "metadata", "instance-data":
		return true
	}
	return strings.HasSuffix(h, ".metadata.google.internal")
}

func isLoopbackHost(host string) bool {
	if addr, ok := parseCanonicalNormalizedAddr(host); ok {
		return addr.IsLoopback()
	}
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "localhost."
}

// isPrivateLANAddr returns true ONLY for routable private LAN ranges eligible
// for AllowPrivateLAN: RFC1918 (10/8, 172.16/12, 192.168/16), IPv6 ULA
// (fc00::/7), and CGNAT (100.64.0.0/10), always excluding cloud metadata IPs.
func isPrivateLANAddr(addr netip.Addr) bool {
	u := addr.WithZone("").Unmap()
	if !u.IsValid() || isCloudMetadataAddr(u) {
		return false
	}
	if u.Is4() {
		b := u.As4()
		switch {
		case b[0] == 10:
			return true
		case b[0] == 172 && b[1] >= 16 && b[1] <= 31:
			return true
		case b[0] == 192 && b[1] == 168:
			return true
		case b[0] == 100 && b[1] >= 64 && b[1] <= 127: // CGNAT (100.100.100.200 excluded above)
			return true
		}
		return false
	}
	if u.Is6() {
		b := u.As16()
		// IPv6 Unique Local Address fc00::/7 (fd00:ec2::254 excluded above).
		return (b[0] & 0xfe) == 0xfc
	}
	return false
}

// isUnconditionallyBlockedAddr returns true for addresses that must NEVER be
// dialed, even when AllowPrivateLAN or AllowLoopback is true: cloud metadata,
// link-local (169.254/16 incl. AWS ECS 169.254.170.2 & EKS 169.254.170.23,
// fe80::/10), multicast, unspecified, 0.0.0.0/8, 240.0.0.0/4, documentation
// ranges, non-global IPv6 outside ULA, and IPv6 transition addresses carrying
// non-public embedded IPv4 (NAT64/6to4/deprecated ::/96).
func isUnconditionallyBlockedAddr(addr netip.Addr) bool {
	u := addr.WithZone("").Unmap()
	if !u.IsValid() {
		return true
	}
	if isCloudMetadataAddr(u) {
		return true
	}
	if u.IsUnspecified() || u.IsLinkLocalUnicast() || u.IsLinkLocalMulticast() || u.IsMulticast() {
		return true
	}
	if u.Is4() {
		b := u.As4()
		switch {
		case b[0] == 0: // 0.0.0.0/8
			return true
		case b[0] == 169 && b[1] == 254: // link-local / cloud metadata
			return true
		case b[0] == 192 && b[1] == 0 && (b[2] == 0 || b[2] == 2): // IETF / TEST-NET-1
			return true
		case b[0] == 198 && (b[1] == 18 || b[1] == 19): // benchmarking 198.18.0.0/15
			return true
		case b[0] == 198 && b[1] == 51 && b[2] == 100: // TEST-NET-2
			return true
		case b[0] == 203 && b[1] == 0 && b[2] == 113: // TEST-NET-3
			return true
		case b[0] >= 224: // multicast + reserved + broadcast
			return true
		}
		return false
	}
	if u.Is6() {
		if u.IsLoopback() {
			return false // loopback is governed by AllowLoopback + ActiveControlPorts
		}
		if v4, kind, ok := extractEmbeddedIPv4(u); ok {
			if kind == "ipv4-compatible" {
				// Deprecated ::/96 is unconditionally blocked.
				return true
			}
			// NAT64 / 6to4 must only embed public unicast IPv4 addresses.
			return v4.IsLoopback() || isUnconditionallyBlockedAddr(v4) || isPrivateLANAddr(v4)
		}
		if isPrivateLANAddr(u) {
			return false // ULA fc00::/7 (excluding fd00:ec2::254) governed by AllowPrivateLAN
		}
		b := u.As16()
		// Documentation prefix 2001:db8::/32.
		if b[0] == 0x20 && b[1] == 0x01 && b[2] == 0x0d && b[3] == 0xb8 {
			return true
		}
		// Only global unicast (2000::/3) is allowed outside ULA/loopback.
		if (b[0] & 0xe0) != 0x20 {
			return true
		}
	}
	return false
}

func isPrivateOrReservedAddr(addr netip.Addr) bool {
	u := addr.WithZone("").Unmap()
	if !u.IsValid() {
		return true
	}
	return u.IsLoopback() || isUnconditionallyBlockedAddr(u) || isPrivateLANAddr(u)
}

func isActiveControlPort(portStr string, activeFn func() map[int]struct{}) bool {
	if activeFn == nil || portStr == "" {
		return false
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 {
		return false
	}
	ports := activeFn()
	if len(ports) == 0 {
		return false
	}
	_, blocked := ports[p]
	return blocked
}

func validateTargetURL(rawURL string, p ssrfPolicy) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("mcp http: invalid URL %q", rawURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("mcp http: credentials in URL are not allowed")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("mcp http: unsupported URL scheme %q (only https/http allowed)", u.Scheme)
	}
	host := u.Hostname()
	port := effectivePort(u)

	if scheme == "http" && !p.AllowInsecureHTTP && !(p.AllowLoopback && isLoopbackHost(host)) {
		return nil, fmt.Errorf("mcp http: insecure http:// URL %q blocked (https required for remote endpoints)", u.Host)
	}
	if err := validateHostLiteral(host, port, p); err != nil {
		return nil, err
	}
	return u, nil
}

func validateHostLiteral(host, port string, p ssrfPolicy) error {
	if isCloudMetadataHost(host) {
		return fmt.Errorf("mcp http: cloud metadata endpoint %q is blocked", host)
	}
	norm := normalizeHost(host)
	if norm == "" {
		return fmt.Errorf("mcp http: empty host")
	}
	if strings.HasSuffix(norm, ".localhost") {
		return fmt.Errorf("mcp http: localhost subdomain %q is blocked", host)
	}
	if addr, nonCanon, ok := parseNormalizedAddrWithKind(host); ok {
		if nonCanon {
			return fmt.Errorf("mcp http: non-canonical IP address %q is blocked", host)
		}
		if isCloudMetadataAddr(addr) {
			return fmt.Errorf("mcp http: cloud metadata IP %q is blocked", addr)
		}
		if addr.IsUnspecified() {
			return fmt.Errorf("mcp http: unspecified IP %q is blocked", addr)
		}
		if addr.IsLoopback() {
			if isActiveControlPort(port, p.ActiveControlPorts) {
				return fmt.Errorf("mcp http: runner control port %s is blocked", port)
			}
			if !p.AllowLoopback {
				return fmt.Errorf("mcp http: loopback address %q is blocked", addr)
			}
			return nil
		}
		if isUnconditionallyBlockedAddr(addr) {
			return fmt.Errorf("mcp http: link-local or reserved IP %q is blocked", addr)
		}
		if isPrivateLANAddr(addr) && !p.AllowPrivateLAN {
			return fmt.Errorf("mcp http: private LAN IP %q is blocked", addr)
		}
		return nil
	}
	if isLoopbackHost(host) {
		if isActiveControlPort(port, p.ActiveControlPorts) {
			return fmt.Errorf("mcp http: runner control port %s is blocked", port)
		}
		if !p.AllowLoopback {
			return fmt.Errorf("mcp http: loopback host %q is blocked", host)
		}
	}
	return nil
}

func newPinnedHTTPTransport(p ssrfPolicy, dialTimeout time.Duration) *http.Transport {
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	if dialTimeout <= 0 {
		dialTimeout = 30 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: 30 * time.Second,
	}
	// Disable ambient env proxies (HTTP_PROXY/HTTPS_PROXY) by default so they
	// cannot silently bypass our DNS-pinned SSRF dialer. Only enable a proxy
	// when explicitly configured in ssrfPolicy.HTTPProxy, and always bypass the
	// proxy for loopback MCP servers.
	tr.Proxy = nil
	var proxyHost, proxyPort string
	if p.HTTPProxy != "" {
		if pu, err := url.Parse(p.HTTPProxy); err == nil && pu.Scheme != "" && pu.Host != "" {
			proxyHost = normalizeHost(pu.Hostname())
			proxyPort = effectivePort(pu)
			proxyFn := http.ProxyURL(pu)
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if req != nil && req.URL != nil && isLoopbackHost(req.URL.Hostname()) {
					return nil, nil
				}
				return proxyFn(req)
			}
		}
	}
	if p.InsecureTLS {
		if tr.TLSClientConfig != nil {
			tr.TLSClientConfig = tr.TLSClientConfig.Clone()
		} else {
			tr.TLSClientConfig = &tls.Config{}
		}
		tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec
	}

	lookup := p.LookupIP
	if lookup == nil {
		lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}

	tr.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		isConfiguredProxy := proxyHost != "" && normalizeHost(host) == proxyHost && port == proxyPort
		dialPolicy := p
		if isConfiguredProxy {
			// Explicitly configured Settings.HTTPProxy may reside on loopback
			// (e.g. http://127.0.0.1:7890) or private LAN while still enforcing
			// cloud-metadata, unspecified, link-local, and runner control-port blocks.
			dialPolicy.AllowLoopback = true
			dialPolicy.AllowPrivateLAN = true
		}
		if err := validateHostLiteral(host, port, dialPolicy); err != nil {
			return nil, err
		}

		hostIsLoopback := isLoopbackHost(host) || isConfiguredProxy
		var candidates []netip.Addr
		if parsed, nonCanon, ok := parseNormalizedAddrWithKind(host); ok {
			if nonCanon {
				return nil, fmt.Errorf("mcp http: non-canonical IP address %q is blocked", host)
			}
			candidates = []netip.Addr{parsed}
		} else {
			resolved, rerr := lookup(dialCtx, host)
			if rerr != nil {
				return nil, rerr
			}
			if len(resolved) == 0 {
				return nil, fmt.Errorf("mcp http: host %q resolved to no IP addresses", host)
			}
			for _, ip := range resolved {
				candidates = append(candidates, ip.WithZone("").Unmap())
			}
		}

		var dialable []netip.Addr
		for _, ip := range candidates {
			if isCloudMetadataAddr(ip) {
				return nil, fmt.Errorf("mcp http: cloud metadata IP %s is blocked", ip)
			}
			if ip.IsUnspecified() {
				return nil, fmt.Errorf("mcp http: unspecified IP %s is blocked", ip)
			}
			if ip.IsLoopback() {
				if isActiveControlPort(port, dialPolicy.ActiveControlPorts) {
					return nil, fmt.Errorf("mcp http: runner control port %s is blocked", port)
				}
				// Prevent DNS rebinding: a public hostname resolving to loopback is
				// blocked even when AllowLoopback is true for explicit localhost URLs.
				if !dialPolicy.AllowLoopback || !hostIsLoopback {
					return nil, fmt.Errorf("mcp http: DNS rebinding or blocked loopback IP %s for host %q", ip, host)
				}
			} else if isUnconditionallyBlockedAddr(ip) {
				return nil, fmt.Errorf("mcp http: link-local or reserved IP %s for host %q is blocked", ip, host)
			} else if isPrivateLANAddr(ip) {
				if !dialPolicy.AllowPrivateLAN {
					return nil, fmt.Errorf("mcp http: private LAN IP %s for host %q is blocked", ip, host)
				}
			}
			dialable = append(dialable, ip)
		}

		var lastErr error
		for _, ip := range dialable {
			conn, derr := dialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("mcp http: no valid IP address for %q", host)
	}
	return tr
}

func makeCheckRedirect(p ssrfPolicy, stripHeaders map[string]bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("mcp http: too many redirects")
		}
		if _, err := validateTargetURL(req.URL.String(), p); err != nil {
			return err
		}
		if len(via) > 0 && via[len(via)-1].URL != nil {
			prev := via[len(via)-1].URL
			if strings.EqualFold(prev.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") && !p.AllowInsecureHTTP {
				return fmt.Errorf("mcp http: redirect downgrade from https to http blocked")
			}
			prevLoopback := isLoopbackHost(prev.Hostname())
			nextLoopback := isLoopbackHost(req.URL.Hostname())
			if !prevLoopback && nextLoopback {
				return fmt.Errorf("mcp http: redirect from external host %q to loopback %q blocked", prev.Host, req.URL.Host)
			}
			if prevLoopback && nextLoopback && effectivePort(prev) != effectivePort(req.URL) {
				return fmt.Errorf("mcp http: redirect switching loopback port from %q to %q blocked", prev.Host, req.URL.Host)
			}
			orig := via[0].URL
			if !sameOrigin(orig, req.URL) || !sameOrigin(prev, req.URL) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("Mcp-Session-Id")
				for name := range stripHeaders {
					req.Header.Del(name)
				}
			}
		}
		return nil
	}
}

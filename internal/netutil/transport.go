/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package netutil provides SSRF-hardened HTTP transports, redirect guards, URL
// validators, response-size caps, and URL sanitizers shared across registry
// resolution and image layer uploads.
package netutil

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultMaxRedirects is the maximum number of HTTP redirects followed by
	// SafeCheckRedirect when SafeTransportOptions.MaxRedirects is zero.
	DefaultMaxRedirects = 10

	defaultDialTimeout         = 10 * time.Second
	defaultKeepAlive           = 30 * time.Second
	defaultTLSHandshakeTimeout = 10 * time.Second

	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

var (
	defaultBlockedMetadataCIDRStrings = []string{
		"169.254.0.0/16",
		"100.100.100.200/32",
		"fd00:ec2::254/128",
	}
	defaultBlockedMetadataPrefixes = mustParsePrefixes(defaultBlockedMetadataCIDRStrings)

	// Unconditionally blocked special-purpose, transition, and reserved CIDRs
	// (RFC 1122, RFC 1112, RFC 2765, RFC 4291, RFC 6052, RFC 6890, RFC 8215).
	// Note: ::/96 overlaps ::1 (IPv6 loopback), which is checked separately by
	// the loopback policy so AllowLoopback / explicit [::1] allowlists work.
	defaultBlockedSpecialPrefixes = mustParsePrefixes([]string{
		"0.0.0.0/8",
		"192.0.0.0/24",
		"240.0.0.0/4",
		"64:ff9b::/96",
		"64:ff9b:1::/48",
		"2002::/16",
		"2001::/32",
		"100::/64",
		"::/96",
		"::ffff:0:0:0/96",
	})

	// Non-global IP ranges enforced with the same internal-host policy as
	// RFC 1918 / ULA private addresses. Note that 100.100.100.200/32 is matched
	// earlier in defaultBlockedMetadataPrefixes so it stays unconditionally blocked.
	additionalPrivatePrefixes = mustParsePrefixes([]string{
		"100.64.0.0/10",
		"198.18.0.0/15",
	})
)

func mustParsePrefixes(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, raw := range cidrs {
		out = append(out, netip.MustParsePrefix(raw))
	}
	return out
}

// DefaultBlockedMetadataCIDRs returns a copy of the cloud metadata CIDR blocks
// that are unconditionally blocked by NewSafeTransport and ValidateTargetURL.
func DefaultBlockedMetadataCIDRs() []string {
	return slices.Clone(defaultBlockedMetadataCIDRStrings)
}

// SafeTransportOptions configures SSRF protection, timeouts, and TLS settings
// for NewSafeTransport, SafeCheckRedirect, and ValidateTargetURL.
type SafeTransportOptions struct {
	// AllowedHosts lists primary target hosts (optionally host:port or wildcard
	// "*.domain") that are explicitly allowed even when using cluster-internal
	// DNS (*.svc, *.cluster.local, single-label) or resolving to RFC1918/ULA
	// private IPs. Explicit loopback entries (e.g. "127.0.0.1:5000", "localhost")
	// also permit loopback for that matching host/port. Cloud metadata IPs,
	// link-local, unspecified, multicast, and KUBERNETES_SERVICE_HOST remain
	// unconditionally blocked.
	AllowedHosts []string

	// AllowedInternalHosts lists additional internal hostnames or wildcards
	// (e.g. "*.corp.internal", "harbor.registry.svc") permitted to resolve to
	// RFC1918/ULA private IPs. Unlike AllowedHosts, it never implicitly enables
	// loopback.
	AllowedInternalHosts []string

	// AllowLoopback permits loopback hosts and IPs (127.0.0.0/8, ::1, localhost).
	// Intended for local tests against httptest servers.
	AllowLoopback bool

	// RequireHTTPS rejects plain http:// URLs in ValidateTargetURL and
	// SafeCheckRedirect.
	RequireHTTPS bool

	// MaxRedirects caps redirects in SafeCheckRedirect. Zero uses DefaultMaxRedirects.
	MaxRedirects int

	// TLSClientConfig optionally overrides the transport's TLS client config.
	TLSClientConfig *tls.Config

	// DialTimeout bounds TCP connection establishment. Zero defaults to 10s.
	DialTimeout time.Duration

	// KeepAlive configures TCP keep-alive probes. Zero defaults to 30s.
	KeepAlive time.Duration

	// TLSHandshakeTimeout bounds TLS handshakes. Zero defaults to 10s.
	TLSHandshakeTimeout time.Duration

	// ResponseHeaderTimeout optionally bounds waiting for response headers.
	// Zero leaves it unset (matching http.DefaultTransport for large uploads).
	ResponseHeaderTimeout time.Duration

	// ExtraBlockedCIDRs optionally specifies additional CIDR prefixes to block
	// unconditionally.
	ExtraBlockedCIDRs []string

	// LookupIPAddr optionally overrides DNS resolution (primarily for tests).
	// When nil, net.DefaultResolver.LookupIPAddr is used.
	LookupIPAddr func(ctx context.Context, host string) ([]net.IPAddr, error)
}

type hostPattern struct {
	host       string // lowercase, no trailing dot; ".suffix" when isWildcard
	port       string // optional; empty matches any port
	isWildcard bool
	isLoopback bool
}

func parseAllowedPatterns(rawList []string) []hostPattern {
	if len(rawList) == 0 {
		return nil
	}
	out := make([]hostPattern, 0, len(rawList))
	for _, raw := range rawList {
		if p, ok := parseHostPattern(raw); ok {
			out = append(out, p)
		}
	}
	return out
}

func parseHostPattern(raw string) (hostPattern, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return hostPattern{}, false
	}
	if _, after, ok := strings.Cut(s, "://"); ok {
		s = after
	}
	if before, _, ok := strings.Cut(s, "/"); ok {
		s = before
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return hostPattern{}, false
	}

	host, port := splitTargetHostPort(s)
	host = normalizeHost(host)
	if host == "" {
		return hostPattern{}, false
	}
	if strings.HasPrefix(host, "*.") {
		suffix := host[1:] // ".example.com"
		if len(suffix) <= 1 || strings.Contains(suffix, "*") || strings.HasPrefix(suffix, "..") {
			return hostPattern{}, false
		}
		return hostPattern{
			host:       suffix,
			port:       port,
			isWildcard: true,
		}, true
	}
	return hostPattern{
		host:       host,
		port:       port,
		isLoopback: isLoopbackNameOrIP(host),
	}, true
}

func (p hostPattern) matches(normHost, port string) bool {
	if p.port != "" && p.port != port {
		return false
	}
	if p.isWildcard {
		return len(normHost) > len(p.host) && strings.HasSuffix(normHost, p.host)
	}
	return normHost == p.host
}

func splitTargetHostPort(hostport string) (host, port string) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p
	}
	return strings.Trim(hostport, "[]"), ""
}

func normalizeHost(raw string) string {
	h := strings.ToLower(strings.TrimRight(strings.Trim(strings.TrimSpace(raw), "[]"), "."))
	if h == "" {
		return ""
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().String()
	}
	return h
}

func isLoopbackNameOrIP(normHost string) bool {
	if normHost == "localhost" || strings.HasSuffix(normHost, ".localhost") || normHost == "localhost.localdomain" {
		return true
	}
	if addr, err := netip.ParseAddr(normHost); err == nil && addr.Unmap().IsLoopback() {
		return true
	}
	return false
}

// IsLoopbackHost reports whether host (with or without :port) targets loopback
// (localhost, *.localhost, localhost.localdomain, 127.0.0.0/8, or ::1).
func IsLoopbackHost(host string) bool {
	h, _ := splitTargetHostPort(strings.TrimSpace(host))
	return isLoopbackNameOrIP(normalizeHost(h))
}

type targetChecker struct {
	allowedHosts    []hostPattern
	allowedInternal []hostPattern
	allowLoopback   bool
	requireHTTPS    bool
	k8sServiceIP    netip.Addr
	k8sServiceHost  string
	extraBlocked    []netip.Prefix
	configErr       error
}

func newTargetChecker(opts SafeTransportOptions) targetChecker {
	tc := targetChecker{
		allowedHosts:    parseAllowedPatterns(opts.AllowedHosts),
		allowedInternal: parseAllowedPatterns(opts.AllowedInternalHosts),
		allowLoopback:   opts.AllowLoopback,
		requireHTTPS:    opts.RequireHTTPS,
	}
	if rawK8s := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST")); rawK8s != "" {
		trimmed := strings.Trim(rawK8s, "[]")
		if addr, err := netip.ParseAddr(trimmed); err == nil {
			tc.k8sServiceIP = addr.Unmap()
		} else if normHost := normalizeHost(trimmed); normHost != "" {
			tc.k8sServiceHost = normHost
		}
	}
	for _, rawCIDR := range opts.ExtraBlockedCIDRs {
		p, err := parseBlockedPrefixOrIP(rawCIDR)
		if err != nil {
			tc.configErr = err
			break
		}
		tc.extraBlocked = append(tc.extraBlocked, p)
	}
	return tc
}

func parseBlockedPrefixOrIP(raw string) (netip.Prefix, error) {
	entry := strings.TrimSpace(raw)
	if entry == "" {
		return netip.Prefix{}, fmt.Errorf("invalid ExtraBlockedCIDRs entry %q: empty CIDR or IP", raw)
	}
	if p, err := netip.ParsePrefix(entry); err == nil {
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		return p.Masked(), nil
	}
	if addr, err := netip.ParseAddr(strings.Trim(entry, "[]")); err == nil && addr.Zone() == "" {
		addr = addr.Unmap()
		return netip.PrefixFrom(addr, addr.BitLen()), nil
	}
	return netip.Prefix{}, fmt.Errorf("invalid ExtraBlockedCIDRs entry %q: must be a valid CIDR prefix or IP address", raw)
}

func (c targetChecker) matchAllowance(normHost, port string) (allowedInternal, allowedLoopback bool) {
	for _, p := range c.allowedHosts {
		if p.matches(normHost, port) {
			return true, p.isLoopback
		}
	}
	for _, p := range c.allowedInternal {
		if p.matches(normHost, port) {
			return true, false
		}
	}
	return false, false
}

func isAlwaysBlockedHost(normHost string) bool {
	switch normHost {
	case "metadata",
		"metadata.google.internal",
		"metadata.goog",
		"kubernetes",
		"kubernetes.default",
		"kubernetes.default.svc",
		"kubernetes.default.svc.cluster.local":
		return true
	default:
		return false
	}
}

func (c targetChecker) validateHost(host, port string) error {
	if c.configErr != nil {
		return c.configErr
	}
	norm := normalizeHost(host)
	if norm == "" {
		return errors.New("empty host")
	}
	if isAlwaysBlockedHost(norm) || (c.k8sServiceHost != "" && norm == c.k8sServiceHost) {
		return fmt.Errorf("host %q targets a forbidden metadata or cluster-control endpoint", host)
	}
	if addr, err := netip.ParseAddr(norm); err == nil {
		return c.validateAddr(addr, norm, port)
	}

	allowedInternal, allowedLoopback := c.matchAllowance(norm, port)
	if isLoopbackNameOrIP(norm) {
		if !c.allowLoopback && !allowedLoopback {
			return fmt.Errorf("host %q targets loopback", host)
		}
		return nil
	}
	if allowedInternal {
		return nil
	}
	if !strings.Contains(norm, ".") {
		return fmt.Errorf("single-label internal host %q is forbidden", host)
	}
	if isObfuscatedNumericHost(norm) {
		return fmt.Errorf("non-canonical numeric host %q is forbidden", host)
	}
	if strings.HasSuffix(norm, ".svc") ||
		strings.HasSuffix(norm, ".svc.cluster.local") ||
		strings.HasSuffix(norm, ".cluster.local") ||
		strings.HasSuffix(norm, ".internal") {
		return fmt.Errorf("cluster-internal or internal host %q is forbidden", host)
	}
	return nil
}

// isObfuscatedNumericHost catches legacy inet_aton forms such as "127.1",
// "0177.0.0.1", "0x7f.0.0.1", or "169.254.43518" that fail strict netip parsing
// but may still be interpreted as IPv4 by some resolvers. Valid DNS TLDs are
// never purely numeric or 0x-hex.
func isObfuscatedNumericHost(norm string) bool {
	idx := strings.LastIndex(norm, ".")
	if idx < 0 || idx+1 >= len(norm) {
		return false
	}
	tld := norm[idx+1:]
	if strings.HasPrefix(tld, "0x") && len(tld) > 2 && isAllHex(tld[2:]) {
		return true
	}
	return isAllDigits(tld)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isAllHex(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isPrivateAddr(addr netip.Addr) bool {
	if addr.IsPrivate() {
		return true
	}
	for _, prefix := range additionalPrivatePrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func (c targetChecker) validateAddr(addr netip.Addr, normHost, port string) error {
	if c.configErr != nil {
		return c.configErr
	}
	if !addr.IsValid() {
		return errors.New("invalid IP address")
	}
	if addr.Zone() != "" {
		return fmt.Errorf("IP %s with zone identifier is forbidden", addr)
	}
	addr = addr.Unmap()
	for _, prefix := range defaultBlockedMetadataPrefixes {
		if prefix.Contains(addr) {
			return fmt.Errorf("IP %s targets a blocked cloud metadata CIDR (%s)", addr, prefix)
		}
	}
	for _, prefix := range c.extraBlocked {
		if prefix.Contains(addr) {
			return fmt.Errorf("IP %s targets a blocked CIDR (%s)", addr, prefix)
		}
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
		return fmt.Errorf("IP %s is link-local, multicast, or unspecified", addr)
	}
	if c.k8sServiceIP.IsValid() && addr == c.k8sServiceIP {
		return fmt.Errorf("IP %s targets the Kubernetes API server", addr)
	}
	if !addr.IsLoopback() {
		for _, prefix := range defaultBlockedSpecialPrefixes {
			if prefix.Contains(addr) {
				return fmt.Errorf("IP %s targets a blocked special-purpose CIDR (%s)", addr, prefix)
			}
		}
	}

	allowedInternal, allowedLoopback := c.matchAllowance(normHost, port)
	if addr.IsLoopback() {
		if !c.allowLoopback && !allowedLoopback {
			return fmt.Errorf("IP %s targets loopback", addr)
		}
		return nil
	}
	if isPrivateAddr(addr) && !allowedInternal {
		return fmt.Errorf("private IP %s is forbidden for unlisted host %q", addr, normHost)
	}
	return nil
}

// NewSafeTransport constructs an *http.Transport whose DialContext enforces
// SSRF protections against cloud metadata endpoints, link-local/unspecified
// addresses, special-purpose/NAT64 ranges, the Kubernetes API server,
// unauthorized loopback, cluster-internal DNS names, and RFC1918/ULA/CGNAT
// private IPs on unlisted hosts. Resolved IPs are pinned directly to the dialer
// to prevent DNS rebinding TOCTOU races, and ambient HTTP_PROXY/HTTPS_PROXY
// environment variables are disabled so proxies cannot bypass IP validation.
func NewSafeTransport(opts SafeTransportOptions) *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = defaultTLSHandshakeTimeout
	}
	base.TLSHandshakeTimeout = tlsTimeout
	if opts.ResponseHeaderTimeout > 0 {
		base.ResponseHeaderTimeout = opts.ResponseHeaderTimeout
	} else {
		base.ResponseHeaderTimeout = 30 * time.Second
	}
	if opts.TLSClientConfig != nil {
		base.TLSClientConfig = opts.TLSClientConfig.Clone()
	}

	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	keepAlive := opts.KeepAlive
	if keepAlive <= 0 {
		keepAlive = defaultKeepAlive
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: keepAlive}
	lookup := opts.LookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	checker := newTargetChecker(opts)

	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if checker.configErr != nil {
			return nil, checker.configErr
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
		}
		if err := checker.validateHost(host, port); err != nil {
			return nil, err
		}
		norm := normalizeHost(host)
		if ipLiteral, parseErr := netip.ParseAddr(norm); parseErr == nil {
			return dialer.DialContext(ctx, network, net.JoinHostPort(ipLiteral.Unmap().String(), port))
		}

		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for host %q", host)
		}
		// Validate every resolved IP before dialing any of them so a mixed
		// DNS response containing a forbidden address is rejected outright.
		validated := make([]netip.Addr, 0, len(ips))
		for _, ipAddr := range ips {
			parsed, ok := netip.AddrFromSlice(ipAddr.IP)
			if !ok {
				return nil, fmt.Errorf("host %q resolved to invalid IP %q", host, ipAddr.IP.String())
			}
			if err := checker.validateAddr(parsed, norm, port); err != nil {
				return nil, fmt.Errorf("host %q resolved to forbidden address: %w", host, err)
			}
			validated = append(validated, parsed.Unmap())
		}

		// Pin the already-validated IP directly to prevent DNS rebinding TOCTOU.
		var lastErr error
		for _, ip := range validated {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, lastErr
	}
	return base
}

// NewSafeRoundTripper wraps NewSafeTransport in an http.RoundTripper that
// validates every outgoing request URL (including redirect targets when a
// third-party library constructs its own http.Client without CheckRedirect),
// blocks HTTPS-to-HTTP downgrades, and strips sensitive headers on cross-origin
// redirects.
func NewSafeRoundTripper(opts SafeTransportOptions) http.RoundTripper {
	maxRedir := opts.MaxRedirects
	if maxRedir <= 0 {
		maxRedir = DefaultMaxRedirects
	}
	return &safeRoundTripper{
		base:         NewSafeTransport(opts),
		checker:      newTargetChecker(opts),
		maxRedirects: maxRedir,
	}
}

type safeRoundTripper struct {
	base         *http.Transport
	checker      targetChecker
	maxRedirects int
}

func (t *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("request URL is required")
	}
	if err := t.checker.validateURL(req.URL.String()); err != nil {
		return nil, err
	}
	outReq := req
	if req.Response != nil && req.Response.Request != nil && req.Response.Request.URL != nil {
		hops := 0
		var initialURL *url.URL
		for prev := req.Response; prev != nil && prev.Request != nil; prev = prev.Request.Response {
			hops++
			if prev.Request.URL != nil {
				initialURL = prev.Request.URL
			}
			if hops > t.maxRedirects {
				return nil, fmt.Errorf("stopped after %d redirects", t.maxRedirects)
			}
		}
		prevURL := req.Response.Request.URL
		if strings.EqualFold(prevURL.Scheme, schemeHTTPS) && !strings.EqualFold(req.URL.Scheme, schemeHTTPS) {
			return nil, fmt.Errorf("redirect to %q downgrades https to %s", SanitizeURL(req.URL.String()), req.URL.Scheme)
		}
		if !sameOrigin(req.URL, prevURL) || (initialURL != nil && !sameOrigin(req.URL, initialURL)) {
			cloned := req.Clone(req.Context())
			cloned.Header.Del("Authorization")
			cloned.Header.Del("Cookie")
			cloned.Header.Del("Proxy-Authorization")
			outReq = cloned
		}
	}
	return t.base.RoundTrip(outReq)
}

// CloseIdleConnections forwards idle connection cleanup to the underlying transport.
func (t *safeRoundTripper) CloseIdleConnections() {
	if t.base != nil {
		t.base.CloseIdleConnections()
	}
}

// ValidateTargetURL validates rawURL's scheme, host, and (when literal) IP
// address against opts without performing network I/O. Error messages always
// redact URL credentials and query strings via SanitizeURL.
func ValidateTargetURL(rawURL string, opts SafeTransportOptions) error {
	checker := newTargetChecker(opts)
	return checker.validateURL(rawURL)
}

func (c targetChecker) validateURL(rawURL string) error {
	if c.configErr != nil {
		return c.configErr
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", SanitizeURL(rawURL), err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != schemeHTTP && scheme != schemeHTTPS {
		return fmt.Errorf("URL %q scheme %q is not allowed", SanitizeURL(rawURL), parsed.Scheme)
	}
	if c.requireHTTPS && scheme != schemeHTTPS {
		return fmt.Errorf("URL %q must use https", SanitizeURL(rawURL))
	}
	host := parsed.Hostname()
	if host == "" {
		return fmt.Errorf("URL %q has an empty host", SanitizeURL(rawURL))
	}
	port := parsed.Port()
	if port == "" {
		if scheme == schemeHTTPS {
			port = "443"
		} else {
			port = "80"
		}
	}
	if err := c.validateHost(host, port); err != nil {
		return fmt.Errorf("URL %q rejected: %w", SanitizeURL(rawURL), err)
	}
	return nil
}

// SafeCheckRedirect returns an http.Client CheckRedirect callback that enforces
// a redirect hop limit, blocks HTTPS-to-HTTP downgrades, validates each target
// URL against opts, and strips Authorization, Cookie, and Proxy-Authorization
// headers whenever a redirect crosses origins.
func SafeCheckRedirect(opts SafeTransportOptions) func(req *http.Request, via []*http.Request) error {
	maxRedirects := opts.MaxRedirects
	if maxRedirects <= 0 {
		maxRedirects = DefaultMaxRedirects
	}
	checker := newTargetChecker(opts)

	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", len(via))
		}
		if len(via) > 0 {
			prev := via[len(via)-1]
			if strings.EqualFold(prev.URL.Scheme, schemeHTTPS) && !strings.EqualFold(req.URL.Scheme, schemeHTTPS) {
				return fmt.Errorf("redirect to %q downgrades https to %s", SanitizeURL(req.URL.String()), req.URL.Scheme)
			}
		}
		if err := checker.validateURL(req.URL.String()); err != nil {
			return err
		}
		if len(via) > 0 && (!sameOrigin(req.URL, via[0].URL) || !sameOrigin(req.URL, via[len(via)-1].URL)) {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.Header.Del("Proxy-Authorization")
		}
		return nil
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && normalizedOriginHostPort(a) == normalizedOriginHostPort(b)
}

func normalizedOriginHostPort(u *url.URL) string {
	host := normalizeHost(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case schemeHTTPS:
			port = "443"
		case schemeHTTP:
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

// SanitizeURL strips embedded User info, RawQuery, Fragment, and ASCII control
// characters from rawURL so presigned S3/GCS/OSS query credentials, basic-auth
// passwords (including protocol-relative and schemeless forms), and log-injection
// payloads are never leaked into error messages, logs, or /dev/termination-log.
func SanitizeURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") && !strings.HasPrefix(trimmed, "/") {
		return sanitizeMalformedURL(trimmed)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return sanitizeMalformedURL(trimmed)
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return stripASCIIControl(parsed.String())
}

func sanitizeMalformedURL(s string) string {
	if before, _, ok := strings.Cut(s, "#"); ok {
		s = before
	}
	if before, _, ok := strings.Cut(s, "?"); ok {
		s = before
	}
	s = strings.TrimSpace(stripASCIIControl(s))
	if s == "" {
		return ""
	}
	switch {
	case strings.Contains(s, "://"):
		scheme, rest, _ := strings.Cut(s, "://")
		return scheme + "://" + stripAuthorityUserinfo(rest)
	case strings.HasPrefix(s, "//"):
		return "//" + stripAuthorityUserinfo(s[2:])
	case strings.HasPrefix(s, "/"):
		return s
	default:
		return stripAuthorityUserinfo(s)
	}
}

func stripAuthorityUserinfo(rest string) string {
	authority, pathPart, hasPath := strings.Cut(rest, "/")
	if idx := strings.LastIndex(authority, "@"); idx >= 0 {
		authority = authority[idx+1:]
	}
	if hasPath {
		return authority + "/" + pathPart
	}
	return authority
}

func stripASCIIControl(s string) string {
	hasCtrl := false
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			hasCtrl = true
			break
		}
	}
	if !hasCtrl {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// NewCappedTransport wraps base so any single HTTP response body larger than
// maxBytes is rejected immediately (via Content-Length when known, and via a
// bounded io.ReadCloser for chunked/streaming bodies). If maxBytes <= 0, base
// is returned unchanged.
func NewCappedTransport(base http.RoundTripper, maxBytes int64) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if maxBytes <= 0 {
		return base
	}
	return &cappedResponseTransport{base: base, limit: maxBytes}
}

type cappedResponseTransport struct {
	base  http.RoundTripper
	limit int64
}

func (t *cappedResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	if req.Method != http.MethodHead && resp.ContentLength > t.limit {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("response size %d exceeds maximum allowed %d bytes", resp.ContentLength, t.limit)
	}
	resp.Body = &limitedReadCloser{
		ReadCloser: resp.Body,
		remaining:  t.limit,
		limit:      t.limit,
	}
	return resp, nil
}

type limitedReadCloser struct {
	io.ReadCloser
	remaining int64
	limit     int64
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		var extra [1]byte
		n, err := l.ReadCloser.Read(extra[:])
		if n > 0 {
			return 0, fmt.Errorf("response body exceeds maximum allowed %d bytes", l.limit)
		}
		return 0, err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.ReadCloser.Read(p)
	l.remaining -= int64(n)
	return n, err
}

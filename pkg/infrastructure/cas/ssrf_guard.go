package cas

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mathmach/gpu-grid-worker/pkg/domain/derr"
)

const maxHTTPRedirectHops = 10

type ssrfOriginCtxKey struct{}

var (
	ipv4CompatibleIPv6Prefix  = netip.MustParsePrefix("::/96")
	alwaysBlockedSSRFPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("2002::/16"),
	}
)

type SSRFPolicy struct {
	AllowLocal            bool
	AllowedLocalHosts     []string
	RequireHTTPS          bool
	DialTimeout           time.Duration
	KeepAlive             time.Duration
	MaxIdleConns          int
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	LookupNetIP           func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (p SSRFPolicy) allowsHost(cleanHost string) bool {
	if p.AllowLocal {
		return true
	}
	if cleanHost == "" {
		return false
	}
	for _, allowed := range p.AllowedLocalHosts {
		if normalizePolicyHost(allowed) == cleanHost {
			return true
		}
	}
	return false
}

func WithSSRFOriginLocal(ctx context.Context, originLocal bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, ssrfOriginCtxKey{}, originLocal)
}

func ssrfOriginLocalFromContext(ctx context.Context) (bool, bool) {
	if ctx == nil {
		return false, false
	}
	v, ok := ctx.Value(ssrfOriginCtxKey{}).(bool)
	return v, ok
}

type safeRoundTripper struct {
	base                   http.RoundTripper
	inferOriginFromRequest bool
	rejectErr              error
}

func (rt *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, derr.New(derr.CodeValidation, 400, "invalid HTTP request", nil)
	}
	if rt.rejectErr != nil {
		return nil, rt.rejectErr
	}
	ctx := req.Context()
	if rt.inferOriginFromRequest {
		if _, ok := ssrfOriginLocalFromContext(ctx); !ok {
			ctx = WithSSRFOriginLocal(ctx, IsLocalOriginHost(req.URL.Hostname()))
			req = req.WithContext(ctx)
		}
	}
	return rt.base.RoundTrip(req)
}

func NewSSRFHardenedDialContext(policy SSRFPolicy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialTimeout := policy.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 15 * time.Second
	}
	keepAlive := policy.KeepAlive
	if keepAlive <= 0 {
		keepAlive = 30 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   dialTimeout,
		KeepAlive: keepAlive,
	}
	return makeSafeDialContext(dialer, policy)
}

func NewSSRFHardenedTransport(policy SSRFPolicy) *http.Transport {
	maxIdle := policy.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 64
	}
	tlsTimeout := policy.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = 15 * time.Second
	}
	respTimeout := policy.ResponseHeaderTimeout
	if respTimeout <= 0 {
		respTimeout = 30 * time.Second
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           NewSSRFHardenedDialContext(policy),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          maxIdle,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: respTimeout,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
}

func newSafeTransport() *http.Transport {
	return NewSSRFHardenedTransport(SSRFPolicy{})
}

func newSafeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     &safeRoundTripper{base: newSafeTransport(), inferOriginFromRequest: true},
		CheckRedirect: CheckSafeRedirect,
	}
}

func wrapSafeHTTPClient(client *http.Client, defaultTimeout time.Duration) *http.Client {
	if client == nil {
		return newSafeHTTPClient(defaultTimeout)
	}
	cloned := *client
	cloned.Transport = wrapSafeRoundTripper(client.Transport)
	prevRedirect := client.CheckRedirect
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := CheckSafeRedirect(req, via); err != nil {
			return err
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}
	return &cloned
}

func wrapSafeRoundTripper(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		return &safeRoundTripper{base: newSafeTransport()}
	}
	if existing, ok := rt.(*safeRoundTripper); ok {
		return existing
	}
	if tr, ok := rt.(*http.Transport); ok {
		trClone := tr.Clone()
		trClone.Proxy = nil
		trClone.DialContext = NewSSRFHardenedDialContext(SSRFPolicy{})
		trClone.DialTLSContext = nil
		trClone.DialTLS = nil
		trClone.Dial = nil
		trClone.TLSClientConfig = hardenTLSMinVersion(trClone.TLSClientConfig)
		return &safeRoundTripper{base: trClone}
	}
	return &safeRoundTripper{rejectErr: derr.New(derr.CodeValidation, 400, "unpinned custom HTTP transport is forbidden", nil)}
}

func hardenTLSMinVersion(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		return &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if cfg.MinVersion >= tls.VersionTLS12 {
		return cfg
	}
	cloned := cfg.Clone()
	cloned.MinVersion = tls.VersionTLS12
	return cloned
}

func ValidateFetchURL(ctx context.Context, rawURL string) (context.Context, *url.URL, error) {
	parsed, err := validateInitialDownloadURLWithScheme(rawURL, false)
	if err != nil {
		return ctx, nil, err
	}
	return WithSSRFOriginLocal(ctx, IsLocalOriginHost(parsed.Hostname())), parsed, nil
}

func ValidateExternalFetchURL(ctx context.Context, rawURL string, policy SSRFPolicy) (context.Context, *url.URL, error) {
	parsed, err := validateInitialDownloadURLWithScheme(rawURL, policy.RequireHTTPS)
	if err != nil {
		return ctx, nil, err
	}
	host := normalizeSSRFHost(parsed.Hostname())
	allowLocal := policy.allowsHost(host)
	if ip, ipErr := parseNormalizedAddr(host); ipErr == nil {
		if IsBlockedSSRFAddr(ip, allowLocal) {
			return ctx, nil, derr.New(derr.CodeValidation, 400, "download URL points to a restricted network address", nil)
		}
	} else if !allowLocal && isBlockedPrivateHostname(host) {
		return ctx, nil, derr.New(derr.CodeValidation, 400, "download URL targets a restricted local or internal host", nil)
	}
	return WithSSRFOriginLocal(ctx, allowLocal), parsed, nil
}

func validateInitialDownloadURLWithScheme(rawURL string, requireHTTPS bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, derr.New(derr.CodeValidation, 400, "download URL is required", nil)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil || parsed.User != nil {
		return nil, derr.New(derr.CodeValidation, 400, "invalid download URL", nil)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && (requireHTTPS || scheme != "http") {
		return nil, derr.New(derr.CodeValidation, 400, "unsupported download URL scheme", nil)
	}
	host := normalizeSSRFHost(parsed.Hostname())
	if host == "" {
		return nil, derr.New(derr.CodeValidation, 400, "download URL host is required", nil)
	}
	if isAlwaysBlockedHostname(host) {
		return nil, derr.New(derr.CodeValidation, 400, "download URL targets a restricted metadata host", nil)
	}
	if ip, ipErr := parseNormalizedAddr(host); ipErr == nil && isAlwaysBlockedAddr(ip) {
		return nil, derr.New(derr.CodeValidation, 400, "download URL points to a restricted network address", nil)
	}
	return parsed, nil
}

func CheckSafeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxHTTPRedirectHops {
		return errors.New("stopped after maximum allowed redirects")
	}
	if req == nil || req.URL == nil || req.URL.User != nil {
		return derr.New(derr.CodeValidation, 400, "invalid redirect URL", nil)
	}
	nextScheme := strings.ToLower(req.URL.Scheme)
	if nextScheme != "http" && nextScheme != "https" {
		return derr.New(derr.CodeValidation, 400, "unsupported redirect scheme", nil)
	}
	prev := via[len(via)-1]
	if strings.EqualFold(prev.URL.Scheme, "https") && nextScheme != "https" {
		return derr.New(derr.CodeValidation, 400, "redirect scheme downgrade from https to http is forbidden", nil)
	}
	if !sameURLOrigin(prev.URL, req.URL) {
		req.Header.Del("Authorization")
		req.Header.Del("Cookie")
	}
	originLocal := IsLocalOriginHost(via[0].URL.Hostname())
	*req = *req.WithContext(WithSSRFOriginLocal(req.Context(), originLocal))
	return validateRedirectDestination(via[0].URL, req.URL)
}

func validateRedirectDestination(originURL, nextURL *url.URL) error {
	nextHost := normalizeSSRFHost(nextURL.Hostname())
	if nextHost == "" {
		return derr.New(derr.CodeValidation, 400, "redirect target host is empty", nil)
	}
	if isAlwaysBlockedHostname(nextHost) {
		return derr.New(derr.CodeValidation, 400, "redirect to restricted metadata host is forbidden", nil)
	}
	originLocal := IsLocalOriginHost(originURL.Hostname())
	if ip, err := parseNormalizedAddr(nextHost); err == nil {
		if isAlwaysBlockedAddr(ip) {
			return derr.New(derr.CodeValidation, 400, "redirect to restricted address is forbidden", nil)
		}
		if (ip.IsLoopback() || ip.IsPrivate()) && !originLocal {
			return derr.New(derr.CodeValidation, 400, "redirect from public host to private or loopback address is forbidden", nil)
		}
		return nil
	}
	if isBlockedPrivateHostname(nextHost) && !originLocal {
		return derr.New(derr.CodeValidation, 400, "redirect from public host to local or internal host is forbidden", nil)
	}
	return nil
}

func makeSafeDialContext(dialer *net.Dialer, policy SSRFPolicy) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		portNum, err := strconv.Atoi(portStr)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, fmt.Errorf("invalid port %q", portStr)
		}
		ips, err := ResolveSafeDialAddrs(ctx, host, policy)
		if err != nil {
			return nil, err
		}
		return dialResolvedAddrs(ctx, dialer, network, ips, uint16(portNum))
	}
}

func dialResolvedAddrs(ctx context.Context, dialer *net.Dialer, network string, ips []netip.Addr, port uint16) (net.Conn, error) {
	var lastErr error
	for _, ip := range ips {
		target := netip.AddrPortFrom(ip, port).String()
		conn, dialErr := dialer.DialContext(ctx, network, target)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("no valid IP addresses resolved for host")
}

func ResolveSafeDialAddrs(ctx context.Context, host string, policy SSRFPolicy) ([]netip.Addr, error) {
	clean := normalizePolicyHost(host)
	if clean == "" {
		return nil, derr.New(derr.CodeValidation, 400, "dial host is required", nil)
	}
	if isAlwaysBlockedHostname(clean) {
		return nil, derr.New(derr.CodeValidation, 400, "dial to restricted metadata host is forbidden", nil)
	}
	allowPrivate := effectiveAllowPrivate(ctx, clean, policy)
	if ip, err := parseNormalizedAddr(clean); err == nil {
		if IsBlockedSSRFAddr(ip, allowPrivate) {
			return nil, derr.New(derr.CodeValidation, 400, "dial to restricted IP literal is forbidden", nil)
		}
		return []netip.Addr{ip}, nil
	}
	if !allowPrivate && isBlockedPrivateHostname(clean) {
		return nil, derr.New(derr.CodeValidation, 400, "dial to restricted local or internal hostname is forbidden", nil)
	}
	return resolveAndFilterDialIPs(ctx, clean, allowPrivate, policy.LookupNetIP)
}

func effectiveAllowPrivate(ctx context.Context, cleanHost string, policy SSRFPolicy) bool {
	if policy.allowsHost(cleanHost) {
		return true
	}
	originLocal, hasOrigin := ssrfOriginLocalFromContext(ctx)
	return hasOrigin && originLocal
}

func resolveAndFilterDialIPs(
	ctx context.Context,
	clean string,
	allowPrivate bool,
	lookup func(context.Context, string, string) ([]netip.Addr, error),
) ([]netip.Addr, error) {
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	resolved, err := lookup(ctx, "ip", clean)
	if err != nil {
		return nil, err
	}
	valid := make([]netip.Addr, 0, len(resolved))
	for _, raw := range resolved {
		ip := raw.Unmap()
		if err := validateResolvedDialIP(ip, allowPrivate); err != nil {
			return nil, err
		}
		valid = append(valid, ip)
	}
	if len(valid) == 0 {
		return nil, errors.New("host resolved to zero usable IP addresses")
	}
	return valid, nil
}

func validateResolvedDialIP(ip netip.Addr, allowPrivate bool) error {
	if isAlwaysBlockedAddr(ip) {
		return derr.New(derr.CodeValidation, 400, "DNS resolved to restricted network address", nil)
	}
	if ip.IsLoopback() && !allowPrivate {
		return derr.New(derr.CodeValidation, 400, "DNS rebinding to loopback address is forbidden", nil)
	}
	if ip.IsPrivate() && !allowPrivate {
		return derr.New(derr.CodeValidation, 400, "DNS rebinding to private network address is forbidden", nil)
	}
	return nil
}

func IsBlockedSSRFAddr(ip netip.Addr, allowLocal bool) bool {
	unmapped := ip.Unmap()
	if isAlwaysBlockedAddr(unmapped) {
		return true
	}
	return !allowLocal && (unmapped.IsLoopback() || unmapped.IsPrivate())
}

func parseNormalizedAddr(host string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return netip.Addr{}, err
	}
	return ip.Unmap(), nil
}

func isAlwaysBlockedAddr(ip netip.Addr) bool {
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return true
	}
	if ip.Is6() && !ip.IsLoopback() && ipv4CompatibleIPv6Prefix.Contains(ip) {
		return true
	}
	for _, pfx := range alwaysBlockedSSRFPrefixes {
		if pfx.Contains(ip) {
			return true
		}
	}
	return false
}

func normalizeSSRFHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func normalizePolicyHost(raw string) string {
	clean := normalizeSSRFHost(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(raw), "]"), "["))
	if ip, err := netip.ParseAddr(clean); err == nil {
		return ip.Unmap().String()
	}
	return clean
}

func isAlwaysBlockedHostname(host string) bool {
	return normalizeSSRFHost(host) == "metadata.google.internal"
}

func isLocalHostname(host string) bool {
	h := normalizeSSRFHost(host)
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func isBlockedPrivateHostname(host string) bool {
	h := normalizeSSRFHost(host)
	return h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".local")
}

func IsLocalOriginHost(host string) bool {
	if isLocalHostname(host) {
		return true
	}
	ip, err := parseNormalizedAddr(normalizeSSRFHost(host))
	if err != nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

func sameURLOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		normalizeSSRFHost(a.Hostname()) == normalizeSSRFHost(b.Hostname()) &&
		effectiveURLPort(a) == effectiveURLPort(b)
}

func effectiveURLPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

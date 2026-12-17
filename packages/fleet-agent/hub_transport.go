package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// hubRoute describes one outbound path to the Fleet Hub (direct or via a proxy).
type hubRoute struct {
	proxyURL *url.URL
	source   string // "direct", "config", "env", "system"
}

func (r hubRoute) isDirect() bool {
	return r.proxyURL == nil
}

func (r hubRoute) key() string {
	if r.proxyURL == nil {
		return "direct"
	}
	return r.proxyURL.String()
}

// label returns a safe, credential-redacted description for logs and status UI.
func (r hubRoute) label() string {
	if r.proxyURL == nil {
		return "direct"
	}
	redacted := *r.proxyURL
	redacted.User = nil
	if r.source != "" && r.source != "direct" {
		return fmt.Sprintf("proxy (%s via %s)", redacted.String(), r.source)
	}
	return fmt.Sprintf("proxy (%s)", redacted.String())
}

// parseProxyURL parses a proxy URL from env, config, or OS settings.
// Normalizes curl-style "socks5h://" to Go's native "socks5://" (Go's stdlib
// SOCKS5 dialer already sends hostnames for remote DNS resolution) and adds an
// "http://" scheme for bare "host:port" values (common in Windows Registry).
func parseProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty proxy url")
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "socks5h://"):
		s = "socks5://" + s[len("socks5h://"):]
	case strings.HasPrefix(lower, "socks://"):
		s = "socks5://" + s[len("socks://"):]
	case !strings.Contains(s, "://"):
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https", "socks5":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("missing proxy host in %q", raw)
	}
	return u, nil
}

func normalizeTargetHTTPURL(raw string) *url.URL {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil
	}
	switch strings.ToLower(u.Scheme) {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	return u
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

// noProxyMatches evaluates NO_PROXY / no_proxy dynamically (unlike Go stdlib's
// sync.Once-cached http.ProxyFromEnvironment).
func noProxyMatches(target *url.URL, noProxy string) bool {
	if target == nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	if host == "" {
		return false
	}
	if isLoopbackHost(host) {
		return true
	}
	if strings.TrimSpace(noProxy) == "" {
		return false
	}
	targetPort := target.Port()
	if targetPort == "" {
		if strings.EqualFold(target.Scheme, "https") {
			targetPort = "443"
		} else {
			targetPort = "80"
		}
	}
	targetIP := net.ParseIP(host)
	for _, entry := range strings.Split(noProxy, ",") {
		p := strings.ToLower(strings.TrimSpace(entry))
		if p == "" {
			continue
		}
		if p == "*" {
			return true
		}
		if targetIP != nil && strings.Contains(p, "/") {
			if _, cidr, err := net.ParseCIDR(p); err == nil && cidr.Contains(targetIP) {
				return true
			}
		}
		pHost, pPort, err := net.SplitHostPort(p)
		if err == nil {
			if pPort != targetPort {
				continue
			}
			p = pHost
		}
		p = strings.TrimPrefix(p, ".")
		if p == "" {
			continue
		}
		if host == p || strings.HasSuffix(host, "."+p) {
			return true
		}
	}
	return false
}

// resolveEnvProxyRoutes reads proxy environment variables live on every call so
// toggling or changing proxy env vars takes effect without restarting the daemon.
func resolveEnvProxyRoutes(target *url.URL) []hubRoute {
	if target == nil {
		return nil
	}
	noProxy := firstNonEmpty(os.Getenv("NO_PROXY"), os.Getenv("no_proxy"))
	if noProxyMatches(target, noProxy) {
		return nil
	}
	var envKeys []string
	if strings.EqualFold(target.Scheme, "https") {
		envKeys = []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"}
	} else {
		envKeys = []string{"HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"}
	}
	return collectUniqueProxyRoutes("env", envKeys)
}

func collectUniqueProxyRoutes(source string, envKeys []string) []hubRoute {
	var out []hubRoute
	seen := map[string]bool{}
	for _, k := range envKeys {
		raw := strings.TrimSpace(os.Getenv(k))
		if raw == "" {
			continue
		}
		u, err := parseProxyURL(raw)
		if err != nil {
			continue
		}
		key := u.String()
		if !seen[key] {
			seen[key] = true
			out = append(out, hubRoute{proxyURL: u, source: source})
		}
	}
	return out
}

func appendUniqueRoutes(dst []hubRoute, items ...hubRoute) []hubRoute {
	seen := make(map[string]bool, len(dst)+len(items))
	for _, r := range dst {
		seen[r.key()] = true
	}
	for _, r := range items {
		k := r.key()
		if !seen[k] {
			seen[k] = true
			dst = append(dst, r)
		}
	}
	return dst
}

// resolveHubRoutes returns the ordered list of routes to attempt when connecting
// to targetWSS.
//
// Supported proxyMode values (via FLEET_PROXY or config.json "proxy"):
//   - "" or "auto" (default): direct-first, failover to live env/OS proxies.
//   - "direct" / "none" / "off": force direct only (never use proxies).
//   - "system" / "env": discovered env/OS proxies first, failover to direct.
//   - Explicit URL (http://, https://, socks5://, socks5h://, host:port):
//     use that proxy only.
//
// If stickyKey matches one of the live candidates, it is promoted to index 0 so
// subsequent reconnects avoid paying a wasted failure timeout on the other route.
func resolveHubRoutes(targetWSS, proxyMode, stickyKey string) []hubRoute {
	return resolveHubRoutesWithDiscovery(targetWSS, proxyMode, stickyKey, resolveEnvProxyRoutes, discoverSystemProxyRoutes)
}

func resolveHubRoutesWithDiscovery(
	targetWSS, proxyMode, stickyKey string,
	envFn func(*url.URL) []hubRoute,
	sysFn func(*url.URL) []hubRoute,
) []hubRoute {
	direct := hubRoute{source: "direct"}
	target := normalizeTargetHTTPURL(targetWSS)
	mode := strings.TrimSpace(proxyMode)
	lower := strings.ToLower(mode)

	switch lower {
	case "direct", "none", "off":
		return []hubRoute{direct}
	case "", "auto", "system", "env":
		if target != nil && isLoopbackHost(target.Hostname()) {
			return []hubRoute{direct}
		}
		var proxies []hubRoute
		if envFn != nil {
			proxies = appendUniqueRoutes(proxies, envFn(target)...)
		}
		if sysFn != nil {
			proxies = appendUniqueRoutes(proxies, sysFn(target)...)
		}
		var routes []hubRoute
		if lower == "system" || lower == "env" {
			routes = appendUniqueRoutes(routes, proxies...)
			routes = appendUniqueRoutes(routes, direct)
		} else {
			// Default "auto": prefer direct so healthy direct networks are never
			// broken or slowed by local proxies, while still failing over to
			// env/OS proxies when direct egress is blocked.
			routes = appendUniqueRoutes(routes, direct)
			routes = appendUniqueRoutes(routes, proxies...)
		}
		return promoteStickyRoute(routes, stickyKey)
	default:
		u, err := parseProxyURL(mode)
		if err != nil {
			return []hubRoute{direct}
		}
		return []hubRoute{{proxyURL: u, source: "config"}}
	}
}

func promoteStickyRoute(routes []hubRoute, stickyKey string) []hubRoute {
	if stickyKey == "" || len(routes) <= 1 {
		return routes
	}
	for i, r := range routes {
		if r.key() == stickyKey {
			if i == 0 {
				return routes
			}
			out := make([]hubRoute, 0, len(routes))
			out = append(out, r)
			out = append(out, routes[:i]...)
			out = append(out, routes[i+1:]...)
			return out
		}
	}
	return routes
}

func effectiveProxyMode(configured string) string {
	if v := strings.TrimSpace(os.Getenv("FLEET_PROXY")); v != "" {
		return v
	}
	return strings.TrimSpace(configured)
}

// newHubTransport creates an isolated http.Transport bound to a single hubRoute.
// Using a fresh transport per connect attempt avoids reusing poisoned TCP/HTTP2
// idle pools after TUN, VPN, or proxy node switches.
func newHubTransport(route hubRoute) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	dialCtx := dialer.DialContext
	if osKind() == "android" {
		dialCtx = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if network == "tcp" {
				if conn, err := dialer.DialContext(ctx, "tcp4", addr); err == nil {
					return conn, nil
				}
			}
			return dialer.DialContext(ctx, network, addr)
		}
	}
	var proxyFn func(*http.Request) (*url.URL, error)
	if route.proxyURL != nil {
		proxyFn = http.ProxyURL(route.proxyURL)
	}
	return &http.Transport{
		Proxy:                 proxyFn,
		DialContext:           dialCtx,
		ForceAttemptHTTP2:     false,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

func newHubHTTPClient(route hubRoute, timeout time.Duration) (*http.Client, *http.Transport) {
	tr := newHubTransport(route)
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, tr
}

// doHTTPWithHubRoutes executes a GET-style HTTP request across resolved hub
// routes (direct <-> env/system proxy failover) using isolated transports.
func doHTTPWithHubRoutes(ctx context.Context, req *http.Request, timeout time.Duration, checkRedirect func(*http.Request, []*http.Request) error) (*http.Response, error) {
	routes := resolveHubRoutes(req.URL.String(), effectiveProxyMode(""), "")
	var lastErr error
	for _, route := range routes {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		client, tr := newHubHTTPClient(route, timeout)
		if checkRedirect != nil {
			client.CheckRedirect = checkRedirect
		}
		res, err := client.Do(req.Clone(ctx))
		if err == nil {
			return res, nil
		}
		tr.CloseIdleConnections()
		lastErr = err
	}
	return nil, lastErr
}

// parseWindowsProxySettings parses HKCU Internet Settings ProxyServer and
// ProxyOverride strings. Exposed here so it is unit-tested on all platforms.
func parseWindowsProxySettings(target *url.URL, proxyServer, proxyOverride string) []hubRoute {
	if target == nil || strings.TrimSpace(proxyServer) == "" {
		return nil
	}
	if windowsProxyBypassed(target, proxyOverride) {
		return nil
	}
	server := strings.TrimSpace(proxyServer)
	if !strings.Contains(server, "=") {
		u, err := parseProxyURL(server)
		if err != nil {
			return nil
		}
		return []hubRoute{{proxyURL: u, source: "system"}}
	}
	byScheme := map[string]string{}
	for _, part := range strings.Split(server, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		if k != "" && v != "" {
			byScheme[k] = v
		}
	}
	var order []string
	if strings.EqualFold(target.Scheme, "https") {
		order = []string{"https", "http", "socks"}
	} else {
		order = []string{"http", "socks"}
	}
	var out []hubRoute
	for _, k := range order {
		raw := byScheme[k]
		if raw == "" {
			continue
		}
		if k == "socks" && !strings.Contains(raw, "://") {
			raw = "socks5://" + raw
		}
		u, err := parseProxyURL(raw)
		if err != nil {
			continue
		}
		out = appendUniqueRoutes(out, hubRoute{proxyURL: u, source: "system"})
	}
	return out
}

func windowsProxyBypassed(target *url.URL, override string) bool {
	if target == nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	if isLoopbackHost(host) {
		return true
	}
	if strings.TrimSpace(override) == "" {
		return false
	}
	for _, raw := range strings.Split(override, ";") {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "<local>" {
			if !strings.Contains(host, ".") {
				return true
			}
			continue
		}
		if wildcardMatch(p, host) {
			return true
		}
	}
	return false
}

func wildcardMatch(pattern, s string) bool {
	if pattern == "*" || pattern == s {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		base := strings.TrimPrefix(pattern, "*.")
		return s == base || strings.HasSuffix(s, "."+base)
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(s, strings.TrimSuffix(pattern, "*"))
	}
	if strings.HasPrefix(pattern, "*") {
		return strings.HasSuffix(s, strings.TrimPrefix(pattern, "*"))
	}
	return false
}

// parseDarwinScutilProxy parses the output of `scutil --proxy`. Exposed here so
// it is unit-tested on all platforms.
func parseDarwinScutilProxy(target *url.URL, out string) []hubRoute {
	if target == nil || strings.TrimSpace(out) == "" {
		return nil
	}
	kv := map[string]string{}
	var exceptions []string
	inExceptions := false
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if inExceptions {
			if trimmed == "}" {
				inExceptions = false
				continue
			}
			if idx := strings.Index(trimmed, ":"); idx >= 0 {
				if val := strings.TrimSpace(trimmed[idx+1:]); val != "" {
					exceptions = append(exceptions, val)
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, "ExceptionsList") && strings.Contains(trimmed, "{") {
			inExceptions = true
			continue
		}
		idx := strings.Index(trimmed, ":")
		if idx < 0 {
			continue
		}
		k := strings.TrimSpace(trimmed[:idx])
		v := strings.TrimSpace(trimmed[idx+1:])
		if k != "" {
			kv[k] = v
		}
	}
	host := strings.ToLower(target.Hostname())
	if isLoopbackHost(host) {
		return nil
	}
	for _, ex := range exceptions {
		if darwinExceptionMatches(target, ex) {
			return nil
		}
	}
	build := func(enableKey, hostKey, portKey, scheme string) (hubRoute, bool) {
		if kv[enableKey] != "1" {
			return hubRoute{}, false
		}
		h := strings.TrimSpace(kv[hostKey])
		p := strings.TrimSpace(kv[portKey])
		if h == "" || p == "" {
			return hubRoute{}, false
		}
		if _, err := strconv.Atoi(p); err != nil {
			return hubRoute{}, false
		}
		u, err := parseProxyURL(scheme + "://" + net.JoinHostPort(h, p))
		if err != nil {
			return hubRoute{}, false
		}
		return hubRoute{proxyURL: u, source: "system"}, true
	}
	var routes []hubRoute
	if strings.EqualFold(target.Scheme, "https") {
		if r, ok := build("HTTPSEnable", "HTTPSProxy", "HTTPSPort", "http"); ok {
			routes = appendUniqueRoutes(routes, r)
		}
		if r, ok := build("HTTPEnable", "HTTPProxy", "HTTPPort", "http"); ok {
			routes = appendUniqueRoutes(routes, r)
		}
	} else {
		if r, ok := build("HTTPEnable", "HTTPProxy", "HTTPPort", "http"); ok {
			routes = appendUniqueRoutes(routes, r)
		}
	}
	if r, ok := build("SOCKSEnable", "SOCKSProxy", "SOCKSPort", "socks5"); ok {
		routes = appendUniqueRoutes(routes, r)
	}
	return routes
}

func darwinExceptionMatches(target *url.URL, entry string) bool {
	p := strings.ToLower(strings.TrimSpace(entry))
	if p == "" || target == nil {
		return false
	}
	host := strings.ToLower(target.Hostname())
	if ip := net.ParseIP(host); ip != nil && strings.Contains(p, "/") {
		if _, cidr, err := net.ParseCIDR(p); err == nil && cidr.Contains(ip) {
			return true
		}
	}
	return wildcardMatch(p, host)
}

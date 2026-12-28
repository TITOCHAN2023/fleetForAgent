package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParseProxyURL(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "http://127.0.0.1:7890", want: "http://127.0.0.1:7890"},
		{raw: "https://proxy.corp:8443", want: "https://proxy.corp:8443"},
		{raw: "socks5://127.0.0.1:1080", want: "socks5://127.0.0.1:1080"},
		{raw: "socks5h://127.0.0.1:7891", want: "socks5://127.0.0.1:7891"},
		{raw: "SOCKS5H://user:pass@127.0.0.1:7891", want: "socks5://user:pass@127.0.0.1:7891"},
		{raw: "127.0.0.1:7890", want: "http://127.0.0.1:7890"},
		{raw: "ftp://127.0.0.1:21", wantErr: true},
		{raw: "", wantErr: true},
	}
	for _, tc := range cases {
		u, err := parseProxyURL(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseProxyURL(%q) expected error, got %v", tc.raw, u)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseProxyURL(%q): %v", tc.raw, err)
		}
		if u.String() != tc.want {
			t.Fatalf("parseProxyURL(%q) = %q, want %q", tc.raw, u.String(), tc.want)
		}
	}

	u, _ := parseProxyURL("http://alice:supersecret@127.0.0.1:7890")
	lbl := (hubRoute{proxyURL: u, source: "env"}).label()
	if strings.Contains(lbl, "supersecret") || strings.Contains(lbl, "alice") {
		t.Fatalf("route label leaked credentials: %q", lbl)
	}
	if !strings.Contains(lbl, "http://127.0.0.1:7890") {
		t.Fatalf("unexpected route label: %q", lbl)
	}
}

func TestNoProxyMatchesDynamic(t *testing.T) {
	u := normalizeTargetHTTPURL("wss://fleet.ginfo.cc/v1/device")
	if noProxyMatches(u, "") {
		t.Fatal("empty NO_PROXY should not match public host")
	}
	if !noProxyMatches(u, "ginfo.cc") {
		t.Fatal("domain suffix should match")
	}
	if !noProxyMatches(u, ".ginfo.cc") {
		t.Fatal("leading dot suffix should match")
	}
	if !noProxyMatches(u, "example.com,fleet.ginfo.cc:443") {
		t.Fatal("host:port match should succeed")
	}
	if noProxyMatches(u, "fleet.ginfo.cc:8080") {
		t.Fatal("wrong port should not match")
	}
	if !noProxyMatches(u, "*") {
		t.Fatal("wildcard * should match")
	}
	local := normalizeTargetHTTPURL("ws://127.0.0.1:8787/v1/device")
	if !noProxyMatches(local, "") {
		t.Fatal("loopback must always bypass proxy")
	}
	lan := normalizeTargetHTTPURL("https://10.71.0.5/v1/device")
	if !noProxyMatches(lan, "10.0.0.0/8") {
		t.Fatal("CIDR should match")
	}
}

func TestResolveHubRoutesModesAndSticky(t *testing.T) {
	envU, _ := parseProxyURL("http://127.0.0.1:7890")
	sysU, _ := parseProxyURL("socks5://127.0.0.1:7891")
	envFn := func(*url.URL) []hubRoute { return []hubRoute{{proxyURL: envU, source: "env"}} }
	sysFn := func(*url.URL) []hubRoute { return []hubRoute{{proxyURL: sysU, source: "system"}} }

	// Default auto mode: direct first, then env, then system.
	got := resolveHubRoutesWithDiscovery("wss://fleet.ginfo.cc/v1/device", "auto", "", envFn, sysFn)
	if len(got) != 3 || got[0].key() != "direct" || got[1].key() != envU.String() || got[2].key() != sysU.String() {
		t.Fatalf("auto routes = %+v", got)
	}

	// Sticky promotes last working proxy to index 0 while keeping direct fallback.
	got = resolveHubRoutesWithDiscovery("wss://fleet.ginfo.cc/v1/device", "auto", envU.String(), envFn, sysFn)
	if len(got) != 3 || got[0].key() != envU.String() || got[1].key() != "direct" {
		t.Fatalf("sticky routes = %+v", got)
	}

	// If sticky proxy disappears (user turned proxy off), immediately drop back to direct.
	got = resolveHubRoutesWithDiscovery("wss://fleet.ginfo.cc/v1/device", "auto", envU.String(), nil, nil)
	if len(got) != 1 || got[0].key() != "direct" {
		t.Fatalf("disabled proxy routes = %+v", got)
	}

	// Direct mode ignores all discovered proxies.
	got = resolveHubRoutesWithDiscovery("wss://fleet.ginfo.cc/v1/device", "direct", envU.String(), envFn, sysFn)
	if len(got) != 1 || got[0].key() != "direct" {
		t.Fatalf("direct mode routes = %+v", got)
	}

	// System mode prefers discovered proxies, falling back to direct.
	got = resolveHubRoutesWithDiscovery("wss://fleet.ginfo.cc/v1/device", "system", "", envFn, sysFn)
	if len(got) != 3 || got[0].key() != envU.String() || got[2].key() != "direct" {
		t.Fatalf("system mode routes = %+v", got)
	}

	// Explicit socks5h:// URL normalizes cleanly and does not silently bypass.
	got = resolveHubRoutesWithDiscovery("wss://fleet.ginfo.cc/v1/device", "socks5h://127.0.0.1:1080", "", envFn, sysFn)
	if len(got) != 1 || got[0].key() != "socks5://127.0.0.1:1080" {
		t.Fatalf("explicit proxy routes = %+v", got)
	}

	// Loopback hub always stays direct in auto/system mode.
	got = resolveHubRoutesWithDiscovery("ws://127.0.0.1:8787/v1/device", "system", "", envFn, sysFn)
	if len(got) != 1 || got[0].key() != "direct" {
		t.Fatalf("loopback hub routes = %+v", got)
	}
}

func TestParseWindowsProxySettings(t *testing.T) {
	target := normalizeTargetHTTPURL("wss://fleet.ginfo.cc/v1/device")

	// Single bare host:port
	r := parseWindowsProxySettings(target, "127.0.0.1:7890", "<local>;localhost;127.*")
	if len(r) != 1 || r[0].key() != "http://127.0.0.1:7890" {
		t.Fatalf("single win proxy = %+v", r)
	}

	// Per-scheme mapping
	r = parseWindowsProxySettings(target, "http=127.0.0.1:8080;https=127.0.0.1:8443;socks=127.0.0.1:1080", "")
	if len(r) != 3 || r[0].key() != "http://127.0.0.1:8443" || r[1].key() != "http://127.0.0.1:8080" || r[2].key() != "socks5://127.0.0.1:1080" {
		t.Fatalf("per-scheme win proxy = %+v", r)
	}

	// Override bypass
	r = parseWindowsProxySettings(target, "127.0.0.1:7890", "*.ginfo.cc;<local>")
	if len(r) != 0 {
		t.Fatalf("expected bypass, got %+v", r)
	}
}

func TestParseDarwinScutilProxy(t *testing.T) {
	target := normalizeTargetHTTPURL("wss://fleet.ginfo.cc/v1/device")
	sample := `<dictionary> {
  ExceptionsList : <array> {
    0 : *.local
    1 : 169.254/16
  }
  HTTPEnable : 1
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 7891
  SOCKSProxy : 127.0.0.1
}`
	r := parseDarwinScutilProxy(target, sample)
	if len(r) != 2 || r[0].key() != "http://127.0.0.1:7890" || r[1].key() != "socks5://127.0.0.1:7891" {
		t.Fatalf("darwin proxy routes = %+v", r)
	}

	localTarget := normalizeTargetHTTPURL("https://mybox.local/v1/device")
	if got := parseDarwinScutilProxy(localTarget, sample); len(got) != 0 {
		t.Fatalf("expected *.local exception bypass, got %+v", got)
	}
}

func TestResolveEnvProxyRoutesDynamicUpdate(t *testing.T) {
	target := normalizeTargetHTTPURL("wss://fleet.ginfo.cc/v1/device")
	t.Setenv("HTTPS_PROXY", "socks5h://127.0.0.1:7891")
	t.Setenv("NO_PROXY", "")
	r := resolveEnvProxyRoutes(target)
	if len(r) != 1 || r[0].key() != "socks5://127.0.0.1:7891" {
		t.Fatalf("first dynamic env lookup = %+v", r)
	}

	// Toggling env var takes effect immediately (not stuck in sync.Once).
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	r = resolveEnvProxyRoutes(target)
	if len(r) != 0 {
		t.Fatalf("expected empty after unsetting proxy env, got %+v", r)
	}
}

func TestHubWebSocketOverHTTPProxyAndFailover(t *testing.T) {
	// 1. Local mock WS Hub
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "bye")
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		_, _, _ = c.Read(ctx)
	}))
	defer hub.Close()

	// 2. Minimal HTTP forward/upgrade proxy that forwards the request to hub.
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Method == http.MethodConnect {
			up, err := net.DialTimeout("tcp", r.Host, 2*time.Second)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				up.Close()
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			clientConn, _, err := hj.Hijack()
			if err != nil {
				up.Close()
				return
			}
			_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() { defer up.Close(); defer clientConn.Close(); _, _ = io.Copy(up, clientConn) }()
			go func() { defer up.Close(); defer clientConn.Close(); _, _ = io.Copy(clientConn, up) }()
			return
		}
		// Plain HTTP upgrade over HTTP proxy
		up, err := net.DialTimeout("tcp", r.Host, 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			up.Close()
			return
		}
		clientConn, buf, err := hj.Hijack()
		if err != nil {
			up.Close()
			return
		}
		defer up.Close()
		defer clientConn.Close()
		if err := r.Write(up); err != nil {
			return
		}
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(up, buf); done <- struct{}{} }()
		go func() { _, _ = io.Copy(clientConn, up); done <- struct{}{} }()
		<-done
	}))
	defer proxySrv.Close()

	// Verify explicit proxy route actually traverses proxySrv.
	proxyU, _ := parseProxyURL(proxySrv.URL)
	wsClient, tr := newHubHTTPClient(hubRoute{proxyURL: proxyU, source: "config"}, 0)
	defer tr.CloseIdleConnections()
	wssURL := "ws" + strings.TrimPrefix(hub.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wssURL, &websocket.DialOptions{HTTPClient: wsClient})
	if err != nil {
		t.Fatalf("websocket.Dial via proxy failed: %v", err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "ok")
	if proxyHits.Load() == 0 {
		t.Fatal("expected websocket dial to traverse HTTP proxy")
	}

	// Verify dead proxy fails over cleanly to direct inside Agent.connect().
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	a := &Agent{
		enabled:      true,
		permit:       PermitAsk,
		deviceID:     "dev-proxy-test",
		cfgPath:      t.TempDir() + "/config.json",
		lastRouteKey: "http://" + deadAddr,
	}
	// Put a dead proxy in HTTPS_PROXY/HTTP_PROXY; auto mode must still connect cleanly.
	t.Setenv("HTTP_PROXY", "http://"+deadAddr)
	t.Setenv("HTTPS_PROXY", "http://"+deadAddr)
	t.Setenv("FLEET_PROXY", "auto")
	if err := a.connect(hub.URL); err != nil {
		t.Fatalf("Agent.connect should succeed even with dead HTTP_PROXY set: %v", err)
	}
	a.mu.Lock()
	connState := a.conn
	routeLabel := a.routeLabel
	if a.cancel != nil {
		a.cancel()
	}
	if a.ws != nil {
		_ = a.ws.Close(websocket.StatusNormalClosure, "test done")
	}
	a.mu.Unlock()
	if connState != "online" {
		t.Fatalf("conn=%q want online", connState)
	}
	if routeLabel != "direct" {
		t.Fatalf("route=%q want direct", routeLabel)
	}

	// Verify genuine failover when a dead proxy is attempted first before direct.
	deadProxyU, _ := parseProxyURL("http://" + deadAddr)
	a2 := &Agent{
		enabled:  true,
		permit:   PermitAsk,
		deviceID: "dev-failover-test",
		cfgPath:  t.TempDir() + "/config.json",
		routeResolver: func(_, _, _ string) []hubRoute {
			return []hubRoute{
				{proxyURL: deadProxyU, source: "env"},
				{source: "direct"},
			}
		},
	}
	if err := a2.connect(hub.URL); err != nil {
		t.Fatalf("Agent.connect should fail over from dead proxy to direct: %v", err)
	}
	a2.mu.Lock()
	conn2 := a2.conn
	lastKey2 := a2.lastRouteKey
	if a2.cancel != nil {
		a2.cancel()
	}
	if a2.ws != nil {
		_ = a2.ws.Close(websocket.StatusNormalClosure, "test done")
	}
	a2.mu.Unlock()
	if conn2 != "online" || lastKey2 != "direct" {
		t.Fatalf("failover result conn=%q lastRouteKey=%q, want online / direct", conn2, lastKey2)
	}
}

func TestExplainRefusalShowsTheHubReasonForAConflict(t *testing.T) {
	dialErr := errors.New("got 409")
	refuse := func(status int, body string) string {
		res := &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
		return explainRefusal(res, dialErr).Error()
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"DEVICE_BOUND: pick this machine"}`)
	}))
	defer hub.Close()
	_, res, err := websocket.Dial(context.Background(), hub.URL, nil)
	if got := explainRefusal(res, err).Error(); !strings.Contains(got, "DEVICE_BOUND: pick this machine") {
		t.Fatalf("reason lost: %q", got)
	}
	for _, got := range []string{
		refuse(409, "<html>proxy</html>"),
		refuse(502, `{"error":"busy"}`),
		explainRefusal(nil, dialErr).Error(),
	} {
		if got != dialErr.Error() {
			t.Fatalf("unexpected rewrite: %q", got)
		}
	}
}

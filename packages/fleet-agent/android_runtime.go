package main

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	invokedViaLinker string
	realSelfPath     string
)

// normalizeLinkerArgs handles Android/Termux environments where binaries are
// launched via `/system/bin/linker64 /path/to/fleet <args...>`. Because Go's
// runtime reads argc/argv directly off the stack, os.Args[0] is linker64 and
// os.Args[1] is the fleet binary path. Shifting os.Args once restores normal
// CLI parsing while remembering both paths for daemon self-spawning.
func normalizeLinkerArgs() {
	exe, _ := os.Executable()
	os.Args, invokedViaLinker, realSelfPath = stripAndroidLinkerArgs(os.Args, exe)
	if invokedViaLinker != "" {
		_ = os.Setenv("FLEET_ANDROID_LINKER", invokedViaLinker)
	}
}

func stripAndroidLinkerArgs(args []string, procSelfExe string) (cleaned []string, linkerPath, selfPath string) {
	if len(args) >= 2 && (isAndroidLinker(args[0]) || isAndroidLinker(procSelfExe)) &&
		!isCLICommand(args[1]) && args[1] != "--daemon" && args[1] != "daemon" {
		lp := procSelfExe
		if !isAndroidLinker(lp) {
			lp = args[0]
		}
		return args[1:], lp, args[1]
	}
	return args, "", ""
}

func isAndroidLinker(arg0 string) bool {
	base := filepath.Base(arg0)
	return base == "linker64" || base == "linker"
}

func isHeadlessUnixOS() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == "android"
}

func selfCommand(args ...string) (*exec.Cmd, error) {
	if invokedViaLinker != "" && realSelfPath != "" {
		full := make([]string, 0, len(args)+1)
		full = append(full, realSelfPath)
		full = append(full, args...)
		return exec.Command(invokedViaLinker, full...), nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(exe, args...), nil
}

func initAndroidRuntime() {
	if osKind() != "android" {
		return
	}
	initAndroidCerts()
	initAndroidDNS()
	initAndroidHTTPTransport()
}

func initAndroidHTTPTransport() {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	baseDialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network == "tcp" {
			if conn, err := baseDialer.DialContext(ctx, "tcp4", addr); err == nil {
				return conn, nil
			}
		}
		return baseDialer.DialContext(ctx, network, addr)
	}
}

func initAndroidCerts() {
	if os.Getenv("SSL_CERT_FILE") != "" || os.Getenv("SSL_CERT_DIR") != "" {
		return
	}
	var dirs []string
	for _, d := range []string{"/apex/com.android.conscrypt/cacerts", "/system/etc/security/cacerts"} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) > 0 {
		_ = os.Setenv("SSL_CERT_DIR", strings.Join(dirs, ":"))
		return
	}
	if prefix := strings.TrimSpace(os.Getenv("PREFIX")); prefix != "" {
		cand := filepath.Join(prefix, "etc", "tls", "cert.pem")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			_ = os.Setenv("SSL_CERT_FILE", cand)
		}
	}
}

var defaultAndroidFallbackDNS = []string{"1.1.1.1:53", "8.8.8.8:53"}

type androidDNSSnapshot struct {
	sig       string
	servers   []string
	preferred *atomic.Uint32
}

type androidDNSState struct {
	mu       sync.Mutex
	discover func() []string
	snap     *androidDNSSnapshot
}

func newAndroidDNSState(discover func() []string) *androidDNSState {
	return &androidDNSState{discover: discover}
}

func (s *androidDNSState) current() *androidDNSSnapshot {
	servers := s.discover()
	if len(servers) == 0 {
		servers = defaultAndroidFallbackDNS
	}
	sig := strings.Join(servers, ",")

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap != nil && s.snap.sig == sig {
		return s.snap
	}
	// Reset preferred index to 0 whenever the active DNS server list changes
	// (e.g. switching between Wi-Fi, cellular, or VPN) so the new network's
	// system DNS is tried first.
	s.snap = &androidDNSSnapshot{
		sig:       sig,
		servers:   servers,
		preferred: &atomic.Uint32{},
	}
	return s.snap
}

func initAndroidDNS() {
	if _, err := os.Stat("/etc/resolv.conf"); err == nil {
		return
	}
	state := newAndroidDNSState(discoverAndroidDNSServers)
	dialer := &net.Dialer{Timeout: 4 * time.Second}
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			snap := state.current()
			total := uint32(len(snap.servers))
			start := snap.preferred.Load() % total
			var lastErr error
			for i := uint32(0); i < total; i++ {
				idx := (start + i) % total
				conn, err := dialer.DialContext(ctx, network, snap.servers[idx])
				if err == nil {
					return wrapAndroidDNSConn(conn, snap.preferred, idx, total), nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
}

func wrapAndroidDNSConn(conn net.Conn, preferred *atomic.Uint32, idx, total uint32) net.Conn {
	if pc, ok := conn.(net.PacketConn); ok {
		return &androidDNSPacketConn{
			Conn:      conn,
			pc:        pc,
			preferred: preferred,
			idx:       idx,
			total:     total,
		}
	}
	return &androidDNSConn{
		Conn:      conn,
		preferred: preferred,
		idx:       idx,
		total:     total,
	}
}

func recordAndroidDNSRead(preferred *atomic.Uint32, idx, total uint32, n int, err error) {
	if err == nil && n > 0 {
		preferred.Store(idx)
		return
	}
	var ne net.Error
	if err != nil && errors.As(err, &ne) && ne.Timeout() {
		preferred.CompareAndSwap(idx, (idx+1)%total)
	}
}

type androidDNSConn struct {
	net.Conn
	preferred *atomic.Uint32
	idx       uint32
	total     uint32
}

func (c *androidDNSConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	recordAndroidDNSRead(c.preferred, c.idx, c.total, n, err)
	return n, err
}

type androidDNSPacketConn struct {
	net.Conn
	pc        net.PacketConn
	preferred *atomic.Uint32
	idx       uint32
	total     uint32
}

func (c *androidDNSPacketConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	recordAndroidDNSRead(c.preferred, c.idx, c.total, n, err)
	return n, err
}

func (c *androidDNSPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.pc.ReadFrom(p)
	recordAndroidDNSRead(c.preferred, c.idx, c.total, n, err)
	return n, addr, err
}

func (c *androidDNSPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	return c.pc.WriteTo(p, addr)
}

func readResolvConfNameservers(path string, add func(string)) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			add(fields[1])
		}
	}
}

func discoverAndroidDNSServers() []string {
	var out []string
	seen := map[string]bool{}
	add := func(host string) {
		host = strings.TrimSpace(host)
		if host == "" {
			return
		}
		if _, _, err := net.SplitHostPort(host); err != nil {
			host = net.JoinHostPort(host, "53")
		}
		if !seen[host] {
			seen[host] = true
			out = append(out, host)
		}
	}

	if raw := strings.TrimSpace(os.Getenv("FLEET_DNS")); raw != "" {
		for _, tok := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		}) {
			add(tok)
		}
	}

	// Prefer the active device DNS synced by FleetBridge (Android 11+ removed
	// getprop net.dns*).
	if resolv := strings.TrimSpace(os.Getenv("FLEET_RESOLV_CONF")); resolv != "" {
		readResolvConfNameservers(resolv, add)
	}
	if home := strings.TrimSpace(os.Getenv("FLEET_HOME")); home != "" {
		readResolvConfNameservers(filepath.Join(home, "resolv.conf"), add)
	}

	if prefix := strings.TrimSpace(os.Getenv("PREFIX")); prefix != "" {
		readResolvConfNameservers(filepath.Join(prefix, "etc", "resolv.conf"), add)
	}

	// Only shell out to getprop when no resolv.conf or env DNS was found.
	if len(out) == 0 {
		for _, prop := range []string{"net.dns1", "net.dns2"} {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			b, err := exec.CommandContext(ctx, "/system/bin/getprop", prop).Output()
			cancel()
			if err == nil {
				add(string(b))
			}
		}
	}

	add("1.1.1.1")
	add("8.8.8.8")
	return out
}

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

func initAndroidDNS() {
	if _, err := os.Stat("/etc/resolv.conf"); err == nil {
		return
	}
	servers := discoverAndroidDNSServers()
	if len(servers) == 0 {
		servers = []string{"1.1.1.1:53", "8.8.8.8:53"}
	}
	var preferred atomic.Uint32
	total := uint32(len(servers))
	dialer := &net.Dialer{Timeout: 4 * time.Second}
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			start := preferred.Load() % total
			var lastErr error
			for i := uint32(0); i < total; i++ {
				idx := (start + i) % total
				conn, err := dialer.DialContext(ctx, network, servers[idx])
				if err == nil {
					return wrapAndroidDNSConn(conn, &preferred, idx, total), nil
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

	if prefix := strings.TrimSpace(os.Getenv("PREFIX")); prefix != "" {
		if f, err := os.Open(filepath.Join(prefix, "etc", "resolv.conf")); err == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				fields := strings.Fields(sc.Text())
				if len(fields) >= 2 && fields[0] == "nameserver" {
					add(fields[1])
				}
			}
			_ = f.Close()
		}
	}

	for _, prop := range []string{"net.dns1", "net.dns2"} {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		b, err := exec.CommandContext(ctx, "/system/bin/getprop", prop).Output()
		cancel()
		if err == nil {
			add(string(b))
		}
	}

	add("1.1.1.1")
	add("8.8.8.8")
	return out
}

package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiscoverAndroidDNSServersPriority(t *testing.T) {
	dir := t.TempDir()
	resolvPath := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolvPath, []byte("nameserver 192.0.2.53\nnameserver 2001:db8::53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prefixDir := filepath.Join(dir, "prefix")
	if err := os.MkdirAll(filepath.Join(prefixDir, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prefixDir, "etc", "resolv.conf"), []byte("nameserver 198.51.100.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("FLEET_DNS", "")
	t.Setenv("FLEET_RESOLV_CONF", resolvPath)
	t.Setenv("FLEET_HOME", dir)
	t.Setenv("PREFIX", prefixDir)

	got := discoverAndroidDNSServers()
	want := []string{
		"192.0.2.53:53",
		"[2001:db8::53]:53",
		"198.51.100.53:53",
		"1.1.1.1:53",
		"8.8.8.8:53",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverAndroidDNSServers() = %v, want %v", got, want)
	}

	t.Setenv("FLEET_DNS", "203.0.113.53, 192.0.2.53:5353")
	got = discoverAndroidDNSServers()
	want = []string{
		"203.0.113.53:53",
		"192.0.2.53:5353",
		"192.0.2.53:53",
		"[2001:db8::53]:53",
		"198.51.100.53:53",
		"1.1.1.1:53",
		"8.8.8.8:53",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("discoverAndroidDNSServers() with FLEET_DNS = %v, want %v", got, want)
	}
}

func TestAndroidDNSStateReloadsAndResetsPreferredOnNetworkChange(t *testing.T) {
	dir := t.TempDir()
	resolvPath := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolvPath, []byte("nameserver 192.0.2.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLEET_DNS", "")
	t.Setenv("FLEET_RESOLV_CONF", resolvPath)
	t.Setenv("FLEET_HOME", dir)
	t.Setenv("PREFIX", "")

	state := newAndroidDNSState(discoverAndroidDNSServers)
	snap1 := state.current()
	if snap1.servers[0] != "192.0.2.53:53" {
		t.Fatalf("initial primary DNS = %q, want 192.0.2.53:53", snap1.servers[0])
	}
	// Simulate fallback rotation away from primary on network 1.
	snap1.preferred.Store(1)
	if state.current() != snap1 || state.current().preferred.Load() != 1 {
		t.Fatalf("unchanged resolv.conf should keep existing snapshot and preferred index")
	}

	// Simulate network switch updating resolv.conf with a new system DNS.
	if err := os.WriteFile(resolvPath, []byte("nameserver 198.51.100.53\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snap2 := state.current()
	if snap2 == snap1 {
		t.Fatalf("expected new snapshot after resolv.conf changed")
	}
	if snap2.servers[0] != "198.51.100.53:53" {
		t.Fatalf("updated primary DNS = %q, want 198.51.100.53:53", snap2.servers[0])
	}
	if got := snap2.preferred.Load(); got != 0 {
		t.Fatalf("preferred index after network switch = %d, want 0", got)
	}
}

func TestWrapAndroidDNSConnPreservesPacketConnAndRotatesOnTimeout(t *testing.T) {
	udpConn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53999})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer udpConn.Close()

	var preferred atomic.Uint32
	wrapped := wrapAndroidDNSConn(udpConn, &preferred, 0, 3)
	if _, ok := wrapped.(net.PacketConn); !ok {
		t.Fatalf("wrapped UDP conn lost net.PacketConn interface")
	}

	// Non-timeout error (e.g. context.Canceled) must not rotate away from working server.
	recordAndroidDNSRead(&preferred, 0, 3, 0, context.Canceled)
	if got := preferred.Load(); got != 0 {
		t.Fatalf("preferred rotated on context.Canceled: got %d want 0", got)
	}

	// Real read timeout rotates to next DNS server.
	_ = wrapped.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
	buf := make([]byte, 16)
	_, _ = wrapped.Read(buf)
	if got := preferred.Load(); got != 1 {
		t.Fatalf("preferred did not rotate on timeout: got %d want 1", got)
	}

	// Successful read pins the working server.
	recordAndroidDNSRead(&preferred, 2, 3, 12, nil)
	if got := preferred.Load(); got != 2 {
		t.Fatalf("preferred did not pin working server: got %d want 2", got)
	}
}

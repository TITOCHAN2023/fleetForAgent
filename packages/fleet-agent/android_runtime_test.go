package main

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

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

//go:build windows

package pane

import (
	"strings"
	"testing"
	"time"
)

func waitWindowsPaneDone(t *testing.T, p *Pane) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if done, _ := p.Finished(); done {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("windows oneshot job did not finish in time")
}

func TestSpawnOnWindowsUsesOneshot(t *testing.T) {
	s := NewSupervisor()
	t.Cleanup(s.KillAllLive)
	p, err := s.spawn("w1", "echo hello-oneshot")
	if err != nil {
		t.Fatal(err)
	}
	if p.cmd == nil {
		t.Fatal("Windows spawn must use cmd /C oneshot, not a live PTY")
	}
	waitWindowsPaneDone(t, p)
	out, stderr := p.ResultText()
	if !strings.Contains(out, "hello-oneshot") {
		t.Fatalf("stdout=%q stderr=%q", out, stderr)
	}
}

func TestSpawnOnWindowsPreservesEmbeddedQuotes(t *testing.T) {
	s := NewSupervisor()
	t.Cleanup(s.KillAllLive)
	p, err := s.spawn("w-quotes", `echo "hello quoted" & echo "second part"`)
	if err != nil {
		t.Fatal(err)
	}
	waitWindowsPaneDone(t, p)
	out, stderr := p.ResultText()
	if done, code := p.Finished(); !done || code != 0 {
		t.Fatalf("done=%v code=%d stdout=%q stderr=%q", done, code, out, stderr)
	}
	if !strings.Contains(out, `"hello quoted"`) || !strings.Contains(out, `"second part"`) {
		t.Fatalf("embedded quotes were mangled: stdout=%q stderr=%q", out, stderr)
	}
	if strings.Contains(out, `\"`) {
		t.Fatalf("unexpected backslash-escaped quote in stdout=%q", out)
	}
}

func TestWindowsCtrlCTerminatesOneshotProcess(t *testing.T) {
	s := NewSupervisor()
	t.Cleanup(s.KillAllLive)
	p, err := s.spawn("w-ctrlc", `ping -n 30 127.0.0.1 >nul`)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if !p.StillRunning() {
		t.Fatal("ping should still be running before ctrl+c")
	}
	if err := p.TypeInput("", "ctrl+c"); err != nil {
		t.Fatalf("TypeInput ctrl+c failed: %v", err)
	}
	waitWindowsPaneDone(t, p)
}

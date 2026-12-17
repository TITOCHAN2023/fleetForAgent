//go:build !windows

package main

import "testing"

func TestPosixShellExists(t *testing.T) {
	if p := posixShell(); p != "/bin/sh" && p != "/system/bin/sh" {
		t.Fatalf("shell %q", p)
	}
}

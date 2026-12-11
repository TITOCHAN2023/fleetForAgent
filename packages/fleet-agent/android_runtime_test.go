package main

import (
	"reflect"
	"testing"
)

func TestStripAndroidLinkerArgs(t *testing.T) {
	cleaned, linker, self := stripAndroidLinkerArgs([]string{
		"/system/bin/linker64",
		"/data/data/com.termux/files/usr/bin/fleet",
		"start",
		"--permit",
		"allow",
	})
	want := []string{"/data/data/com.termux/files/usr/bin/fleet", "start", "--permit", "allow"}
	if !reflect.DeepEqual(cleaned, want) {
		t.Fatalf("cleaned = %v, want %v", cleaned, want)
	}
	if linker != "/system/bin/linker64" || self != "/data/data/com.termux/files/usr/bin/fleet" {
		t.Fatalf("linker=%q self=%q", linker, self)
	}

	// Normal invocation must remain untouched.
	normal := []string{"/usr/local/bin/fleet", "status"}
	got, linker, self := stripAndroidLinkerArgs(normal)
	if !reflect.DeepEqual(got, normal) || linker != "" || self != "" {
		t.Fatalf("unexpected modification: got=%v linker=%q self=%q", got, linker, self)
	}
}

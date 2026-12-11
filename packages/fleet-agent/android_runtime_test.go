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
	}, "/system/bin/linker64")
	want := []string{"/data/data/com.termux/files/usr/bin/fleet", "start", "--permit", "allow"}
	if !reflect.DeepEqual(cleaned, want) {
		t.Fatalf("cleaned = %v, want %v", cleaned, want)
	}
	if linker != "/system/bin/linker64" || self != "/data/data/com.termux/files/usr/bin/fleet" {
		t.Fatalf("linker=%q self=%q", linker, self)
	}

	cleaned2, linker2, self2 := stripAndroidLinkerArgs([]string{
		"fleet",
		"/data/data/com.termux/files/usr/bin/fleet",
		"start",
	}, "/system/bin/linker64")
	want2 := []string{"/data/data/com.termux/files/usr/bin/fleet", "start"}
	if !reflect.DeepEqual(cleaned2, want2) {
		t.Fatalf("cleaned2 = %v, want %v", cleaned2, want2)
	}
	if linker2 != "/system/bin/linker64" || self2 != "/data/data/com.termux/files/usr/bin/fleet" {
		t.Fatalf("linker2=%q self2=%q", linker2, self2)
	}

	normal := []string{"/usr/local/bin/fleet", "status"}
	got, linker, self := stripAndroidLinkerArgs(normal, "/usr/local/bin/fleet")
	if !reflect.DeepEqual(got, normal) || linker != "" || self != "" {
		t.Fatalf("unexpected modification: got=%v linker=%q self=%q", got, linker, self)
	}
}

//go:build darwin

package main

import (
	"context"
	"net/url"
	"os/exec"
	"time"
)

func discoverSystemProxyRoutes(target *url.URL) []hubRoute {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return nil
	}
	return parseDarwinScutilProxy(target, string(out))
}

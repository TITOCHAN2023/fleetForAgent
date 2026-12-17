//go:build !windows && !darwin

package main

import "net/url"

func discoverSystemProxyRoutes(_ *url.URL) []hubRoute {
	return nil
}

package middleware

import (
	"net"
	"strings"
)

// VirtualHostConfig controls host-style bucket resolution.
type VirtualHostConfig struct {
	Enabled      func() bool
	BucketExists func(string) bool
}

// ResolveBucket returns the longest configured bucket prefix in a DNS host.
// A bare hostname or IP address remains a path-style endpoint.
func (cfg VirtualHostConfig) ResolveBucket(host string) string {
	if cfg.Enabled == nil || !cfg.Enabled() || cfg.BucketExists == nil {
		return ""
	}
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		host = hostname
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return ""
	}
	for i := strings.LastIndexByte(host, '.'); i > 0; i = strings.LastIndexByte(host[:i], '.') {
		if candidate := host[:i]; cfg.BucketExists(candidate) {
			return candidate
		}
	}
	return ""
}

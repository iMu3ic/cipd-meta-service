package main

import (
	"testing"
	"time"
)

func TestIsLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8099":   true,
		"localhost:8099":   true,
		"[::1]:8099":       true,
		":8099":            false,
		"0.0.0.0:8099":     false,
		"[::]:8099":        false,
		"10.1.2.3:8099":    false,
		"cipd-proxy:8443":  false,
		"not an address":   false,
		"127.0.0.1":        false,
		"":                 false,
		"127.0.0.2:8099":   true,
		"[fe80::1%en0]:80": false,
	} {
		if got := isLoopbackAddr(addr); got != want {
			t.Errorf("isLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestLogCertificateDoesNotPanic(t *testing.T) {
	logCertificate(time.Time{})
	logCertificate(time.Now().Add(-time.Hour))
	logCertificate(time.Now().Add(time.Hour))
	logCertificate(time.Now().Add(365 * 24 * time.Hour))
}

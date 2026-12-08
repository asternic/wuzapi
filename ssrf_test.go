package main

import (
	"net"
	"strings"
	"testing"
)

func TestIsPrivateOrLoopbackBlocksUnspecifiedPrivateAndMetadataIPs(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"::",
		"::ffff:0.0.0.0",
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"::ffff:10.0.0.1",
		"100.64.0.1",
		"169.254.169.254",
		"::ffff:169.254.169.254",
		"fe80::1",
		"fc00::1",
		"fd12:3456:789a::1",
	}

	for _, raw := range blocked {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("net.ParseIP(%q) returned nil", raw)
		}
		if !isPrivateOrLoopback(ip) {
			t.Errorf("expected %s to be blocked by isPrivateOrLoopback, but it was allowed", raw)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}

	for _, raw := range allowed {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("net.ParseIP(%q) returned nil", raw)
		}
		if isPrivateOrLoopback(ip) {
			t.Errorf("expected public IP %s to be allowed, but it was blocked", raw)
		}
	}
}

func TestSafeHTTPClientRejectsUnspecifiedAndIPv6PrivateAddresses(t *testing.T) {
	client := newSafeHTTPClient()

	for _, target := range []string{
		"http://0.0.0.0:1/",
		"http://[::]:1/",
		"http://[fd12:3456:789a::1]:1/",
		"http://169.254.169.254/latest/meta-data/",
	} {
		resp, err := client.Get(target)
		if resp != nil {
			resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("expected SSRF error for %s, got nil", target)
		}
		if !strings.Contains(err.Error(), "ssrf attempt detected") {
			t.Fatalf("expected SSRF error for %s, got: %v", target, err)
		}
	}
}

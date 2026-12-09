package main

import (
	"encoding/base64"
	"strings"
	"testing"
)

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func TestParseSSKeyShapes(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want ssKey
	}{
		{
			name: "current outline form",
			raw:  "ss://" + b64("chacha20-ietf-poly1305:hunter2") + "@203.0.113.9:443#Oracle",
			want: ssKey{Host: "203.0.113.9", Port: 443, Method: "chacha20-ietf-poly1305", Password: "hunter2"},
		},
		{
			name: "percent encoded userinfo",
			raw:  "ss://aes-256-gcm:p%40ss@10.0.0.5:8388",
			want: ssKey{Host: "10.0.0.5", Port: 8388, Method: "aes-256-gcm", Password: "p@ss"},
		},
		{
			name: "legacy whole body",
			raw:  "ss://" + b64("aes-256-gcm:secret@198.51.100.9:8388") + "#Old",
			want: ssKey{Host: "198.51.100.9", Port: 8388, Method: "aes-256-gcm", Password: "secret"},
		},
		{
			name: "outline uri with path and query",
			raw:  "ss://" + b64("chacha20-ietf-poly1305:pw") + "@203.0.113.9:443/?outline=1#Oracle-Private",
			want: ssKey{Host: "203.0.113.9", Port: 443, Method: "chacha20-ietf-poly1305", Password: "pw"},
		},
		{
			name: "ipv6 host",
			raw:  "ss://" + b64("chacha20-ietf-poly1305:pw") + "@[fd00::1]:8388",
			want: ssKey{Host: "fd00::1", Port: 8388, Method: "chacha20-ietf-poly1305", Password: "pw"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSSKey(tc.raw)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseSSKeyRejects(t *testing.T) {
	for _, raw := range []string{
		"",
		"http://example.com",
		"ss://",
		"ss://" + b64("method-only") + "@127.0.0.1:8388",
		"ss://" + b64("m:pw") + "@127.0.0.1",
		"ss://" + b64("m:pw") + "@127.0.0.1:99999",
		"ss://" + b64("m:pw") + "@127.0.0.1:8388/?plugin=v2ray-plugin",
		"ss://not-base64!!",
	} {
		if _, err := parseSSKey(raw); err == nil {
			t.Fatalf("expected %q to be refused", raw)
		}
	}
}

func TestParseSSKeySaysWhy(t *testing.T) {
	_, err := parseSSKey("ss://" + b64("m:pw") + "@127.0.0.1:8388/?plugin=v2ray-plugin")
	if err == nil || !strings.Contains(err.Error(), "plugin") {
		t.Fatalf("expected a plugin refusal, got %v", err)
	}
}

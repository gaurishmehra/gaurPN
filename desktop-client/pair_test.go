package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPairWritesTokenAndConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := Config{
		TokenFile: filepath.Join(home, ".config", "gaur-share", "cluster.key"),
	}
	uri := "gaur://pair?relay=198.51.100.1%3A9876&token=abababababababababababababababababababababababababababababababab&name=Test-Phone"
	if err := runPair(cfg, uri); err != nil {
		t.Fatalf("runPair: %v", err)
	}

	data, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		t.Fatalf("read token: %v", err)
	}
	if strings.TrimSpace(string(data)) != strings.Repeat("ab", 32) {
		t.Fatalf("token = %q", strings.TrimSpace(string(data)))
	}
	info, err := os.Stat(cfg.TokenFile)
	if err != nil {
		t.Fatalf("stat token: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode = %o, want 600", info.Mode().Perm())
	}

	confPath := filepath.Join(home, ".config", "gaur-share", "config.json")
	conf, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if strings.Contains(string(conf), strings.Repeat("ab", 32)) {
		t.Fatal("token must not be written into config.json")
	}
	if !strings.Contains(string(conf), "198.51.100.1:9876") {
		t.Fatalf("relay missing from config: %s", conf)
	}
}

func TestRunPairRejectsWrongScheme(t *testing.T) {
	cfg := Config{TokenFile: filepath.Join(t.TempDir(), "cluster.key")}
	if err := runPair(cfg, "https://example.com"); err == nil {
		t.Fatal("expected an error for a non-gaur URI")
	}
}

// A mistyped or garbage token must be refused, and must not touch an existing
// key. This is the case that destroyed a working cluster: `pair` with
// `token=garbage` overwrote a 512-byte key with 8 bytes and cut the desktop
// off the relay.
func TestRunPairRefusesAGarbageTokenAndKeepsTheOldKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	keyPath := filepath.Join(dir, "cluster.key")
	if err := os.WriteFile(keyPath, []byte("the-real-key-should-survive\n"), 0o600); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	cfg := Config{TokenFile: keyPath}
	err := runPair(cfg, "gaur://pair?token=garbage")
	if err == nil {
		t.Fatal("a non-hex token must be refused")
	}
	data, _ := os.ReadFile(keyPath)
	if strings.TrimSpace(string(data)) != "the-real-key-should-survive" {
		t.Fatalf("the existing key was overwritten: %q", strings.TrimSpace(string(data)))
	}
}

// A truncated-but-hex token is still not a cluster key.
func TestRunPairRefusesAShortHexToken(t *testing.T) {
	cfg := Config{TokenFile: filepath.Join(t.TempDir(), "cluster.key")}
	if err := runPair(cfg, "gaur://pair?token=abcd"); err == nil {
		t.Fatal("a 4-char token must be refused")
	}
	if _, err := os.Stat(cfg.TokenFile); err == nil {
		t.Fatal("no key file should exist for a refused pairing")
	}
}

// Pairing owns relay_address and cluster_token. Every other field in
// config.json belongs to something else and must survive untouched.
func TestRunPairPreservesFieldsItDoesNotOwn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	confPath := filepath.Join(dir, "config.json")
	seed := `{
  "device_name": "Laptop",
  "relay_address": "198.51.100.1:9876",
  "access_key": "ss://chacha20-ietf-poly1305:SECRET@host:443",
  "relay_link": "auto",
  "browse_root": "/home/me"
}`
	if err := os.WriteFile(confPath, []byte(seed), 0o600); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	cfg := Config{TokenFile: filepath.Join(dir, "cluster.key")}
	if err := runPair(cfg, "gaur://pair?relay=203.0.113.9:9876&token="+strings.Repeat("cd", 32)); err != nil {
		t.Fatalf("runPair: %v", err)
	}
	after, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	for _, mustKeep := range []string{"access_key", "ss://chacha20-ietf-poly1305:SECRET@host:443", "relay_link", "auto", "browse_root", "/home/me"} {
		if !strings.Contains(string(after), mustKeep) {
			t.Fatalf("pairing dropped %q from config.json: %s", mustKeep, after)
		}
	}
	if !strings.Contains(string(after), "203.0.113.9:9876") {
		t.Fatalf("new relay address missing: %s", after)
	}
	if strings.Contains(string(after), "198.51.100.1:9876") {
		t.Fatal("the old relay address should have been replaced")
	}
}

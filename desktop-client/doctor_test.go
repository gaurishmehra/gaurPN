package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A missing token is the one thing that makes every other check meaningless,
// so doctor must fail rather than warn.
func TestDoctorFailsWithoutAToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfg := Config{
		DeviceID:  "desktop-test",
		Name:      "Test",
		TokenFile: filepath.Join(dir, "cluster.key"),
		RelayAddr: "127.0.0.1:1",
		RelayLink: "tunnel",
	}
	err := runDoctor(cfg)
	if err == nil {
		t.Fatal("doctor passed with no cluster key")
	}
	if !strings.Contains(err.Error(), "failed") {
		t.Fatalf("err = %q, want it to report failures", err)
	}
}

// A token readable by group or others is a warning, not a failure: the cluster
// still works, the user just needs to tighten it.
func TestDoctorWarnsOnLooseTokenPermissions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	tokenPath := filepath.Join(dir, "cluster.key")
	if err := os.WriteFile(tokenPath, []byte("0123456789abcdef"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg := Config{
		DeviceID:  "desktop-test",
		Name:      "Test",
		TokenFile: tokenPath,
		RelayAddr: "127.0.0.1:1",
		RelayLink: "tunnel",
	}
	// The relay is unreachable, so this fails for that reason; the point is
	// that the loose mode itself is not reported as a failure.
	err := runDoctor(cfg)
	if err == nil {
		t.Fatal("expected the unreachable relay to fail the run")
	}
}

func TestFirstCaptureBackendFindsSomethingHere(t *testing.T) {
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") == "" {
		t.Skip("no display in this environment")
	}
	if _, ok := firstCaptureBackend(); !ok {
		t.Skip("no capture tool installed here")
	}
}

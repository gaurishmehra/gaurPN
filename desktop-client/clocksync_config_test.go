package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadClockSyncFromConfigDefaultsOnAndOptsOut(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")

	if !loadClockSyncFromConfig() {
		t.Fatal("missing config disabled clock sync")
	}
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{"empty object keeps the default", `{}`, true},
		{"explicit true", `{"clock_sync":true}`, true},
		{"explicit false opts out", `{"clock_sync":false}`, false},
		{"malformed config keeps the default", `{`, true},
		{"wrong type keeps the default", `{"clock_sync":"false"}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := loadClockSyncFromConfig(); got != tt.want {
				t.Fatalf("loadClockSyncFromConfig() = %v, want %v", got, tt.want)
			}
		})
	}
}

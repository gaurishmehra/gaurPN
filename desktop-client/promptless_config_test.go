package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAllowPromptlessScreenFailsClosed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".config", "gaur-share")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	if loadAllowPromptlessScreen() {
		t.Fatal("missing config enabled promptless capture")
	}
	if err := os.WriteFile(path, []byte(`{"allow_promptless_screen":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !loadAllowPromptlessScreen() {
		t.Fatal("explicit opt-in was not loaded")
	}
	if err := os.WriteFile(path, []byte(`{"allow_promptless_screen":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadAllowPromptlessScreen() {
		t.Fatal("false config enabled promptless capture")
	}
	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if loadAllowPromptlessScreen() {
		t.Fatal("malformed config enabled promptless capture")
	}
}

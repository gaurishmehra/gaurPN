package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The artwork cache exists because a player emits PropertiesChanged for the
// playback position many times a second, and each one refreshes the whole
// state. Reading and base64-encoding up to 128 KiB of art per position tick is
// the cost this avoids, and re-hashing a file that changed underneath is what
// used to make the change detector fire on every tick.

func TestCachedArtworkReadsOncePerURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cover.png")
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	url := "file://" + path

	art, hash := cachedArtworkFromURL(url)
	if art == "" || hash == "" {
		t.Fatalf("expected artwork for a readable file, got art=%q hash=%q", art, hash)
	}

	// Rewrite the file. The cache must keep serving the value it already
	// resolved, so a player rewriting art mid-track cannot flip the change
	// detector.
	if err := os.WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	artAgain, hashAgain := cachedArtworkFromURL(url)
	if artAgain != art || hashAgain != hash {
		t.Fatalf("cache re-read the file: art %q->%q hash %q->%q", art, artAgain, hash, hashAgain)
	}
}

func TestCachedArtworkCachesAFailedRead(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.png")
	url := "file://" + path

	art, hash := cachedArtworkFromURL(url)
	if art != "" || hash != "" {
		t.Fatalf("a missing file yields no art, got art=%q hash=%q", art, hash)
	}
	// The file appears later in the same session. The cache keeps the empty
	// answer for this URL rather than re-attempting the read on every tick;
	// the player changing track is what introduces a new URL.
	if err := os.WriteFile(path, []byte("late"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if artAgain, _ := cachedArtworkFromURL(url); artAgain != "" {
		t.Fatalf("expected the cached miss, got %q", artAgain)
	}
}

func TestCachedArtworkRejectsNonFileURLs(t *testing.T) {
	for _, url := range []string{"", "http://example.com/a.png", "https://example.com/a.png"} {
		if art, hash := cachedArtworkFromURL(url); art != "" || hash != "" {
			t.Fatalf("%q must not be fetched or read, got art=%q", url, art)
		}
	}
}

func TestCachedArtworkIsBounded(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < artworkCacheLimit+4; i++ {
		path := filepath.Join(dir, "cover"+string(rune('a'+i))+".png")
		if err := os.WriteFile(path, []byte("art"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		cachedArtworkFromURL("file://" + path)
	}
	artworkCache.mu.Lock()
	size := len(artworkCache.entries)
	artworkCache.mu.Unlock()
	if size > artworkCacheLimit {
		t.Fatalf("cache holds %d entries, limit is %d", size, artworkCacheLimit)
	}
}

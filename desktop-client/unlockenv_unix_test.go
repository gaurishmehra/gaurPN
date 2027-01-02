//go:build linux || darwin

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testUnlockSecretPaths(t *testing.T) unlockSecretPaths {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "gaur-share")
	return unlockSecretPaths{
		envFile: filepath.Join(dir, unlockEnvFileName),
		keyFile: filepath.Join(dir, unlockKeyFileName),
	}
}

func requirePrivateMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}

func TestUnlockSecretRoundTripUsesOnlyCiphertextOnDisk(t *testing.T) {
	paths := testUnlockSecretPaths(t)
	password := []byte("  printable ≡ password=with spaces  ")
	if err := setUnlockSecret(paths, password); err != nil {
		t.Fatalf("setUnlockSecret: %v", err)
	}

	sealed, err := os.ReadFile(paths.envFile)
	if err != nil {
		t.Fatalf("read ciphertext: %v", err)
	}
	if bytes.Contains(sealed, password) || bytes.Contains(sealed, []byte(unlockPasswordEnvName)) {
		t.Fatal("plaintext password or env assignment leaked into the encrypted file")
	}
	requirePrivateMode(t, paths.envFile, unlockPrivateFileMode)
	requirePrivateMode(t, paths.keyFile, unlockPrivateFileMode)
	requirePrivateMode(t, filepath.Dir(paths.envFile), unlockPrivateDirMode)

	got, err := readUnlockPassword(paths)
	if err != nil {
		t.Fatalf("readUnlockPassword: %v", err)
	}
	defer wipeBytes(got)
	if !bytes.Equal(got, password) {
		t.Fatal("round trip changed the password")
	}
}

func TestSetUnlockSecretReusesKeyAndChangesNonce(t *testing.T) {
	paths := testUnlockSecretPaths(t)
	if err := setUnlockSecret(paths, []byte("first test password")); err != nil {
		t.Fatalf("first set: %v", err)
	}
	keyBefore, err := os.ReadFile(paths.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	envBefore, err := os.ReadFile(paths.envFile)
	if err != nil {
		t.Fatal(err)
	}

	if err := setUnlockSecret(paths, []byte("second test password")); err != nil {
		t.Fatalf("second set: %v", err)
	}
	keyAfter, err := os.ReadFile(paths.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	envAfter, err := os.ReadFile(paths.envFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(keyBefore, keyAfter) {
		t.Fatal("password change replaced the existing key")
	}
	if bytes.Equal(envBefore, envAfter) {
		t.Fatal("password change did not replace the ciphertext")
	}

	if err := setUnlockSecret(paths, []byte("second test password")); err != nil {
		t.Fatalf("third set: %v", err)
	}
	envThird, err := os.ReadFile(paths.envFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(envAfter, envThird) {
		t.Fatal("encrypting the same password reused a nonce")
	}
	got, err := readUnlockPassword(paths)
	if err != nil {
		t.Fatalf("read after rotation: %v", err)
	}
	defer wipeBytes(got)
	if string(got) != "second test password" {
		t.Fatal("password change returned the wrong credential")
	}
}

func TestReadPrivateFileRejectsPermissionsSymlinksAndOverflow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	if err := os.WriteFile(path, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateFile(path, 5); err == nil || !strings.Contains(err.Error(), "group or other") {
		t.Fatalf("group-readable file error = %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateFile(path, 4); err == nil {
		t.Fatal("oversized read was accepted")
	}
	data, err := readPrivateFile(path, 5)
	if err != nil || string(data) != "12345" {
		t.Fatalf("valid private read = %q, %v", data, err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateFile(link, 5); err == nil {
		t.Fatal("symlink was followed for a private credential")
	}
}

func TestClearUnlockSecretRemovesBothFiles(t *testing.T) {
	paths := testUnlockSecretPaths(t)
	if err := setUnlockSecret(paths, []byte("test password")); err != nil {
		t.Fatal(err)
	}
	if err := clearUnlockSecret(paths); err != nil {
		t.Fatalf("clear: %v", err)
	}
	for _, path := range []string{paths.envFile, paths.keyFile} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists or stat failed unexpectedly: %v", path, err)
		}
	}
	if _, err := readUnlockPassword(paths); !errors.Is(err, errUnlockNotConfigured) {
		t.Fatalf("read after clear error = %v", err)
	}
	if err := clearUnlockSecret(paths); err != nil {
		t.Fatalf("clearing an absent credential should be idempotent: %v", err)
	}
}

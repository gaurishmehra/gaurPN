//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUnlockExecutablePathsAreAbsolute(t *testing.T) {
	for _, path := range []string{hyprctlExecutable, wtypeExecutable, hyprlockExecutable} {
		if !filepath.IsAbs(path) {
			t.Fatalf("executable path %q is not absolute", path)
		}
	}
}

func TestVerifyRootExecutableRejectsUserOwnedFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root owns every file in this test environment")
	}
	path := filepath.Join(t.TempDir(), "wtype")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verifyRootExecutable(path); err == nil || !strings.Contains(err.Error(), "root-owned") {
		t.Fatalf("user-owned executable error = %v", err)
	}
}

func TestDefaultUnlockSecretPathsRequiresAbsoluteHome(t *testing.T) {
	for _, home := range []string{"relative/home", ""} {
		t.Setenv("HOME", home)
		if _, err := defaultUnlockSecretPaths(); err == nil {
			t.Fatalf("HOME=%q produced a credential path", home)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths, err := defaultUnlockSecretPaths()
	if err != nil {
		t.Fatalf("absolute HOME rejected: %v", err)
	}
	wantDir := filepath.Join(home, ".config", "gaur-share")
	if filepath.Dir(paths.envFile) != wantDir || filepath.Dir(paths.keyFile) != wantDir {
		t.Fatalf("credential paths = %+v, want directory %s", paths, wantDir)
	}
}

func TestUnlockClearDoesNotTouchWorkingDirectoryWhenHomeIsInvalid(t *testing.T) {
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWD) }()
	for _, name := range []string{unlockEnvFileName, unlockKeyFileName} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("do not remove"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", "relative/home")
	if err := runUnlockSecretClear(); err == nil {
		t.Fatal("clear accepted a relative home")
	}
	for _, name := range []string{unlockEnvFileName, unlockKeyFileName} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != "do not remove" {
			t.Fatalf("working-directory file %s was touched: %q, %v", name, data, err)
		}
	}
}

func TestEnsureUnlockPrivateDirRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureUnlockPrivateDir(filepath.Join(link, "unlock.env.enc")); err == nil {
		t.Fatal("symlinked credential directory was accepted")
	}
}

func writeFakeProc(t *testing.T, root string, pid int, comm, executable, instance string) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environ := "PATH=/usr/bin\x00HYPRLAND_INSTANCE_SIGNATURE=" + instance + "\x00"
	if err := os.WriteFile(filepath.Join(dir, "environ"), []byte(environ), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
}

func TestHyprlockRunningRequiresUniqueMatchingInstance(t *testing.T) {
	root := t.TempDir()
	instance := "test-instance"
	running, err := hyprlockRunningAt(context.Background(), root, hyprlockExecutable, instance, os.Getuid())
	if err != nil || running {
		t.Fatalf("empty proc = %v, %v", running, err)
	}
	writeFakeProc(t, root, 100, "hyprlock", hyprlockExecutable, "another-instance")
	running, err = hyprlockRunningAt(context.Background(), root, hyprlockExecutable, instance, os.Getuid())
	if err != nil || running {
		t.Fatalf("other instance = %v, %v", running, err)
	}
	writeFakeProc(t, root, 101, "hyprlock", hyprlockExecutable, instance)
	running, err = hyprlockRunningAt(context.Background(), root, hyprlockExecutable, instance, os.Getuid())
	if err != nil || !running {
		t.Fatalf("matching instance = %v, %v", running, err)
	}
	writeFakeProc(t, root, 102, "hyprlock", hyprlockExecutable, instance)
	if _, err := hyprlockRunningAt(context.Background(), root, hyprlockExecutable, instance, os.Getuid()); err == nil || !strings.Contains(err.Error(), "multiple") {
		t.Fatalf("ambiguous processes error = %v", err)
	}
}

func TestHyprlockRunningRejectsUnexpectedExecutable(t *testing.T) {
	root := t.TempDir()
	writeFakeProc(t, root, 100, "hyprlock", "/tmp/not-hyprlock", "test-instance")
	if _, err := hyprlockRunningAt(context.Background(), root, hyprlockExecutable, "test-instance", os.Getuid()); err == nil || !strings.Contains(err.Error(), "unexpected executable") {
		t.Fatalf("unexpected executable error = %v", err)
	}
}

func TestTypeHyprlockPasswordStopsOnUnlockDuringInput(t *testing.T) {
	_, executable := installFakeWtype(t)
	script := "#!/bin/sh\ncat >/dev/null\nsleep 30\n"
	if err := os.WriteFile(executable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := 0
	lockState := func(context.Context) (bool, error) {
		calls++
		return calls == 1, nil
	}
	started := time.Now()
	err := typeHyprlockPasswordWithExecutable(
		context.Background(),
		executable,
		[]byte("test password"),
		lockState,
		time.Millisecond,
	)
	if err == nil || !strings.Contains(err.Error(), "partial input") {
		t.Fatalf("lock transition error = %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("input was not killed promptly: %s", elapsed)
	}
}

func runConcurrentUnlockOperations(ops ...func() error) []error {
	start := make(chan struct{})
	errs := make(chan error, len(ops))
	var wg sync.WaitGroup
	for _, op := range ops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- op()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	var out []error
	for err := range errs {
		out = append(out, err)
	}
	return out
}

func requireOnlyCredentialBusyErrors(t *testing.T, errs []error) {
	t.Helper()
	for _, err := range errs {
		if err != nil && !errors.Is(err, errUnlockCredentialBusy) {
			t.Fatalf("credential operation failed: %v", err)
		}
	}
}

func TestConcurrentFirstTimeSetKeepKeyAndCiphertextPaired(t *testing.T) {
	paths := testUnlockSecretPaths(t)
	passwords := make([][]byte, 8)
	ops := make([]func() error, len(passwords))
	valid := map[string]bool{}
	for i := range passwords {
		passwords[i] = []byte(fmt.Sprintf("test-password-%d", i))
		valid[string(passwords[i])] = true
		ops[i] = func() error { return setUnlockSecret(paths, passwords[i]) }
	}
	errs := runConcurrentUnlockOperations(ops...)
	requireOnlyCredentialBusyErrors(t, errs)
	got, err := readUnlockPassword(paths)
	if err != nil {
		t.Fatalf("read after concurrent setup: %v", err)
	}
	defer wipeBytes(got)
	if !valid[string(got)] {
		t.Fatal("concurrent setup left an unknown or mismatched credential")
	}
}

func TestConcurrentSetAndClearLeaveConsistentState(t *testing.T) {
	paths := testUnlockSecretPaths(t)
	for i := 0; i < 12; i++ {
		password := []byte(fmt.Sprintf("test-password-%d", i))
		errs := runConcurrentUnlockOperations(
			func() error { return setUnlockSecret(paths, password) },
			func() error { return clearUnlockSecret(paths) },
		)
		requireOnlyCredentialBusyErrors(t, errs)
		got, err := readUnlockPassword(paths)
		if errors.Is(err, errUnlockNotConfigured) {
			for _, path := range []string{paths.envFile, paths.keyFile} {
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("iteration %d: %s exists after clear: %v", i, path, statErr)
				}
			}
			continue
		}
		if err != nil {
			t.Fatalf("iteration %d left mismatched files: %v", i, err)
		}
		if !bytes.Equal(got, password) {
			wipeBytes(got)
			t.Fatalf("iteration %d returned the wrong credential", i)
		}
		wipeBytes(got)
	}
}

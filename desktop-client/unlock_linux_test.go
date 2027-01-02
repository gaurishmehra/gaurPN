//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseHyprLockedRequiresExplicitBoolean(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    bool
		wantErr bool
	}{
		{name: "locked", input: `{"locked":true}`, want: true},
		{name: "unlocked", input: `{"locked":false}`, want: false},
		{name: "missing", input: `{}`, wantErr: true},
		{name: "null", input: `null`, wantErr: true},
		{name: "wrong type", input: `{"locked":"true"}`, wantErr: true},
		{name: "malformed", input: `{`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseHyprLocked([]byte(tc.input))
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("locked = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDesktopUnlockRefusesToReadCredentialWhileUnlocked(t *testing.T) {
	readCalled := false
	typeCalled := false
	deps := desktopUnlockDeps{
		lockState: func(context.Context) (bool, error) { return false, nil },
		readPassword: func() ([]byte, error) {
			readCalled = true
			return []byte("must not be read"), nil
		},
		typePassword: func(context.Context, []byte) error {
			typeCalled = true
			return nil
		},
	}
	err := runDesktopUnlockAttempt(context.Background(), deps)
	if err == nil || !strings.Contains(err.Error(), "refusing to read") {
		t.Fatalf("error = %v", err)
	}
	if readCalled || typeCalled {
		t.Fatalf("readCalled = %v, typeCalled = %v; credential path ran while unlocked", readCalled, typeCalled)
	}
}

func TestDesktopUnlockDecryptsOnlyAfterLockCheckAndWipesPassword(t *testing.T) {
	states := []bool{true, true, false}
	lockCalls := 0
	events := []string{}
	password := []byte("test password")
	deps := desktopUnlockDeps{
		lockState: func(context.Context) (bool, error) {
			if lockCalls >= len(states) {
				t.Fatalf("unexpected lock check %d", lockCalls+1)
			}
			state := states[lockCalls]
			lockCalls++
			return state, nil
		},
		readPassword: func() ([]byte, error) {
			events = append(events, "decrypt")
			return password, nil
		},
		typePassword: func(_ context.Context, got []byte) error {
			events = append(events, "type")
			if !bytes.Equal(got, []byte("test password")) {
				t.Fatal("typed password differs from decrypted password")
			}
			return nil
		},
		confirmTimeout:  time.Second,
		confirmInterval: time.Millisecond,
	}
	if err := runDesktopUnlockAttempt(context.Background(), deps); err != nil {
		t.Fatalf("unlock attempt: %v", err)
	}
	if lockCalls != 3 {
		t.Fatalf("lock checks = %d, want initial, post-decrypt, and confirmation", lockCalls)
	}
	if strings.Join(events, ",") != "decrypt,type" {
		t.Fatalf("events = %v", events)
	}
	for i, b := range password {
		if b != 0 {
			t.Fatalf("password byte %d was not wiped", i)
		}
	}
}

func TestDesktopUnlockRechecksLockAfterDecryption(t *testing.T) {
	states := []bool{true, false}
	lockCalls := 0
	typeCalled := false
	deps := desktopUnlockDeps{
		lockState: func(context.Context) (bool, error) {
			state := states[lockCalls]
			lockCalls++
			return state, nil
		},
		readPassword: func() ([]byte, error) { return []byte("test password"), nil },
		typePassword: func(context.Context, []byte) error {
			typeCalled = true
			return nil
		},
	}
	err := runDesktopUnlockAttempt(context.Background(), deps)
	if err == nil || !strings.Contains(err.Error(), "no password was entered") {
		t.Fatalf("error = %v", err)
	}
	if typeCalled {
		t.Fatal("password was typed after the desktop independently unlocked")
	}
}

func TestDesktopUnlockReportsRejectedPassword(t *testing.T) {
	deps := desktopUnlockDeps{
		lockState:       func(context.Context) (bool, error) { return true, nil },
		readPassword:    func() ([]byte, error) { return []byte("wrong test password"), nil },
		typePassword:    func(context.Context, []byte) error { return nil },
		confirmTimeout:  5 * time.Millisecond,
		confirmInterval: time.Millisecond,
	}
	err := runDesktopUnlockAttempt(context.Background(), deps)
	if err == nil || !strings.Contains(err.Error(), "still locked") {
		t.Fatalf("error = %v", err)
	}
}

func TestDesktopUnlockStopsOnCredentialAndTypingErrors(t *testing.T) {
	t.Run("credential", func(t *testing.T) {
		sentinel := errors.New("test decrypt failure")
		typeCalled := false
		deps := desktopUnlockDeps{
			lockState:    func(context.Context) (bool, error) { return true, nil },
			readPassword: func() ([]byte, error) { return nil, sentinel },
			typePassword: func(context.Context, []byte) error { typeCalled = true; return nil },
		}
		if err := runDesktopUnlockAttempt(context.Background(), deps); !errors.Is(err, sentinel) {
			t.Fatalf("error = %v", err)
		}
		if typeCalled {
			t.Fatal("typing ran after decryption failed")
		}
	})
	t.Run("typing", func(t *testing.T) {
		sentinel := errors.New("test wtype failure")
		lockCalls := 0
		deps := desktopUnlockDeps{
			lockState: func(context.Context) (bool, error) {
				lockCalls++
				return true, nil
			},
			readPassword: func() ([]byte, error) { return []byte("test password"), nil },
			typePassword: func(context.Context, []byte) error { return sentinel },
		}
		if err := runDesktopUnlockAttempt(context.Background(), deps); !errors.Is(err, sentinel) {
			t.Fatalf("error = %v", err)
		}
		if lockCalls != 2 {
			t.Fatalf("lock checks = %d, want no confirmation after typing failed", lockCalls)
		}
	})
}

func TestDesktopUnlockCooldownFailurePreventsTyping(t *testing.T) {
	sentinel := errors.New("test cooldown")
	typeCalled := false
	deps := desktopUnlockDeps{
		lockState:    func(context.Context) (bool, error) { return true, nil },
		readPassword: func() ([]byte, error) { return []byte("test password"), nil },
		beforeType:   func() error { return sentinel },
		typePassword: func(context.Context, []byte) error {
			typeCalled = true
			return nil
		},
	}
	if err := runDesktopUnlockAttempt(context.Background(), deps); !errors.Is(err, sentinel) {
		t.Fatalf("error = %v", err)
	}
	if typeCalled {
		t.Fatal("password was typed during the unlock cooldown")
	}
}

func TestRecordDesktopUnlockAttemptEnforcesPersistentCooldown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gaur-share", "unlock.attempt")
	start := time.Unix(1_800_000_000, 0)
	if err := recordDesktopUnlockAttempt(path, start); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if err := recordDesktopUnlockAttempt(path, start.Add(5*time.Second)); err == nil || !strings.Contains(err.Error(), "cooldown") {
		t.Fatalf("attempt inside cooldown error = %v", err)
	}
	if err := recordDesktopUnlockAttempt(path, start.Add(-time.Second)); err == nil || !strings.Contains(err.Error(), "backwards") {
		t.Fatalf("clock rollback error = %v", err)
	}
	if err := recordDesktopUnlockAttempt(path, start.Add(desktopUnlockAttemptCooldown+time.Second)); err != nil {
		t.Fatalf("attempt after cooldown: %v", err)
	}
	requirePrivateMode(t, path, unlockPrivateFileMode)
	requirePrivateMode(t, filepath.Dir(path), unlockPrivateDirMode)
}

func TestRecordDesktopUnlockAttemptFailsClosedOnMalformedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unlock.attempt")
	if err := os.WriteFile(path, []byte("not-a-timestamp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recordDesktopUnlockAttempt(path, time.Now()); err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("malformed state error = %v", err)
	}
}

func TestAcquireDesktopUnlockLockSerializesAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gaur-share", "unlock.lock")
	release, err := acquireDesktopUnlockLock(path)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	second, err := acquireDesktopUnlockLock(path)
	if err == nil {
		second()
		release()
		t.Fatal("second unlock attempt acquired the same lock")
	}
	if !errors.Is(err, errDesktopUnlockBusy) {
		release()
		t.Fatalf("second lock error = %v", err)
	}
	release()

	second, err = acquireDesktopUnlockLock(path)
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	second()
	requirePrivateMode(t, path, unlockPrivateFileMode)
	requirePrivateMode(t, filepath.Dir(path), unlockPrivateDirMode)
}

func installFakeWtype(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture")
	if err := os.Mkdir(capture, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$UNLOCK_CAPTURE_DIR/argv\"\ncat > \"$UNLOCK_CAPTURE_DIR/stdin\"\n"
	if err := os.WriteFile(filepath.Join(dir, "wtype"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UNLOCK_CAPTURE_DIR", capture)
	return capture, filepath.Join(dir, "wtype")
}

func TestTypeHyprlockPasswordUsesStdinNotArgv(t *testing.T) {
	capture, executable := installFakeWtype(t)
	password := []byte("test ≡ password with spaces")
	lockState := func(context.Context) (bool, error) { return true, nil }
	if err := typeHyprlockPasswordWithExecutable(context.Background(), executable, password, lockState, time.Millisecond); err != nil {
		t.Fatalf("typeHyprlockPassword: %v", err)
	}
	argv, err := os.ReadFile(filepath.Join(capture, "argv"))
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := "-d\n12\n-\n-k\nReturn\n"
	if string(argv) != wantArgv {
		t.Fatalf("wtype argv = %q, want %q", argv, wantArgv)
	}
	if bytes.Contains(argv, password) {
		t.Fatal("password leaked into wtype argv")
	}
	stdin, err := os.ReadFile(filepath.Join(capture, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stdin, password) {
		t.Fatalf("wtype stdin = %q, want the exact password bytes", stdin)
	}
}

func TestTypeHyprlockPasswordRejectsControlsBeforeExec(t *testing.T) {
	capture, executable := installFakeWtype(t)
	lockState := func(context.Context) (bool, error) { return true, nil }
	if err := typeHyprlockPasswordWithExecutable(context.Background(), executable, []byte("bad\npassword"), lockState, time.Millisecond); err == nil {
		t.Fatal("control character was accepted")
	}
	if _, err := os.Stat(filepath.Join(capture, "argv")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wtype ran for invalid input: %v", err)
	}
}

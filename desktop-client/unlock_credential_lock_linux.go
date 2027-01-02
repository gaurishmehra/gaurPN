//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

var errUnlockCredentialBusy = errors.New("another unlock credential operation is already running")

func withUnlockCredentialLock(paths unlockSecretPaths, fn func() error) error {
	envDir := filepath.Dir(paths.envFile)
	if envDir != filepath.Dir(paths.keyFile) {
		return errors.New("unlock credential and key must share one private directory")
	}
	lockPath := filepath.Join(envDir, "unlock.credential.lock")
	if err := ensureUnlockPrivateDir(lockPath); err != nil {
		return fmt.Errorf("secure credential lock directory: %w", err)
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, unlockPrivateFileMode)
	if err != nil {
		return fmt.Errorf("open credential lock: %w", err)
	}
	defer file.Close()
	if err := file.Chmod(unlockPrivateFileMode); err != nil {
		return fmt.Errorf("secure credential lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return errUnlockCredentialBusy
		}
		return fmt.Errorf("lock unlock credential: %w", err)
	}
	defer func() { _ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN) }()
	return fn()
}

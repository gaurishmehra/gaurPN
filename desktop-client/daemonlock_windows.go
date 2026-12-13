//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func daemonLockPath() string {
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "gaur-share", "daemon.lock")
}

// acquireDaemonLock opens the lock file with no sharing, which is the Windows
// equivalent of an exclusive advisory lock: a second daemon's CreateFile fails
// while the first holds the handle, and the handle closes with the process.
//
// A daemon that finds the lock held retries until it can take over, for the
// same reason the POSIX path blocks: the caller watches this process to decide
// whether sharing is on, so exiting would report a state that is not true.
func acquireDaemonLock(path string) (release func(), waited bool, err error) {
	if path == "" {
		return func() {}, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return func() {}, false, fmt.Errorf("lock dir: %w", err)
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return func() {}, false, fmt.Errorf("lock path: %w", err)
	}
	// 32 is ERROR_SHARING_VIOLATION, which syscall does not name.
	const errorSharingViolation = syscall.Errno(32)
	waited = false
	for {
		handle, err := syscall.CreateFile(
			name,
			syscall.GENERIC_READ|syscall.GENERIC_WRITE,
			0, // no sharing: a second daemon cannot open it
			nil,
			syscall.OPEN_ALWAYS,
			syscall.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		if err == nil {
			return func() { _ = syscall.CloseHandle(handle) }, waited, nil
		}
		if err != errorSharingViolation && err != syscall.ERROR_ACCESS_DENIED {
			return func() {}, waited, fmt.Errorf("lock: %w", err)
		}
		if !waited {
			waited = true
			fmt.Println("Another gaur-share daemon is running; waiting to take over when it stops")
		}
		time.Sleep(2 * time.Second)
	}
}

// probeDaemonLock reports whether a daemon currently holds the lock, without
// waiting: it makes one attempt to open the file without sharing.
func probeDaemonLock(path string) (held bool, err error) {
	if path == "" {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	const errorSharingViolation = syscall.Errno(32)
	handle, err := syscall.CreateFile(
		name,
		syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		0,
		nil,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		if err == errorSharingViolation || err == syscall.ERROR_ACCESS_DENIED {
			return true, nil
		}
		return false, err
	}
	_ = syscall.CloseHandle(handle)
	return false, nil
}

//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// daemonLockPath is the file the daemon holds for its lifetime. It lives next
// to the other cluster state rather than in /tmp, so it survives a reboot
// cleanup and lands in a directory the user owns.
func daemonLockPath() string {
	if base := os.Getenv("XDG_RUNTIME_DIR"); base != "" {
		return filepath.Join(base, "gaur-share", "daemon.lock")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cache", "gaur-share", "daemon.lock")
}

// acquireDaemonLock takes an exclusive advisory lock for the daemon's
// lifetime. The kernel drops it when the process dies, so a killed daemon
// never leaves a lock that blocks the next one.
//
// This exists because two daemons share one device id. The relay keeps one
// peer per id, so a second registration evicts the first, the evicted one
// reconnects, and the two trade the slot forever. From the phone that reads as
// a link that drops every few seconds, which is indistinguishable from a bad
// network until you look at the processes.
//
// A daemon that finds the lock held does not exit: it waits, and takes over
// when the holder dies. That is deliberate. Quickshell spawns the daemon and
// drives its share UI from whether that child is alive, so exiting on a
// restart would report "sharing off" while a daemon is answering the relay.
// Waiting costs one sleeping process and no wakeups, and it turns a crashed
// daemon into a handover instead of an outage.
func acquireDaemonLock(path string) (release func(), waited bool, err error) {
	if path == "" {
		return func() {}, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return func() {}, false, fmt.Errorf("lock dir: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}, false, fmt.Errorf("lock file: %w", err)
	}
	waited = false
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err != syscall.EWOULDBLOCK {
			_ = file.Close()
			return func() {}, false, fmt.Errorf("lock: %w", err)
		}
		waited = true
		fmt.Println("Another gaur-share daemon is running; waiting to take over when it stops")
		// Blocking wait. The kernel parks this thread, so the process is
		// idle until the current holder goes away.
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
			_ = file.Close()
			return func() {}, false, fmt.Errorf("lock: %w", err)
		}
	}
	// The pid makes a stale file obvious to a human reading it.
	_ = file.Truncate(0)
	_, _ = file.WriteAt([]byte(fmt.Sprintf("%d\n", os.Getpid())), 0)
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, waited, nil
}

// probeDaemonLock reports whether a daemon currently holds the lock, without
// waiting for it. acquireDaemonLock deliberately blocks so a second daemon can
// take over, which makes it unusable for a question like "is one running".
func probeDaemonLock(path string) (held bool, err error) {
	if path == "" {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if err == syscall.EWOULDBLOCK {
			return true, nil
		}
		return false, err
	}
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return false, nil
}

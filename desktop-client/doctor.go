package main

// `gaur-share doctor`: check this machine's half of the cluster and say what is
// wrong in one pass.
//
// Every failure in this client fails quietly by design — a token file with the
// wrong mode still works, a missing capture tool only matters the first time
// someone asks for a screenshot, and an allowlist with a typo looks like "no
// commands configured". Finding those one at a time, from a log, is how an
// afternoon disappears. This walks the same code paths the features use and
// reports the state.
//
// It never prints a secret: token and key checks report presence, size and
// ownership only.

import (
	"fmt"
	"os"
	"os/exec"
)

type doctorResult struct {
	label  string
	detail string
	level  doctorLevel
}

type doctorLevel int

const (
	doctorPass doctorLevel = iota
	doctorWarn
	doctorFail
)

func (l doctorLevel) marker() string {
	switch l {
	case doctorFail:
		return "FAIL"
	case doctorWarn:
		return "warn"
	default:
		return "ok"
	}
}

func runDoctor(cfg Config) error {
	var results []doctorResult
	add := func(label, detail string, level doctorLevel) {
		results = append(results, doctorResult{label, detail, level})
	}

	// Identity.
	if cfg.DeviceID == "" {
		add("device id", "missing; run any command to create one", doctorFail)
	} else {
		add("device id", cfg.DeviceID, doctorPass)
	}
	if cfg.Name == "" {
		add("device name", "empty; peers will see a blank row", doctorWarn)
	} else {
		add("device name", cfg.Name, doctorPass)
	}

	// Cluster token: presence, size and ownership, never the value.
	tokenPath := cfg.TokenFile
	if tokenPath == "" {
		tokenPath = defaultTokenFile()
	}
	if info, err := os.Stat(tokenPath); err != nil {
		add("cluster token", fmt.Sprintf("%s is not readable: %v", tokenPath, err), doctorFail)
	} else if info.Size() == 0 {
		add("cluster token", tokenPath+" is empty", doctorFail)
	} else if info.Mode().Perm()&0o077 != 0 {
		add("cluster token",
			fmt.Sprintf("%s is mode %04o; tighten it to 0600", tokenPath, info.Mode().Perm()),
			doctorWarn)
	} else {
		add("cluster token", fmt.Sprintf("%s, %d bytes, mode 0600", tokenPath, info.Size()), doctorPass)
	}

	// Relay route and reachability. The mailbox query is the cheapest
	// authenticated call there is, so success proves the route, the link and
	// the token at once.
	if addr, err := ensureRelayAddr(cfg); err != nil {
		add("relay route", err.Error(), doctorFail)
	} else {
		route := "tunnel"
		if addr != cfg.RelayAddr {
			route = "access key through " + addr
		}
		add("relay route", fmt.Sprintf("%s (%s)", cfg.RelayAddr, route), doctorPass)
		if status, err := fetchMailboxStatus(cfg, cfg.DeviceID); err != nil {
			add("relay auth", err.Error(), doctorFail)
		} else {
			add("relay auth", fmt.Sprintf("accepted; %d item(s) queued for this device", status.Entries), doctorPass)
		}
	}

	// Screen capture: report the backend without taking a picture.
	if backend, ok := firstCaptureBackend(); ok {
		add("screen capture", backend, doctorPass)
	} else {
		add("screen capture",
			"no capture tool installed ("+backendNames()+"); screenshot requests will be declined",
			doctorWarn)
	}

	// Command allowlist.
	path := defaultCommandBookPath()
	if book, err := loadCommandBook(path); err != nil {
		add("commands", err.Error(), doctorFail)
	} else if book.len() == 0 {
		add("commands", "none configured ("+path+")", doctorWarn)
	} else {
		names := book.sortedNames()
		add("commands", fmt.Sprintf("%d available: %v", len(names), names), doctorPass)
	}

	// Daemon: is one already holding the lock? Taking the lock for an instant
	// answers that without disturbing it, because the holder keeps its own.
	if held, err := probeDaemonLock(daemonLockPath()); err != nil {
		add("daemon", err.Error(), doctorWarn)
	} else if held {
		add("daemon", "running", doctorPass)
	} else {
		add("daemon", "not running; sharing is off until something starts it", doctorWarn)
	}

	failures := 0
	warnings := 0
	for _, result := range results {
		fmt.Printf("  %-4s %-14s %s\n", result.level.marker(), result.label, result.detail)
		switch result.level {
		case doctorFail:
			failures++
		case doctorWarn:
			warnings++
		}
	}
	fmt.Println()
	switch {
	case failures > 0:
		return fmt.Errorf("%d check(s) failed, %d warning(s)", failures, warnings)
	case warnings > 0:
		fmt.Printf("%d warning(s); nothing here stops transfers.\n", warnings)
	default:
		fmt.Println("Everything checks out.")
	}
	return nil
}

// firstCaptureBackend reports a usable capture tool without running it.
func firstCaptureBackend() (string, bool) {
	for _, backend := range captureBackends {
		if _, err := exec.LookPath(backend.name); err == nil {
			return backend.name, true
		}
	}
	return "", false
}

//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCleanInputExitWinsLockTransitionRace(t *testing.T) {
	capture, executable := installFakeWtype(t)
	script := "#!/bin/sh\ncat >/dev/null\ntouch \"$UNLOCK_CAPTURE_DIR/done\"\n"
	if err := os.WriteFile(executable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(capture, "done")
	lockState := func(context.Context) (bool, error) {
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, err := os.Stat(done); err == nil {
				return false, nil
			}
			if time.Now().After(deadline) {
				return false, errors.New("fake input did not finish")
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := typeHyprlockPasswordWithExecutable(
		context.Background(),
		executable,
		[]byte("test password"),
		lockState,
		time.Hour,
	); err != nil {
		t.Fatalf("clean input exit was misreported: %v", err)
	}
}

func TestUnlockHelperProcess(t *testing.T) {
	if os.Getenv("GAUR_UNLOCK_HELPER") != "1" {
		return
	}
	err := typeHyprlockPasswordWithExecutable(
		context.Background(),
		os.Getenv("GAUR_FAKE_WTYPE"),
		[]byte("test password"),
		func(context.Context) (bool, error) { return true, nil },
		time.Hour,
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func TestParentDeathKillsInputProcess(t *testing.T) {
	_, executable := installFakeWtype(t)
	script := "#!/bin/sh\necho $$ > \"$UNLOCK_CAPTURE_DIR/input.pid\"\ncat >/dev/null\nexec sleep 30\n"
	if err := os.WriteFile(executable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	helper := exec.Command(os.Args[0], "-test.run=^TestUnlockHelperProcess$")
	helper.Env = append(os.Environ(),
		"GAUR_UNLOCK_HELPER=1",
		"GAUR_FAKE_WTYPE="+executable,
	)
	helper.Stderr = &stderr
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer helper.Process.Kill()
	inputPID := waitForInputPID(t, filepath.Join(os.Getenv("UNLOCK_CAPTURE_DIR"), "input.pid"))
	defer syscall.Kill(inputPID, syscall.SIGKILL)

	if err := helper.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	waitErr := helper.Wait()
	if waitErr == nil || helper.ProcessState.ExitCode() >= 0 {
		t.Fatalf("helper exited instead of being killed: %v, stderr=%s", waitErr, stderr.String())
	}
	waitForProcessExit(t, inputPID)
}

func waitForInputPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if parseErr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("input PID was not published: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForProcessExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	path := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	for {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err == nil {
			text := string(data)
			if end := strings.LastIndex(text, ")"); end >= 0 && end+2 < len(text) {
				state := text[end+2 : end+3]
				if state == "Z" || state == "X" {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("input process %d survived helper death: %s", pid, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

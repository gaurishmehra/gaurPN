//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	desktopUnlockOverallTimeout  = 30 * time.Second
	desktopUnlockConfirmTimeout  = 8 * time.Second
	desktopUnlockConfirmEvery    = 100 * time.Millisecond
	desktopUnlockAttemptCooldown = 30 * time.Second
	desktopUnlockInputPollEvery  = 20 * time.Millisecond
	desktopUnlockInputExitGrace  = 25 * time.Millisecond
	unlockToolOutputLimit        = 4096

	hyprctlExecutable  = "/usr/bin/hyprctl"
	wtypeExecutable    = "/usr/bin/wtype"
	hyprlockExecutable = "/usr/bin/hyprlock"
)

var errDesktopUnlockBusy = errors.New("another desktop unlock attempt is already running")

type desktopUnlockDeps struct {
	lockState       func(context.Context) (bool, error)
	readPassword    func() ([]byte, error)
	beforeType      func() error
	typePassword    func(context.Context, []byte) error
	confirmTimeout  time.Duration
	confirmInterval time.Duration
}

func defaultDesktopUnlockDeps(paths unlockSecretPaths) desktopUnlockDeps {
	return desktopUnlockDeps{
		lockState:       hyprlockLocked,
		readPassword:    func() ([]byte, error) { return readUnlockPassword(paths) },
		typePassword:    typeHyprlockPassword,
		confirmTimeout:  desktopUnlockConfirmTimeout,
		confirmInterval: desktopUnlockConfirmEvery,
	}
}

func runDesktopUnlock(ctx context.Context) error {
	paths, err := defaultUnlockSecretPaths()
	if err != nil {
		return err
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("locate unlock lock file: %w", err)
	}
	if !filepath.IsAbs(cache) {
		return errors.New("cache directory for unlock state must be an absolute path")
	}
	if err := verifyUnlockExecutables(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, desktopUnlockOverallTimeout)
	defer cancel()
	lockDir := filepath.Join(cache, "gaur-share")
	release, err := acquireDesktopUnlockLock(filepath.Join(lockDir, "unlock.lock"))
	if err != nil {
		return err
	}
	defer release()
	deps := defaultDesktopUnlockDeps(paths)
	deps.beforeType = func() error {
		return recordDesktopUnlockAttempt(filepath.Join(lockDir, "unlock.attempt"), time.Now())
	}
	return runDesktopUnlockAttempt(ctx, deps)
}

func runDesktopUnlockAttempt(ctx context.Context, deps desktopUnlockDeps) error {
	locked, err := deps.lockState(ctx)
	if err != nil {
		return fmt.Errorf("confirm desktop lock state: %w", err)
	}
	if !locked {
		return errors.New("desktop is not locked; refusing to read the unlock credential")
	}

	// This is the only call that reads the key and decrypts the env file. The
	// daemon does not decrypt anything at startup or while idle.
	password, err := deps.readPassword()
	if err != nil {
		return err
	}
	defer wipeBytes(password)

	locked, err = deps.lockState(ctx)
	if err != nil {
		return fmt.Errorf("recheck desktop lock state: %w", err)
	}
	if !locked {
		return errors.New("desktop unlocked before authentication; no password was entered")
	}
	if deps.beforeType != nil {
		if err := deps.beforeType(); err != nil {
			return err
		}
	}
	if err := deps.typePassword(ctx, password); err != nil {
		return err
	}

	confirmTimeout := deps.confirmTimeout
	if confirmTimeout <= 0 {
		confirmTimeout = desktopUnlockConfirmTimeout
	}
	confirmInterval := deps.confirmInterval
	if confirmInterval <= 0 {
		confirmInterval = desktopUnlockConfirmEvery
	}
	timer := time.NewTimer(confirmTimeout)
	defer timer.Stop()
	ticker := time.NewTicker(confirmInterval)
	defer ticker.Stop()
	for {
		locked, err = deps.lockState(ctx)
		if err != nil {
			return fmt.Errorf("verify desktop unlock: %w", err)
		}
		if !locked {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("verify desktop unlock: %w", ctx.Err())
		case <-timer.C:
			return errors.New("desktop is still locked; the password was rejected or Hyprlock did not accept the input")
		case <-ticker.C:
		}
	}
}

func acquireDesktopUnlockLock(path string) (func(), error) {
	if err := ensureUnlockPrivateDir(path); err != nil {
		return nil, fmt.Errorf("secure unlock lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, unlockPrivateFileMode)
	if err != nil {
		return nil, fmt.Errorf("open unlock lock file: %w", err)
	}
	if err := file.Chmod(unlockPrivateFileMode); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure unlock lock file: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errDesktopUnlockBusy
		}
		return nil, fmt.Errorf("lock desktop unlock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
		_ = file.Close()
	}, nil
}

func recordDesktopUnlockAttempt(path string, now time.Time) error {
	if err := ensureUnlockPrivateDir(path); err != nil {
		return fmt.Errorf("secure unlock attempt directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, unlockPrivateFileMode)
	if err != nil {
		return fmt.Errorf("open unlock attempt state: %w", err)
	}
	defer file.Close()
	if err := file.Chmod(unlockPrivateFileMode); err != nil {
		return fmt.Errorf("secure unlock attempt state: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return errDesktopUnlockBusy
		}
		return fmt.Errorf("lock unlock attempt state: %w", err)
	}
	defer func() { _ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN) }()

	data, err := io.ReadAll(io.LimitReader(file, 64))
	if err != nil {
		return fmt.Errorf("read unlock attempt state: %w", err)
	}
	if len(data) > 0 {
		lastUnix, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
		if err != nil {
			return errors.New("unlock attempt state is malformed; refusing to bypass the cooldown")
		}
		last := time.Unix(lastUnix, 0)
		if now.Before(last) {
			return errors.New("system clock moved backwards; refusing to bypass the unlock cooldown")
		}
		remaining := desktopUnlockAttemptCooldown - now.Sub(last)
		if remaining > 0 {
			seconds := int((remaining + time.Second - 1) / time.Second)
			return fmt.Errorf("desktop unlock cooldown active; try again in %d seconds", seconds)
		}
	}
	if err := file.Truncate(0); err != nil {
		return fmt.Errorf("reset unlock attempt state: %w", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind unlock attempt state: %w", err)
	}
	if _, err := file.WriteString(strconv.FormatInt(now.Unix(), 10) + "\n"); err != nil {
		return fmt.Errorf("record unlock attempt: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync unlock attempt state: %w", err)
	}
	return nil
}

func verifyUnlockExecutables() error {
	for _, path := range []string{hyprctlExecutable, wtypeExecutable, hyprlockExecutable} {
		if err := verifyRootExecutable(path); err != nil {
			return err
		}
	}
	return nil
}

func verifyRootExecutable(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("unlock executable path %s is not absolute", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect unlock executable %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("unlock executable %s is not a regular executable", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("unlock executable %s is group or world writable", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return fmt.Errorf("unlock executable %s is not root-owned", path)
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("inspect unlock executable directory %s: %w", dir, err)
		}
		if !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("unlock executable directory %s is unsafe", dir)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return fmt.Errorf("unlock executable directory %s is not root-owned", dir)
		}
		if dir == string(filepath.Separator) {
			break
		}
	}
	return nil
}

func runUnlockTool(ctx context.Context, stdin io.Reader, executable string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Stdin = stdin
	stdout := newTailBuffer(unlockToolOutputLimit)
	stderr := newTailBuffer(unlockToolOutputLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	return []byte(stdout.String()), stderr.String(), err
}

func unlockToolError(name string, err error, stderr string) error {
	detail := singleLineDisplayName(strings.TrimSpace(stderr))
	if detail != "" {
		return fmt.Errorf("%s failed: %s", name, detail)
	}
	return fmt.Errorf("%s failed: %w", name, err)
}

func hyprSessionLocked(ctx context.Context) (bool, error) {
	stdout, stderr, err := runUnlockTool(ctx, nil, hyprctlExecutable, "-j", "locked")
	if err != nil {
		return false, unlockToolError("hyprctl locked", err, stderr)
	}
	return parseHyprLocked(stdout)
}

func parseHyprLocked(stdout []byte) (bool, error) {
	var state struct {
		Locked *bool `json:"locked"`
	}
	if err := json.Unmarshal(stdout, &state); err != nil {
		return false, errors.New("hyprctl locked returned invalid JSON")
	}
	if state.Locked == nil {
		return false, errors.New("hyprctl locked omitted the lock state")
	}
	return *state.Locked, nil
}

func processEnvironmentValue(data []byte, key string) string {
	prefix := key + "="
	for _, entry := range bytes.Split(data, []byte{0}) {
		if bytes.HasPrefix(entry, []byte(prefix)) {
			return string(entry[len(prefix):])
		}
	}
	return ""
}

func hyprlockRunning(ctx context.Context) (bool, error) {
	instance := os.Getenv("HYPRLAND_INSTANCE_SIGNATURE")
	if instance == "" {
		return false, errors.New("HYPRLAND_INSTANCE_SIGNATURE is not set")
	}
	return hyprlockRunningAt(ctx, "/proc", hyprlockExecutable, instance, os.Getuid())
}

func hyprlockRunningAt(ctx context.Context, procRoot, expectedExecutable, instance string, uid int) (bool, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return false, fmt.Errorf("scan processes for Hyprlock: %w", err)
	}
	matches := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		procPath := filepath.Join(procRoot, entry.Name())
		info, err := os.Stat(procPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("inspect process %d: %w", pid, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != uid {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(procPath, "comm"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read process %d name: %w", pid, err)
		}
		if strings.TrimSpace(string(comm)) != "hyprlock" {
			continue
		}
		executable, err := os.Readlink(filepath.Join(procPath, "exe"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read Hyprlock process %d executable: %w", pid, err)
		}
		if executable != expectedExecutable {
			return false, fmt.Errorf("process %d named hyprlock has an unexpected executable", pid)
		}
		environ, err := os.ReadFile(filepath.Join(procPath, "environ"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("read Hyprlock process %d instance: %w", pid, err)
		}
		if processEnvironmentValue(environ, "HYPRLAND_INSTANCE_SIGNATURE") != instance {
			continue
		}
		matches++
	}
	if matches > 1 {
		return false, errors.New("multiple Hyprlock processes match this Hyprland instance; refusing ambiguous input")
	}
	return matches == 1, nil
}

func hyprlockLocked(ctx context.Context) (bool, error) {
	locked, err := hyprSessionLocked(ctx)
	if err != nil || !locked {
		return locked, err
	}
	running, err := hyprlockRunning(ctx)
	if err != nil {
		return false, err
	}
	if !running {
		return false, errors.New("Hyprland is locked but no unique Hyprlock process matches this user and instance; refusing to type into another locker")
	}
	return true, nil
}

func typeHyprlockPassword(ctx context.Context, password []byte) error {
	return typeHyprlockPasswordWithExecutable(
		ctx,
		wtypeExecutable,
		password,
		hyprSessionLocked,
		desktopUnlockInputPollEvery,
	)
}

func typeHyprlockPasswordWithExecutable(
	ctx context.Context,
	executable string,
	password []byte,
	lockState func(context.Context) (bool, error),
	pollEvery time.Duration,
) error {
	if err := validateUnlockPassword(password); err != nil {
		return err
	}
	if !filepath.IsAbs(executable) {
		return errors.New("wtype executable path must be absolute")
	}
	// The password travels only over stdin. Return shares the same virtual
	// keyboard session. Monitoring can stop later keystrokes after an
	// independent unlock, but cannot retract bytes already delivered.
	cmd := exec.CommandContext(ctx, executable, "-d", "12", "-", "-k", "Return")
	cmd.Stdin = bytes.NewReader(password)
	stdout := newTailBuffer(unlockToolOutputLimit)
	stderr := newTailBuffer(unlockToolOutputLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	prepareProcessGroup(cmd)
	// The input gets its own process group for live monitoring. Pdeathsig also
	// ties it to the helper's lifetime when SIGTERM, SIGKILL, or os.Exit skips
	// every userspace defer and the outer command runner cannot reach this PGID.
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	if err := cmd.Start(); err != nil {
		return unlockToolError("wtype", err, stderr.String())
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	stopInput := func() error {
		select {
		case err := <-waited:
			return err
		default:
		}
		killProcessGroup(cmd)
		return <-waited
	}
	result := func(err error) error {
		if err != nil {
			return unlockToolError("wtype", err, stderr.String())
		}
		return nil
	}
	if pollEvery <= 0 {
		pollEvery = desktopUnlockInputPollEvery
	}
	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	for {
		select {
		case err := <-waited:
			return result(err)
		default:
		}

		locked, err := lockState(ctx)
		// Authentication may finish while the compositor answers the lock
		// query. Reap that clean exit before classifying the query result;
		// otherwise a successful unlock can be misreported as partial input.
		select {
		case waitErr := <-waited:
			return result(waitErr)
		default:
		}
		if err != nil {
			waitErr := stopInput()
			if waitErr == nil {
				return nil
			}
			return fmt.Errorf("monitor desktop lock during input: %w", err)
		}
		if !locked {
			// A successful Return can unlock Hyprland just before wtype closes
			// its Wayland connection. Allow a bounded reap window so that clean
			// exit wins, without leaving an independently unlocked app exposed
			// to an unbounded input stream.
			grace := time.NewTimer(desktopUnlockInputExitGrace)
			select {
			case waitErr := <-waited:
				if !grace.Stop() {
					select {
					case <-grace.C:
					default:
					}
				}
				return result(waitErr)
			case <-grace.C:
				waitErr := stopInput()
				if waitErr == nil {
					return nil
				}
				return errors.New("desktop unlocked during input; remaining keystrokes were stopped, but partial input may have been entered")
			}
		}
		select {
		case err := <-waited:
			return result(err)
		case <-ctx.Done():
			waitErr := stopInput()
			if waitErr == nil {
				return nil
			}
			return fmt.Errorf("wtype interrupted: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

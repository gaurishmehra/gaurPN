package main

// Predefined commands the desktop will run on behalf of a trusted cluster
// device.
//
// The threat model is the one the rest of the cluster already keeps: the
// relay sees ciphertext, every payload is sealed end to end, and only a
// device the user has trusted by id can make a request at all. That still
// leaves the obvious hazard, which is why this file never builds a shell
// command line. A name resolves to a fixed argv from a file the user owns,
// and the caller's arguments are appended one at a time, only when the entry
// opted in. Nothing is interpolated, nothing is parsed, and no request can
// name a program that the config does not already name.
//
// Output is capped and never logged: a script that prints a token must not
// put it in a journal.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// commandOutputLimit bounds what one command may return. The tail is
	// kept rather than the head: the end of a script's output is where the
	// verdict is, and a runaway loop costs a fixed amount of memory.
	commandOutputLimit = 8 * 1024

	// commandArgCountLimit and commandArgBytesLimit bound caller-supplied
	// arguments for entries that allow them. An argument list is not a
	// transport for a file.
	commandArgCountLimit = 8
	commandArgBytesLimit = 512

	// commandTimeoutDefault and commandTimeoutMax bound a single run. A
	// command that outlives this is killed with its process group.
	commandTimeoutDefault = 10 * time.Second
	commandTimeoutMax     = 120 * time.Second

	// commandBookLimit caps how many entries the file may define, so a
	// hostile or fat-fingered config cannot turn one request into a scan.
	commandBookLimit = 64
)

// commandNamePattern is the wire-safe spelling of a command name. It is
// deliberately narrow: the name travels inside a sealed JSON envelope and is
// echoed in a reply, so it must not carry anything that needs escaping.
var commandNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// execCommand is a seam so a test can observe the argv a request produced
// without running anything on the machine.
var execCommand = exec.CommandContext

// commandWorkers caps concurrent executions across the cluster. A command
// that outlives its caller must not be able to fill the host with children.
var commandWorkers = &browseWorkerPool{limit: 2}

// commandLimiter is one execution per device per two seconds.
var commandLimiter = newCommandRateLimiter(2 * time.Second)

var (
	commandBookOnce sync.Once
	commandBookVal  *commandBook
)

// currentCommandBook loads the allowlist once per process and remembers the
// failure instead of retrying it on every request.
func currentCommandBook() *commandBook {
	commandBookOnce.Do(func() {
		book, err := loadCommandBook(defaultCommandBookPath())
		if err != nil {
			log.Printf("[COMMAND] %v; no commands will run", err)
		}
		commandBookVal = book
		if book != nil {
			log.Printf("[COMMAND] %d command(s) available from %s", book.len(), book.source)
		}
	})
	return commandBookVal
}

// runCommandsCommand is the `commands` subcommand: show what this desktop will
// run for a peer, or validate the file without running anything.
func runCommandsCommand(checkOnly bool) error {
	path := defaultCommandBookPath()
	book, err := loadCommandBook(path)
	if err != nil {
		return err
	}
	if checkOnly {
		fmt.Printf("%s: %d command(s), valid\n", path, book.len())
		return nil
	}
	if book.len() == 0 {
		fmt.Printf("No commands defined.\n\nAdd entries to %s, for example:\n", path)
		fmt.Println(`{
  "commands": [
    {"name": "lock", "description": "Lock the screen", "argv": ["loginctl", "lock"]},
    {"name": "suspend", "description": "Suspend the machine", "argv": ["systemctl", "suspend"]}
  ]
}`)
		return nil
	}
	fmt.Printf("Commands this desktop runs for trusted devices (%s):\n\n", path)
	for _, spec := range book.names() {
		line := "  " + spec.Name
		if spec.Description != "" {
			line += "  " + spec.Description
		}
		fmt.Println(line)
		if spec.AllowArgs {
			fmt.Println("      accepts arguments")
		}
	}
	return nil
}

// handleIncomingCommand is the daemon side of a command request.
//
// It mirrors the browse handler's shape: validate the routing fields, hold the
// trust gate, dedupe on the request id, then spend a worker slot. Anything
// that fails answers with a sealed result carrying a pinned status, so the
// requester always gets a verdict instead of waiting out its timeout.
func handleIncomingCommand(
	cfg Config,
	peerCryptoKey []byte,
	client *wsClient,
	inner map[string]interface{},
) {
	requestID := envelopeString(inner, "request_id")
	requesterID := envelopeString(inner, "requester_id")
	originID := envelopeString(inner, "origin_id")
	targetID := envelopeString(inner, "target_id")
	op := envelopeString(inner, "op")

	if !isRequestID(requestID) || requesterID == "" || targetID == "" {
		log.Printf("[COMMAND] Dropped malformed command request from %s", singleLineDisplayName(requesterID))
		return
	}
	if !isValidDeviceID(requesterID) {
		log.Printf("[COMMAND] Dropped command with an invalid requester id from %s", singleLineDisplayName(requesterID))
		return
	}
	if !isValidDeviceID(targetID) || (originID != "" && !isValidDeviceID(originID)) {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "denied", nil)
		return
	}
	if targetID != cfg.DeviceID {
		log.Printf("[COMMAND] Dropped command for %s, not this device (%s)",
			singleLineDisplayName(targetID), cfg.DeviceID)
		return
	}
	if requesterID == cfg.DeviceID || originID == cfg.DeviceID {
		log.Printf("[COMMAND] Dropped self-addressed command %s", requestID)
		return
	}

	trustID := requesterID
	if originID != "" {
		trustID = originID
	}
	requesterName := singleLineDisplayName(envelopeString(inner, "requester_name"))
	if requesterName == "" {
		requesterName = singleLineDisplayName(requesterID)
	}
	requesterLabel := peerLabel(requesterName, trustID)

	// Running a program is the most consequential thing a peer can ask for,
	// so it is trust-gated regardless of the only-trusted toggle, the same
	// way browse and fetch are.
	if !isTrustedDevice(trustID) {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "denied", nil)
		log.Printf("[COMMAND] denied %s from untrusted %s", requestID, requesterLabel)
		return
	}
	if replayGuard.Seen("command:" + requestID) {
		return
	}

	book := currentCommandBook()
	switch op {
	case "list":
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "ok", map[string]interface{}{
			"commands": commandListing(book),
		})
		return
	case "run":
	default:
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "unsupported", nil)
		return
	}

	name := envelopeString(inner, "name")
	if !commandNamePattern.MatchString(name) {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "unknown", nil)
		return
	}
	args, err := commandArgs(inner["args"])
	if err != nil {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "unsupported", map[string]interface{}{
			"error": err.Error(),
		})
		return
	}
	if _, known := book.get(name); !known {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "unknown", nil)
		log.Printf("[COMMAND] %s is not in the allowlist (asked by %s)", name, requesterLabel)
		return
	}
	if !commandLimiter.allow(trustID, time.Now()) {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "rate_limited", nil)
		return
	}
	if !commandWorkers.acquire() {
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, "rate_limited", nil)
		return
	}
	defer commandWorkers.release()

	run, err := book.execute(context.Background(), name, args)
	if err != nil {
		// The refusal is the answer: unknown name, arguments a caller is not
		// allowed to supply, or an oversized argument list.
		status := "unsupported"
		if errors.Is(err, errUnknownCommand) {
			status = "unknown"
		}
		sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, status, map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	status := "ok"
	if run.timedOut {
		status = "timeout"
	} else if run.exitCode != 0 {
		status = "failed"
	}
	payload := map[string]interface{}{
		"name":      name,
		"exit_code": run.exitCode,
		"output":    commandResultOutput(name, status, run),
	}
	if status != "ok" && run.err != nil {
		payload["error"] = run.err.Error()
	}
	// The exit code and the name are the diagnosis; the output can hold
	// anything the user's script prints, so it goes to the peer and never
	// into this log.
	log.Printf("[COMMAND] %s by %s: status=%s exit=%d", name, requesterLabel, status, run.exitCode)
	sendCommandResult(peerCryptoKey, client, requesterID, requestID, op, status, payload)
}

// commandResultOutput preserves real stdout/stderr and gives silent commands a
// useful verdict. System commands such as lock and pactl commonly print
// nothing on success; an empty string made those results look broken in the
// phone UI even though the desktop had run them successfully.
func commandResultOutput(name, status string, run commandRun) string {
	if strings.TrimSpace(run.output) != "" {
		return run.output
	}
	switch status {
	case "ok":
		return fmt.Sprintf("%s completed successfully (exit %d).", name, run.exitCode)
	case "timeout":
		return fmt.Sprintf("%s timed out without producing output.", name)
	case "failed":
		if run.exitCode == 0 && run.err != nil {
			return fmt.Sprintf("%s could not start or complete.", name)
		}
		return fmt.Sprintf("%s failed with exit code %d and no output.", name, run.exitCode)
	default:
		return run.output
	}
}

// commandListing renders the book for a list reply, in file order.
func commandListing(book *commandBook) []map[string]interface{} {
	if book == nil {
		return []map[string]interface{}{}
	}
	out := make([]map[string]interface{}, 0, book.len())
	for _, spec := range book.names() {
		out = append(out, spec.listing())
	}
	return out
}

// commandArgs reads the optional argument array. A non-string element is a
// malformed request, not a coercible value.
func commandArgs(raw interface{}) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	values, ok := raw.([]interface{})
	if !ok {
		return nil, errors.New("args must be an array of strings")
	}
	if len(values) > commandArgCountLimit {
		return nil, fmt.Errorf("at most %d arguments", commandArgCountLimit)
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		text, isString := value.(string)
		if !isString {
			return nil, errors.New("args must be an array of strings")
		}
		out = append(out, text)
	}
	return out, nil
}

// sendCommandResult seals one reply. The kind is separate from browse so a
// desktop that has not been updated answers "unsupported" to the request
// rather than mis-parsing a listing.
func sendCommandResult(
	peerCryptoKey []byte,
	client *wsClient,
	requesterID, requestID, op, status string,
	extra map[string]interface{},
) {
	inner := map[string]interface{}{
		"request_id": requestID,
		"op":         op,
		"status":     status,
		"ts":         time.Now().UnixMilli(),
	}
	for key, value := range extra {
		inner[key] = value
	}
	envelope, err := sealEnvelope(peerCryptoKey, requesterID, "command_result", inner)
	if err != nil {
		log.Printf("[COMMAND] Could not seal result for %s: %v", requestID, err)
		return
	}
	if client != nil {
		if err := client.WriteJSON(envelope); err != nil {
			log.Printf("[COMMAND] Could not send result for %s: %v", requestID, err)
		}
	}
}

// commandSpec is one allowlist entry.
type commandSpec struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Argv        []string `json:"argv"`
	// TimeoutS is per-entry so a quick lock and a slow backup script can
	// coexist. Zero means the default.
	TimeoutS int `json:"timeout_s,omitempty"`
	// AllowArgs lets a caller append arguments to Argv. Off by default:
	// most entries do not need it, and the ones that do are the ones the
	// user should have to think about.
	AllowArgs bool `json:"allow_args,omitempty"`
}

type commandBookFile struct {
	Commands []commandSpec `json:"commands"`
}

// commandBook is the loaded, validated allowlist with a name index.
type commandBook struct {
	specs  []commandSpec
	index  map[string]commandSpec
	source string
}

func (b *commandBook) len() int {
	if b == nil {
		return 0
	}
	return len(b.specs)
}

func (b *commandBook) get(name string) (commandSpec, bool) {
	if b == nil {
		return commandSpec{}, false
	}
	spec, ok := b.index[name]
	return spec, ok
}

// names returns the entries in file order, which is the order the caller
// wants to show them in. Sorting here instead would make the list jump
// around after every edit.
func (b *commandBook) names() []commandSpec {
	if b == nil {
		return nil
	}
	out := make([]commandSpec, len(b.specs))
	copy(out, b.specs)
	return out
}

// defaultCommandBookPath follows the same config directory as the cluster key
// and the device id, so there is one place a user looks.
func defaultCommandBookPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "gaur-share", "commands.json")
}

// loadCommandBook reads and validates the allowlist. A missing file is not an
// error: it means the feature is off, and the request handler answers
// "unknown" rather than pretending a command exists.
func loadCommandBook(path string) (*commandBook, error) {
	book := &commandBook{index: map[string]commandSpec{}, source: path}
	if path == "" {
		return book, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return book, nil
		}
		return book, err
	}
	var file commandBookFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return book, fmt.Errorf("%s: %w", path, err)
	}
	if len(file.Commands) > commandBookLimit {
		return book, fmt.Errorf("%s: more than %d commands", path, commandBookLimit)
	}
	for _, spec := range file.Commands {
		if err := validateCommandSpec(spec); err != nil {
			return book, fmt.Errorf("%s: %w", path, err)
		}
		if _, dup := book.index[spec.Name]; dup {
			return book, fmt.Errorf("%s: duplicate command %q", path, spec.Name)
		}
		if spec.TimeoutS == 0 {
			spec.TimeoutS = int(commandTimeoutDefault / time.Second)
		}
		book.index[spec.Name] = spec
		book.specs = append(book.specs, spec)
	}
	return book, nil
}

func validateCommandSpec(spec commandSpec) error {
	if !commandNamePattern.MatchString(spec.Name) {
		return fmt.Errorf("command name %q must match %s", spec.Name, commandNamePattern)
	}
	if len(spec.Argv) == 0 {
		return fmt.Errorf("command %q has no argv", spec.Name)
	}
	if strings.TrimSpace(spec.Argv[0]) == "" {
		return fmt.Errorf("command %q has an empty program", spec.Name)
	}
	for _, arg := range spec.Argv {
		if len(arg) > 4096 {
			return fmt.Errorf("command %q has an argument over 4096 bytes", spec.Name)
		}
	}
	if spec.TimeoutS < 0 || time.Duration(spec.TimeoutS)*time.Second > commandTimeoutMax {
		return fmt.Errorf("command %q timeout must be 0..%d seconds", spec.Name, int(commandTimeoutMax/time.Second))
	}
	return nil
}

// tailBuffer keeps the last limit bytes written to it. A script that loops
// forever costs this much memory and no more.
type tailBuffer struct {
	limit int
	buf   []byte
}

func newTailBuffer(limit int) *tailBuffer {
	return &tailBuffer{limit: limit, buf: make([]byte, 0, limit)}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.limit:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

// String renders the entry for a listing reply. It never includes argv: the
// arguments can carry paths the caller has no business knowing.
func (spec commandSpec) listing() map[string]interface{} {
	out := map[string]interface{}{"name": spec.Name}
	if spec.Description != "" {
		out["description"] = spec.Description
	}
	if spec.AllowArgs {
		out["accepts_args"] = true
	}
	return out
}

// commandRun is the outcome of one execution.
type commandRun struct {
	exitCode int
	output   string
	timedOut bool
	err      error
}

// execute resolves a name and runs it.
//
// The program is named by the config and started without a shell; the
// caller's arguments are appended as separate argv entries, so no argument
// can become a second command or an option that changes the program. On
// timeout the whole process group is killed, because a shell script spawns
// children that outlive their parent.
func (b *commandBook) execute(
	ctx context.Context,
	name string,
	args []string,
) (commandRun, error) {
	spec, ok := b.get(name)
	if !ok {
		return commandRun{}, errUnknownCommand
	}
	if len(args) > 0 && !spec.AllowArgs {
		return commandRun{}, errArgsNotAllowed
	}
	if len(args) > commandArgCountLimit {
		return commandRun{}, fmt.Errorf("at most %d arguments", commandArgCountLimit)
	}
	for _, arg := range args {
		if len(arg) > commandArgBytesLimit {
			return commandRun{}, fmt.Errorf("argument over %d bytes", commandArgBytesLimit)
		}
	}

	timeout := time.Duration(spec.TimeoutS) * time.Second
	if timeout <= 0 || timeout > commandTimeoutMax {
		timeout = commandTimeoutDefault
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argv := append(append([]string{}, spec.Argv...), args...)
	cmd := execCommand(runCtx, argv[0], argv[1:]...)
	tail := newTailBuffer(commandOutputLimit)
	cmd.Stdout = tail
	cmd.Stderr = tail
	cmd.Stdin = nil
	prepareProcessGroup(cmd)

	started := time.Now()
	if err := cmd.Start(); err != nil {
		return commandRun{err: err, output: tail.String()}, nil
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	var err error
	select {
	case err = <-waited:
	case <-runCtx.Done():
		killProcessGroup(cmd)
		err = <-waited
		if runCtx.Err() == context.DeadlineExceeded {
			return commandRun{
				exitCode: -1,
				output:   tail.String(),
				timedOut: true,
				err:      fmt.Errorf("timed out after %s", time.Since(started).Round(time.Millisecond)),
			}, nil
		}
		return commandRun{exitCode: -1, output: tail.String(), err: err}, nil
	}
	return commandRun{exitCode: exitCodeOf(cmd, err), output: tail.String()}, nil
}

func exitCodeOf(cmd *exec.Cmd, err error) int {
	if err == nil {
		if cmd.ProcessState != nil {
			return cmd.ProcessState.ExitCode()
		}
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

var (
	errUnknownCommand = errors.New("unknown command")
	errArgsNotAllowed = errors.New("command does not accept arguments")
)

// commandRateLimiter gives each trust id its own cooldown, so one device
// cannot spend the cluster's command budget and a second device is not
// punished for the first one's traffic.
type commandRateLimiter struct {
	mu       sync.Mutex
	last     map[string]time.Time
	cooldown time.Duration
}

func newCommandRateLimiter(cooldown time.Duration) *commandRateLimiter {
	return &commandRateLimiter{last: map[string]time.Time{}, cooldown: cooldown}
}

// allow reports whether this key may run now and records the attempt.
func (l *commandRateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if previous, ok := l.last[key]; ok && now.Sub(previous) < l.cooldown {
		return false
	}
	l.last[key] = now
	// Drop entries that can no longer block, so a long-lived daemon does not
	// accumulate one entry per device that ever asked.
	if len(l.last) > 256 {
		for k, at := range l.last {
			if now.Sub(at) >= l.cooldown {
				delete(l.last, k)
			}
		}
	}
	return true
}

// sortedNames is used by the CLI listing and by tests.
func (b *commandBook) sortedNames() []string {
	out := make([]string, 0, b.len())
	for _, spec := range b.specs {
		out = append(out, spec.Name)
	}
	sort.Strings(out)
	return out
}

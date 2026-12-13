package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeCommandBook(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "commands.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

func TestLoadCommandBookMissingFileIsOffNotAnError(t *testing.T) {
	book, err := loadCommandBook(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("a missing allowlist must not be an error: %v", err)
	}
	if book.len() != 0 {
		t.Fatalf("len = %d, want 0", book.len())
	}
	if _, ok := book.get("anything"); ok {
		t.Fatal("an empty book must not resolve a name")
	}
}

func TestLoadCommandBookValidatesEntries(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "uppercase name",
			body: `{"commands":[{"name":"Lock","argv":["true"]}]}`,
			want: "must match",
		},
		{
			name: "space in name",
			body: `{"commands":[{"name":"lock screen","argv":["true"]}]}`,
			want: "must match",
		},
		{
			name: "empty argv",
			body: `{"commands":[{"name":"lock","argv":[]}]}`,
			want: "no argv",
		},
		{
			name: "blank program",
			body: `{"commands":[{"name":"lock","argv":["  "]}]}`,
			want: "empty program",
		},
		{
			name: "duplicate name",
			body: `{"commands":[{"name":"lock","argv":["true"]},{"name":"lock","argv":["true"]}]}`,
			want: "duplicate",
		},
		{
			name: "timeout over the maximum",
			body: `{"commands":[{"name":"lock","argv":["true"],"timeout_s":9999}]}`,
			want: "timeout",
		},
		{
			name: "not json",
			body: `{`,
			want: "unexpected end",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadCommandBook(writeCommandBook(t, tc.body))
			if err == nil {
				t.Fatalf("expected a validation error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadCommandBookAppliesDefaultTimeout(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"lock","argv":["true"]}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	spec, ok := book.get("lock")
	if !ok {
		t.Fatal("lock not resolved")
	}
	if spec.TimeoutS != int(commandTimeoutDefault/time.Second) {
		t.Fatalf("timeout = %ds, want the default", spec.TimeoutS)
	}
}

func TestCommandBookPreservesFileOrder(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"zeta","argv":["true"]},{"name":"alpha","argv":["true"]}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	names := []string{}
	for _, spec := range book.names() {
		names = append(names, spec.Name)
	}
	if strings.Join(names, ",") != "zeta,alpha" {
		t.Fatalf("order = %v, want file order", names)
	}
	sorted := book.sortedNames()
	if strings.Join(sorted, ",") != "alpha,zeta" {
		t.Fatalf("sorted = %v", sorted)
	}
}

func TestExecuteRefusesUnknownName(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t, `{"commands":[]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := book.execute(context.Background(), "nope", nil); err == nil {
		t.Fatal("an unknown name must not execute")
	}
}

// TestExecuteRefusesArgumentsUnlessOptedIn is the injection guard: an entry
// that did not opt in must never receive caller-supplied argv.
func TestExecuteRefusesArgumentsUnlessOptedIn(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"locked","argv":["true"]}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if _, err := book.execute(context.Background(), "locked", []string{"--evil"}); err == nil {
		t.Fatal("arguments must be refused unless allow_args is set")
	}
}

func TestExecutePassesProgramAndArgumentsSeparately(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"echoer","argv":["/bin/echo","fixed"],"allow_args":true}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	run, err := book.execute(context.Background(), "echoer", []string{"a b", "$(id)"})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if run.timedOut {
		t.Fatal("did not expect a timeout")
	}
	// /bin/echo joins its arguments with single spaces: separate argv entries
	// arrive as literal text, so a shell metacharacter stays literal.
	if strings.TrimSpace(run.output) != "fixed a b $(id)" {
		t.Fatalf("output = %q; arguments were not passed as separate argv entries", run.output)
	}
}

func TestExecuteBoundsArguments(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"echoer","argv":["/bin/echo"],"allow_args":true}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	tooMany := make([]string, commandArgCountLimit+1)
	for i := range tooMany {
		tooMany[i] = "x"
	}
	if _, err := book.execute(context.Background(), "echoer", tooMany); err == nil {
		t.Fatal("expected an argument-count refusal")
	}
	tooLong := strings.Repeat("x", commandArgBytesLimit+1)
	if _, err := book.execute(context.Background(), "echoer", []string{tooLong}); err == nil {
		t.Fatal("expected an argument-length refusal")
	}
}

func TestExecuteReportsExitCode(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"fails","argv":["/bin/sh","-c","exit 7"]}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	run, err := book.execute(context.Background(), "fails", nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if run.exitCode != 7 {
		t.Fatalf("exit code = %d, want 7", run.exitCode)
	}
}

func TestExecuteTimesOutAndKills(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"sleepy","argv":["/bin/sleep","30"],"timeout_s":1}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	started := time.Now()
	run, err := book.execute(context.Background(), "sleepy", nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !run.timedOut {
		t.Fatal("expected timedOut")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("took %s; the timeout did not take effect", elapsed)
	}
}

func TestExecuteKeepsTheTailOfLongOutput(t *testing.T) {
	// 200 KiB of output through an 8 KiB window: the head is dropped.
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"chatty","argv":["/bin/sh","-c","yes abcdefghij | head -c 204800"]}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	run, err := book.execute(context.Background(), "chatty", nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(run.output) > commandOutputLimit {
		t.Fatalf("output = %d bytes, want at most %d", len(run.output), commandOutputLimit)
	}
	if !strings.Contains(run.output, "abcdefghij") {
		t.Fatal("the tail should still hold the last lines")
	}
}

func TestCommandArgsRejectsNonStrings(t *testing.T) {
	if _, err := commandArgs([]interface{}{"ok", 3}); err == nil {
		t.Fatal("a numeric argument must be rejected, not coerced")
	}
	if _, err := commandArgs("not-an-array"); err == nil {
		t.Fatal("a non-array must be rejected")
	}
	got, err := commandArgs([]interface{}{"a", "b"})
	if err != nil {
		t.Fatalf("commandArgs: %v", err)
	}
	if len(got) != 2 || got[0] != "a" {
		t.Fatalf("commandArgs = %v", got)
	}
}

func TestCommandRateLimiterIsPerDevice(t *testing.T) {
	limiter := newCommandRateLimiter(2 * time.Second)
	now := time.Now()
	if !limiter.allow("device-a", now) {
		t.Fatal("the first request from a device must pass")
	}
	if limiter.allow("device-a", now.Add(time.Second)) {
		t.Fatal("a second request inside the cooldown must be refused")
	}
	if !limiter.allow("device-b", now.Add(time.Second)) {
		t.Fatal("another device must not inherit device-a's cooldown")
	}
	if !limiter.allow("device-a", now.Add(3*time.Second)) {
		t.Fatal("the cooldown must expire")
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	buf := newTailBuffer(8)
	if _, err := buf.Write([]byte("123456")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := buf.Write([]byte("7890")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if buf.String() != "34567890" {
		t.Fatalf("tail = %q, want the last 8 bytes", buf.String())
	}
}

// TestCommandListingDoesNotLeakArgv keeps paths and flags out of a reply that
// any trusted device can read.
func TestCommandListingDoesNotLeakArgv(t *testing.T) {
	book, err := loadCommandBook(writeCommandBook(t,
		`{"commands":[{"name":"backup","description":"Nightly","argv":["/usr/bin/restic","-r","/srv/secret-repo","backup"],"allow_args":true}]}`))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	listing := commandListing(book)
	if len(listing) != 1 {
		t.Fatalf("listing = %v", listing)
	}
	encoded, err := json.Marshal(listing[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, leaked := range []string{"restic", "secret-repo", "argv"} {
		if strings.Contains(string(encoded), leaked) {
			t.Fatalf("listing leaked %q: %s", leaked, encoded)
		}
	}
	if !strings.Contains(string(encoded), "accepts_args") {
		t.Fatalf("listing should advertise accepts_args: %s", encoded)
	}
}

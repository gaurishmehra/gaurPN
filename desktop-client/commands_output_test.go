package main

import (
	"errors"
	"testing"
)

func TestCommandResultOutputPreservesRealOutput(t *testing.T) {
	run := commandRun{exitCode: 0, output: "  actual stdout\n"}
	if got := commandResultOutput("backup", "ok", run); got != run.output {
		t.Fatalf("output = %q, want the original %q", got, run.output)
	}
}

func TestCommandResultOutputExplainsSilentResults(t *testing.T) {
	tests := []struct {
		name   string
		status string
		run    commandRun
		want   string
	}{
		{
			name:   "success",
			status: "ok",
			run:    commandRun{exitCode: 0, output: " \n"},
			want:   "lock completed successfully (exit 0).",
		},
		{
			name:   "failure",
			status: "failed",
			run:    commandRun{exitCode: 7},
			want:   "lock failed with exit code 7 and no output.",
		},
		{
			name:   "timeout",
			status: "timeout",
			run:    commandRun{exitCode: -1, timedOut: true},
			want:   "lock timed out without producing output.",
		},
		{
			name:   "start failure does not claim exit zero",
			status: "failed",
			run:    commandRun{err: errors.New("test start failure")},
			want:   "lock could not start or complete.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := commandResultOutput("lock", tc.status, tc.run); got != tc.want {
				t.Fatalf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

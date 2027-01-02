package main

import (
	"strings"
	"testing"
)

func TestCamStopMatchesRequiresEveryIdentifier(t *testing.T) {
	sess := &requesterSession{requesterID: "reqdev-1234"}
	cam := &camSession{requestID: "req-0011223344556677", sessionID: strings.Repeat("a", 64)}
	valid := camControl{
		requestID: cam.requestID, sessionID: cam.sessionID,
		action: "stop", requesterID: sess.requesterID, ts: 1_000,
	}
	if !camStopMatches(sess, cam, valid) {
		t.Fatal("valid phone stop was rejected")
	}
	tests := []struct {
		name   string
		mutate func(*camControl)
	}{
		{"wrong action", func(c *camControl) { c.action = "ping" }},
		{"wrong request", func(c *camControl) { c.requestID = "req-8899aabbccddeeff" }},
		{"wrong session", func(c *camControl) { c.sessionID = strings.Repeat("b", 64) }},
		{"wrong requester", func(c *camControl) { c.requesterID = "reqdev-5678" }},
		{"missing requester", func(c *camControl) { c.requesterID = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctl := valid
			tt.mutate(&ctl)
			if camStopMatches(sess, cam, ctl) {
				t.Fatal("mismatched phone stop was accepted")
			}
		})
	}
}

func TestCamStopNoticeWireShape(t *testing.T) {
	inner := map[string]interface{}{
		"request_id":   "req-0011223344556677",
		"session_id":   strings.Repeat("a", 64),
		"action":       "stop",
		"ts":           int64(1_000),
		"requester_id": "reqdev-1234",
	}
	ctl, ok := parseCamControl(inner)
	if !ok || ctl.action != "stop" || ctl.requesterID != "reqdev-1234" {
		t.Fatalf("stop notice = %+v, %v", ctl, ok)
	}
	if ctl.hasOn || ctl.hasTier || ctl.delayMs != 0 || ctl.rttMs != 0 {
		t.Fatalf("stop notice carries unrelated fields: %+v", ctl)
	}
}

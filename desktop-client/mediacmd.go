package main

// `gaur-share media <device> <command> [value]`: drive a phone's playback from
// the desktop.
//
// This existed only through the desktop's MPRIS interface, which meant a
// desktop media key could control the phone but a script could not. The wire
// message is the same sealed `media_command` the MPRIS bridge sends, so the
// phone needs no change.
//
// The freshness guard is deliberately short on the receiving side (30 s), so a
// command that sits in the offline mailbox is dropped rather than pausing a
// track minutes later. That means this is a live-action verb: a device that is
// offline answers nothing and the command simply does not apply.

import (
	"fmt"
	"strconv"
	"time"
)

// mediaCommands is the pinned set the phone implements. Anything else is a
// usage error here rather than a silent no-op there.
var mediaCommands = map[string]bool{
	"play":       true,
	"pause":      true,
	"play_pause": true,
	"next":       true,
	"previous":   true,
	"stop":       true,
	"seek":       true,
	"volume":     true,
}

func runMediaCommand(cfg Config, targetQuery, command, value string) error {
	if !mediaCommands[command] {
		return usageControlError(
			"media expects play, pause, play_pause, next, previous, stop, seek <ms>, or volume <0..1>")
	}
	// The sender id must be this machine's stable id: the receiver's trust gate
	// looks the sender up there, and the one-shot requester id this session
	// connects under is not in anyone's trust list.
	inner := map[string]interface{}{
		"sender_id":   cfg.DeviceID,
		"sender_name": cfg.Name,
		// Empty means "whatever the phone is playing"; a stale session id from
		// an earlier track would make the command a no-op.
		"session_id": "",
		"command":    command,
		"ts":         time.Now().UnixMilli(),
	}
	switch command {
	case "seek":
		position, err := strconv.ParseInt(value, 10, 64)
		if err != nil || position < 0 {
			return usageControlError("seek needs a non-negative position in milliseconds")
		}
		inner["position_ms"] = position
	case "volume":
		level, err := strconv.ParseFloat(value, 64)
		if err != nil || level < 0 || level > 1 {
			return usageControlError("volume needs a number from 0 to 1")
		}
		inner["volume"] = level
	}

	sess, err := openRequesterSession(cfg, targetQuery)
	if err != nil {
		return err
	}
	// This session has no reader of its own, so it can afford to wait for the
	// relay to consume the frame. A bare Close here put a RST on the wire and
	// the command vanished: the phone logged nothing at all.
	defer func() { drainAndClose(sess.client.conn) }()
	if err := sess.seal("media_command", inner); err != nil {
		return err
	}
	fmt.Printf("Sent %s to %s\n", command, peerLabel(sess.targetName, sess.targetID))
	return nil
}

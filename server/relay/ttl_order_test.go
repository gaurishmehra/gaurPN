package main

import "testing"

// A queued offer points at ciphertext staged for the receiver to fetch. If the
// mailbox outlived the chunks, a device that stayed offline long enough would
// be handed an offer whose bytes were already gone: a delivery that cannot
// succeed and, worse, one that looks like a transfer failure at the far end.
//
// The two TTLs are independent flags, so nothing but this test stops someone
// (including a future me) from raising the mailbox window past the chunk
// window and silently breaking queueing for long-offline devices.
func TestMailboxTTLExpiresBeforeStagedChunks(t *testing.T) {
	if defaultMailboxTTL >= defaultChunkTTL {
		t.Fatalf(
			"defaultMailboxTTL (%s) must be shorter than defaultChunkTTL (%s): "+
				"a queued offer has to expire before the ciphertext it refers to",
			defaultMailboxTTL, defaultChunkTTL,
		)
	}
}

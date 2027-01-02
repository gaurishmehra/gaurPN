package main

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func liveTestHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestLiveTimestampFixtureMatchesAndroid(t *testing.T) {
	sample := liveTimestamp{
		captureUnixMs:     1_700_000_000_123,
		encodeUnixMs:      1_700_000_000_456,
		presentationUs:    123_456,
		captureValid:      true,
		encodeMonotonicUs: 123_456,
		version:           liveTimestampVersion,
	}
	sei := makeLiveTimestampSEI(sample)
	want := liveTestHex(t, "000000014e01053267617572504e2d6c6976652d763100010201000003018bcfe5687b000003018bcfe569c80000030000030001e2400000030000030001e24080")
	if !bytes.Equal(sei, want) {
		t.Fatalf("SEI = %x, want %x", sei, want)
	}
	csd := liveTestHex(t, "0000000140010c01000001420101000001440102")
	vcl := liveTestHex(t, "00000128018055")
	frame := append(append(append([]byte(nil), csd...), sei...), vcl...)
	parsed := parseLiveTimestamp(frame)
	if parsed == nil || *parsed != sample {
		t.Fatalf("parsed = %+v, want %+v", parsed, sample)
	}
}

func TestLiveTimestampVersionOneRemainsReadable(t *testing.T) {
	legacy := liveTestHex(t, "000000014e01052a67617572504e2d6c6976652d763100010101000003018bcfe5687b000003018bcfe569c80000030000030001e24080")
	frame := append(liveTestHex(t, "0000012801"), legacy...)
	parsed := parseLiveTimestamp(frame)
	want := liveTimestamp{
		captureUnixMs:  1_700_000_000_123,
		encodeUnixMs:   1_700_000_000_456,
		presentationUs: 123_456,
		captureValid:   true,
		version:        1,
	}
	if parsed == nil || *parsed != want {
		t.Fatalf("parsed = %+v, want %+v", parsed, want)
	}
}

func TestLiveTimestampZeroHeavyRoundTrip(t *testing.T) {
	sample := liveTimestamp{captureUnixMs: 0, encodeUnixMs: 0, presentationUs: 0, captureValid: false, version: liveTimestampVersion}
	sei := makeLiveTimestampSEI(sample)
	frame := append(liveTestHex(t, "0000012801"), sei...)
	parsed := parseLiveTimestamp(frame)
	if parsed == nil || *parsed != sample {
		t.Fatalf("parsed = %+v, want %+v", parsed, sample)
	}
}

func TestLiveTimestampIgnoresMalformedAndUnknownSEI(t *testing.T) {
	if parsed := parseLiveTimestamp([]byte{1, 2, 3, 4}); parsed != nil {
		t.Fatalf("malformed frame produced %+v", parsed)
	}
	unknown := []byte{0, 0, 1, 0x4e, 0x01, 0x05, 0x01, 0x00, 0x80}
	if parsed := parseLiveTimestamp(unknown); parsed != nil {
		t.Fatalf("unknown SEI produced %+v", parsed)
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

func TestCamPumpFramesLocalStopDiscardsOnlyPartialFinalRecord(t *testing.T) {
	key := bytes.Repeat([]byte{0x21}, 32)
	sessionID := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	nonce := bytes.Repeat([]byte{0x31}, camNonceSize)
	first, err := sealCamFrame(key, nonce, []byte("first"), sessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	secondNonce := bytes.Repeat([]byte{0x32}, camNonceSize)
	second, err := sealCamFrame(key, secondNonce, []byte("second"), sessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	stream := append(append([]byte(nil), first...), second[:len(second)/2]...)

	for _, test := range []struct {
		name          string
		stopRequested bool
		wantClean     bool
	}{
		{name: "local stop", stopRequested: true, wantClean: true},
		{name: "network truncation", stopRequested: false, wantClean: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cam := &camSession{frameKey: key, sessionID: sessionID, profile: cameraProfile}
			cam.stopRequested.Store(test.stopRequested)
			ch := make(chan camFrameResult, 3)
			camPumpFrames(context.Background(), bytes.NewReader(stream), cam, ch)
			firstResult := <-ch
			if firstResult.err != nil || string(firstResult.data) != "first" {
				t.Fatalf("first result = %+v", firstResult)
			}
			lastResult := <-ch
			if test.wantClean {
				if !errors.Is(lastResult.err, io.EOF) {
					t.Fatalf("local stop error = %v, want clean EOF", lastResult.err)
				}
			} else if errors.Is(lastResult.err, io.EOF) || !errors.Is(lastResult.err, io.ErrUnexpectedEOF) {
				t.Fatalf("network truncation error = %v, want unexpected EOF", lastResult.err)
			}
		})
	}
}

func TestLiveSocketBufferBound(t *testing.T) {
	if camSocketBufferBytes != 256*1024 {
		t.Fatalf("live socket buffer = %d, want 256 KiB", camSocketBufferBytes)
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func testNAL(typ byte, firstSlice bool, payload byte) []byte {
	nal := []byte{0, 0, 0, 1, typ << 1, 1, 0, payload}
	if firstSlice {
		nal[6] = 0x80
	}
	return nal
}

func testScreenStream() ([]byte, [][]byte) {
	vps := testNAL(32, false, 0x01)
	sps := testNAL(33, false, 0x02)
	pps := testNAL(34, false, 0x03)
	sei := testNAL(39, false, 0x04)
	idr := testNAL(20, true, 0x05)
	trailOne := testNAL(1, true, 0x06)
	trailTwo := testNAL(1, true, 0x07)
	stream := bytes.Join([][]byte{vps, sps, pps, sei, idr, trailOne, trailTwo}, nil)
	return stream, [][]byte{
		bytes.Join([][]byte{vps, sps, pps}, nil),
		bytes.Join([][]byte{sei, idr}, nil),
		trailOne,
		trailTwo,
	}
}

func readAccessUnits(t *testing.T, r io.Reader) [][]byte {
	t.Helper()
	reader := newAccessUnitReader(r)
	var frames [][]byte
	for {
		frame, err := reader.next()
		if err == io.EOF {
			return frames
		}
		if err != nil {
			t.Fatalf("next access unit: %v", err)
		}
		frames = append(frames, frame)
	}
}

func TestAccessUnitReaderBoundaries(t *testing.T) {
	stream, want := testScreenStream()
	for _, reader := range []io.Reader{
		bytes.NewReader(stream),
		iotest.OneByteReader(bytes.NewReader(stream)),
	} {
		got := readAccessUnits(t, reader)
		if len(got) != len(want) {
			t.Fatalf("frames = %d, want %d; got %x", len(got), len(want), got)
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("frame %d = %x, want %x", i, got[i], want[i])
			}
		}
	}
}

func TestAccessUnitReaderRejectsMissingStartCode(t *testing.T) {
	reader := newAccessUnitReader(strings.NewReader("not-an-annex-b-stream"))
	if _, err := reader.next(); err == nil {
		t.Fatal("missing start code was accepted")
	}
}

func TestWriteScreenFramesSealsSequentialScreenProfileRecords(t *testing.T) {
	stream, want := testScreenStream()
	key := bytes.Repeat([]byte{0x11}, 32)
	sessionID := strings.Repeat("a", 64)
	var out bytes.Buffer
	if err := writeScreenFrames(context.Background(), &out, newAccessUnitReader(bytes.NewReader(stream)), key, sessionID); err != nil {
		t.Fatalf("writeScreenFrames: %v", err)
	}

	for index, expected := range want {
		if out.Len() < 4 {
			t.Fatalf("record %d is truncated", index)
		}
		length := int(binary.BigEndian.Uint32(out.Bytes()[:4]))
		record := out.Next(4 + length)
		nonce, sealed, err := parseCamFrame(record)
		if err != nil {
			t.Fatalf("record %d: %v", index, err)
		}
		plain, err := openLiveFrame(key, nonce, sealed, sessionID, int64(index), screenProfile.aadPrefix)
		if err != nil {
			t.Fatalf("open record %d: %v", index, err)
		}
		if !bytes.Equal(plain, expected) {
			t.Fatalf("record %d = %x, want %x", index, plain, expected)
		}
		if index == 0 {
			if _, err := openCamFrame(key, nonce, sealed, sessionID, 0); err == nil {
				t.Fatal("screen record opened with the camera AAD")
			}
		}
	}
	if out.Len() != 0 {
		t.Fatalf("%d trailing bytes after final record", out.Len())
	}
}

func TestWriteScreenFramesSignalsStartAfterFirstWrite(t *testing.T) {
	stream, _ := testScreenStream()
	key := bytes.Repeat([]byte{0x11}, 32)
	sessionID := strings.Repeat("a", 64)
	var out bytes.Buffer
	started := 0
	err := writeScreenFramesWithStarted(
		context.Background(),
		&out,
		newAccessUnitReader(bytes.NewReader(stream)),
		key,
		sessionID,
		func() {
			started++
			if out.Len() == 0 {
				t.Error("started was signaled before the first frame write")
			}
		},
	)
	if err != nil {
		t.Fatalf("writeScreenFramesWithStarted: %v", err)
	}
	if started != 1 {
		t.Fatalf("started callback ran %d times, want once", started)
	}
}

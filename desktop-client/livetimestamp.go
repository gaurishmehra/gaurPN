package main

import (
	"bytes"
	"encoding/binary"
)

// liveTimestamp is the optional camera timing metadata carried in a HEVC SEI.
// The complete access unit remains encrypted by the existing live-frame code.
type liveTimestamp struct {
	captureUnixMs     int64
	encodeUnixMs      int64
	presentationUs    int64
	captureValid      bool
	encodeMonotonicUs int64
	version           int
}

var liveTimestampUUID = []byte{
	0x67, 0x61, 0x75, 0x72, 0x50, 0x4e, 0x2d, 0x6c,
	0x69, 0x76, 0x65, 0x2d, 0x76, 0x31, 0x00, 0x01,
}

const (
	liveTimestampVersion          = 2
	liveTimestampDataBytesV1      = 26
	liveTimestampDataBytes        = 34
	liveTimestampFlagCaptureValid = 1
)

type liveNalView struct {
	start        int
	end          int
	payloadStart int
	typ          int
}

func liveStartCodeLength(frame []byte, index int) int {
	if index+4 <= len(frame) && frame[index] == 0 && frame[index+1] == 0 &&
		frame[index+2] == 0 && frame[index+3] == 1 {
		return 4
	}
	if index+3 <= len(frame) && frame[index] == 0 && frame[index+1] == 0 && frame[index+2] == 1 {
		return 3
	}
	return 0
}

func liveNalViews(frame []byte) []liveNalView {
	var views []liveNalView
	for index := 0; index+3 <= len(frame); {
		startLength := liveStartCodeLength(frame, index)
		if startLength == 0 {
			index++
			continue
		}
		payloadStart := index + startLength
		next := payloadStart
		for next+3 <= len(frame) && liveStartCodeLength(frame, next) == 0 {
			next++
		}
		end := len(frame)
		if next+3 <= len(frame) {
			end = next
		}
		if payloadStart < end {
			views = append(views, liveNalView{
				start: index, end: end, payloadStart: payloadStart,
				typ: int((frame[payloadStart] >> 1) & 0x3f),
			})
		}
		if end > index {
			index = end
		} else {
			index += startLength
		}
	}
	return views
}

// parseLiveTimestamp returns the first valid gaurPN timestamp SEI. Unknown or
// malformed SEIs are ignored so an older/newer encoder cannot break playback.
func parseLiveTimestamp(frame []byte) *liveTimestamp {
	for _, nal := range liveNalViews(frame) {
		if nal.typ != 39 || nal.end-nal.payloadStart < 3 {
			continue
		}
		payload := liveUnescape(frame[nal.payloadStart+2 : nal.end])
		if sample, ok := parseLiveTimestampPayload(payload); ok {
			return &sample
		}
	}
	return nil
}

func parseLiveTimestampPayload(payload []byte) (liveTimestamp, bool) {
	var zero liveTimestamp
	if len(payload) < 3 || payload[0] != 5 {
		return zero, false
	}
	index := 1
	size := 0
	for {
		if index >= len(payload) {
			return zero, false
		}
		next := int(payload[index])
		index++
		size += next
		if next != 0xff {
			break
		}
		if size > 4096 {
			return zero, false
		}
	}
	if size < len(liveTimestampUUID)+1 || index+size > len(payload) {
		return zero, false
	}
	if !bytes.Equal(payload[index:index+len(liveTimestampUUID)], liveTimestampUUID) {
		return zero, false
	}
	index += len(liveTimestampUUID)
	version := int(payload[index])
	index++
	dataBytes := 0
	switch version {
	case 1:
		dataBytes = liveTimestampDataBytesV1
	case liveTimestampVersion:
		dataBytes = liveTimestampDataBytes
	default:
		return zero, false
	}
	if size != len(liveTimestampUUID)+dataBytes {
		return zero, false
	}
	flags := payload[index]
	index++
	if flags & ^byte(liveTimestampFlagCaptureValid) != 0 {
		return zero, false
	}
	capture := int64(binary.BigEndian.Uint64(payload[index : index+8]))
	index += 8
	encode := int64(binary.BigEndian.Uint64(payload[index : index+8]))
	index += 8
	presentation := int64(binary.BigEndian.Uint64(payload[index : index+8]))
	index += 8
	var encodeMonotonic int64
	if version >= 2 {
		encodeMonotonic = int64(binary.BigEndian.Uint64(payload[index : index+8]))
	}
	return liveTimestamp{
		captureUnixMs: capture, encodeUnixMs: encode, presentationUs: presentation,
		captureValid:      flags&liveTimestampFlagCaptureValid != 0,
		encodeMonotonicUs: encodeMonotonic, version: version,
	}, true
}

// makeLiveTimestampSEI is kept beside the parser so cross-client fixtures can
// pin the exact wire representation. Android uses the same format.
func makeLiveTimestampSEI(sample liveTimestamp) []byte {
	data := make([]byte, 0, liveTimestampDataBytes)
	data = append(data, liveTimestampVersion)
	if sample.captureValid {
		data = append(data, liveTimestampFlagCaptureValid)
	} else {
		data = append(data, 0)
	}
	data = liveAppendLong(data, sample.captureUnixMs)
	data = liveAppendLong(data, sample.encodeUnixMs)
	data = liveAppendLong(data, sample.presentationUs)
	data = liveAppendLong(data, sample.encodeMonotonicUs)
	body := append(append([]byte(nil), liveTimestampUUID...), data...)
	payload := []byte{5, byte(len(body))}
	payload = append(payload, body...)
	payload = append(payload, 0x80)
	escaped := liveEscape(payload)
	out := []byte{0, 0, 0, 1, 0x4e, 0x01}
	return append(out, escaped...)
}

func liveAppendLong(dst []byte, value int64) []byte {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], uint64(value))
	return append(dst, encoded[:]...)
}

func liveEscape(payload []byte) []byte {
	out := make([]byte, 0, len(payload)+8)
	zeros := 0
	for _, value := range payload {
		if zeros >= 2 && value <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, value)
		if value == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func liveUnescape(payload []byte) []byte {
	out := make([]byte, 0, len(payload))
	zeros := 0
	for index := 0; index < len(payload); {
		value := payload[index]
		if zeros >= 2 && value == 3 && index+1 < len(payload) && payload[index+1] <= 3 {
			index++
			zeros = 0
			continue
		}
		out = append(out, value)
		if value == 0 {
			zeros++
		} else {
			zeros = 0
		}
		index++
	}
	return out
}

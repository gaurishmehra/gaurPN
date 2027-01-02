package main

import "time"

const (
	// A short stall can leave a second of encoded video queued behind the
	// receiver. React to the current frame instead of waiting for the
	// two-second median report, which can miss the whole episode.
	camBacklogDropThreshold     = 400 * time.Millisecond
	camCongestionReportInterval = 500 * time.Millisecond
)

type liveFrameInfo struct {
	parameterSets bool
	vcl           bool
	idr           bool
}

func inspectLiveFrame(frame []byte) liveFrameInfo {
	var info liveFrameInfo
	for _, nal := range liveNalViews(frame) {
		if nal.typ >= 0 && nal.typ <= 31 {
			info.vcl = true
			if nal.typ == 19 || nal.typ == 20 {
				info.idr = true
			}
		}
		switch nal.typ {
		case 32, 33, 34: // VPS, SPS, PPS
			info.parameterSets = true
		}
	}
	return info
}

// camBacklogDropper discards stale predictive video only while waiting for a
// fresh IDR. Arbitrary dropping breaks HEVC references; an IDR is a clean
// restart point. The latest CSD is retained so a codec change during the drop
// is still delivered before the frame that needs it.
type camBacklogDropper struct {
	dropping      bool
	pendingCSD    []byte
	droppedFrames int
	dropEpisodes  int
}

// filter returns the frames that may be written to the player. A nil result
// means the access unit was dropped. stale is true only when the current
// frame's synchronized encode-to-arrival delay exceeds the threshold.
func (d *camBacklogDropper) filter(frame []byte, stale bool) [][]byte {
	info := inspectLiveFrame(frame)
	if !d.dropping {
		if !stale {
			return [][]byte{frame}
		}
		d.dropping = true
		d.dropEpisodes++
		d.droppedFrames++
		d.pendingCSD = nil
		if info.parameterSets && !info.vcl {
			d.pendingCSD = append([]byte(nil), frame...)
		}
		return nil
	}

	if info.parameterSets && !info.vcl {
		d.pendingCSD = append(d.pendingCSD[:0], frame...)
		d.droppedFrames++
		return nil
	}
	if info.idr && !stale {
		d.dropping = false
		out := make([][]byte, 0, 2)
		if d.pendingCSD != nil && !info.parameterSets {
			out = append(out, d.pendingCSD)
		}
		out = append(out, frame)
		d.pendingCSD = nil
		return out
	}

	// Predictive frames, CRAs, and stale IDRs cannot end the episode.
	d.droppedFrames++
	return nil
}

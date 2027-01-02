package main

import (
	"bytes"
	"testing"
)

func backlogTestCSD(payload byte) []byte {
	return bytes.Join([][]byte{
		testNAL(32, false, payload),
		testNAL(33, false, payload+1),
		testNAL(34, false, payload+2),
	}, nil)
}

func TestCamBacklogDropperResumesOnlyOnFreshIDR(t *testing.T) {
	d := &camBacklogDropper{}
	csd := backlogTestCSD(1)
	initialIDR := testNAL(20, true, 4)
	predictive := testNAL(1, true, 5)
	staleIDR := testNAL(20, true, 6)
	freshIDR := testNAL(20, true, 7)

	if got := d.filter(csd, false); len(got) != 1 || !bytes.Equal(got[0], csd) {
		t.Fatalf("initial CSD was not preserved: %x", got)
	}
	if got := d.filter(initialIDR, false); len(got) != 1 {
		t.Fatalf("initial IDR was dropped: %x", got)
	}
	if got := d.filter(predictive, true); got != nil {
		t.Fatalf("stale trigger frame reached the player: %x", got)
	}
	if got := d.filter(predictive, false); got != nil {
		t.Fatalf("fresh predictive frame ended the episode: %x", got)
	}
	if got := d.filter(staleIDR, true); got != nil {
		t.Fatalf("stale IDR ended the episode: %x", got)
	}
	newCSD := backlogTestCSD(10)
	if got := d.filter(newCSD, false); got != nil {
		t.Fatalf("CSD during the episode reached the player early: %x", got)
	}
	got := d.filter(freshIDR, false)
	if len(got) != 2 || !bytes.Equal(got[0], newCSD) || !bytes.Equal(got[1], freshIDR) {
		t.Fatalf("fresh IDR did not resume with its CSD: %x", got)
	}
	if d.dropping || d.dropEpisodes != 1 || d.droppedFrames != 4 {
		t.Fatalf("drop state = %+v, want one episode and four dropped frames", d)
	}
	if got := d.filter(predictive, false); len(got) != 1 {
		t.Fatalf("stream did not continue after the fresh IDR: %x", got)
	}
}

func TestCamBacklogDropperDoesNotTreatCRAAsIDR(t *testing.T) {
	d := &camBacklogDropper{}
	d.filter(testNAL(1, true, 1), true)
	if got := d.filter(testNAL(21, true, 2), false); got != nil {
		t.Fatalf("CRA ended the drop episode: %x", got)
	}
	idrWithSPS := bytes.Join([][]byte{testNAL(33, false, 3), testNAL(20, true, 4)}, nil)
	got := d.filter(idrWithSPS, false)
	if len(got) != 1 || !bytes.Equal(got[0], idrWithSPS) {
		t.Fatalf("IDR with inline parameter sets = %x, want one original frame", got)
	}
}

func TestInspectLiveFrameDistinguishesCSDAndVCL(t *testing.T) {
	csd := inspectLiveFrame(backlogTestCSD(1))
	if !csd.parameterSets || csd.vcl || csd.idr {
		t.Fatalf("CSD classification = %+v", csd)
	}
	idr := inspectLiveFrame(testNAL(20, true, 1))
	if idr.parameterSets || !idr.vcl || !idr.idr {
		t.Fatalf("IDR classification = %+v", idr)
	}
	sei := inspectLiveFrame(testNAL(39, false, 1))
	if sei.parameterSets || sei.vcl || sei.idr {
		t.Fatalf("SEI classification = %+v", sei)
	}
}

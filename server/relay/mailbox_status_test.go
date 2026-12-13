package main

import (
	"testing"
	"time"
)

func TestMailboxStatusCountsOnlyTheTarget(t *testing.T) {
	m := NewMailbox(time.Hour, 4<<20, 4<<20)
	defer m.Close()
	m.Put("device-a", []byte("aaaa"))
	m.Put("device-a", []byte("bb"))
	m.Put("device-b", []byte("cccc"))

	status := m.Status("device-a")
	if status.Entries != 2 {
		t.Fatalf("entries = %d, want 2", status.Entries)
	}
	if status.Bytes != 6 {
		t.Fatalf("bytes = %d, want 6", status.Bytes)
	}
	if status.TTLSeconds <= 0 {
		t.Fatalf("ttl = %d, want a positive window", status.TTLSeconds)
	}
	if status.OldestExpiresMs == 0 {
		t.Fatal("the oldest expiry must be reported so a sender knows its window")
	}
}

func TestMailboxStatusIsEmptyForAnUnknownTarget(t *testing.T) {
	m := NewMailbox(time.Hour, 4<<20, 4<<20)
	defer m.Close()
	status := m.Status("nobody")
	if status.Entries != 0 || status.Bytes != 0 || status.OldestExpiresMs != 0 {
		t.Fatalf("status = %+v, want empty", status)
	}
}

func TestMailboxStatusPrunesExpiredEntries(t *testing.T) {
	m := NewMailbox(50*time.Millisecond, 4<<20, 4<<20)
	defer m.Close()
	m.Put("device-a", []byte("gone"))
	time.Sleep(120 * time.Millisecond)

	status := m.Status("device-a")
	if status.Entries != 0 || status.Bytes != 0 {
		t.Fatalf("status = %+v after expiry, want empty", status)
	}
}

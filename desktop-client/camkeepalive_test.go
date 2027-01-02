package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func shortKeepaliveTimers(t *testing.T, interval, response time.Duration) {
	t.Helper()
	oldInterval := camKeepaliveInterval
	oldResponse := camKeepaliveResponseTimeout
	camKeepaliveInterval = interval
	camKeepaliveResponseTimeout = response
	t.Cleanup(func() {
		camKeepaliveInterval = oldInterval
		camKeepaliveResponseTimeout = oldResponse
	})
}

func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func TestCamKeepaliveResetsOnlyForMatchingPong(t *testing.T) {
	shortKeepaliveTimers(t, 10*time.Millisecond, 200*time.Millisecond)
	pongs := make(chan int64, 4)
	sent := make(chan int64, 4)
	resets := make(chan struct{}, 4)
	stop := camKeepalive(context.Background(), pongs, func(sentMs int64) error {
		sent <- sentMs
		return nil
	}, func() {
		resets <- struct{}{}
	})
	defer stop()

	first := receiveWithin(t, sent, "first ping")
	pongs <- first + 1
	select {
	case <-resets:
		t.Fatal("stale pong reset the idle deadline")
	case <-time.After(30 * time.Millisecond):
	}
	pongs <- first
	receiveWithin(t, resets, "matching pong reset")
}

func TestCamKeepaliveStopsTimerChain(t *testing.T) {
	shortKeepaliveTimers(t, 10*time.Millisecond, time.Millisecond)
	pongs := make(chan int64)
	sent := make(chan int64, 16)
	var calls atomic.Int32
	stop := camKeepalive(context.Background(), pongs, func(sentMs int64) error {
		calls.Add(1)
		sent <- sentMs
		return nil
	}, func() {})
	receiveWithin(t, sent, "first ping")
	stop()
	time.Sleep(30 * time.Millisecond)
	before := calls.Load()
	time.Sleep(30 * time.Millisecond)
	if after := calls.Load(); after != before {
		t.Fatalf("keepalive continued after cancellation: %d -> %d", before, after)
	}
}

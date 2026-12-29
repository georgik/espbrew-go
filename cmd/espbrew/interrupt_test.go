package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// The first SIGINT/SIGTERM must cancel the operation context so the flash
// path aborts at its next cancellation check and deferred cleanup releases
// the serial port (wiki/espbrew-local-flash-hang.md).
func TestInterruptContextCancelledBySignal(t *testing.T) {
	signals := make(chan os.Signal, 2)
	ctx, stop := newInterruptContext(signals)
	defer stop()

	select {
	case <-ctx.Done():
		t.Fatal("context must not be cancelled before a signal")
	default:
	}

	signals <- syscall.SIGINT

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("context was not cancelled within 2s of the signal")
	}
}

// stop() must terminate the watcher goroutine even when no signal arrives
// (the normal completion path of a command).
func TestInterruptContextStopWithoutSignal(t *testing.T) {
	signals := make(chan os.Signal, 2)
	ctx, stop := newInterruptContext(signals)

	stop()

	select {
	case <-ctx.Done():
		t.Fatal("stop() must not cancel the context itself")
	default:
	}

	// Give the goroutine a chance to exit via the done channel; sending a
	// signal afterwards must not panic or block (the watcher is gone).
	signals <- syscall.SIGTERM
	time.Sleep(50 * time.Millisecond)
}

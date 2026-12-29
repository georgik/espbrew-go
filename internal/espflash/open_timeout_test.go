package espflash

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.bug.st/serial"
)

// withFakeOpen swaps the serial-open entry point for the duration of a test.
func withFakeOpen(t *testing.T, fn func(string, *serial.Mode) (serial.Port, error)) {
	t.Helper()
	saved := openPortFn
	openPortFn = fn
	t.Cleanup(func() { openPortFn = saved })
}

// A wedged port blocks serial open indefinitely (macOS USB-Serial-JTAG, see
// wiki/espbrew-local-flash-hang.md). The open attempt must surface as an
// error after the cap instead of hanging the command forever.
func TestOpenPortBoundedTimesOut(t *testing.T) {
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		time.Sleep(5 * time.Second) // simulate a wedged open
		return nil, errors.New("late")
	})

	start := time.Now()
	_, err := openPortBounded(context.Background(), "/dev/ttyespbrew-test-absent", &serial.Mode{BaudRate: 115200}, 100*time.Millisecond)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error should mention the timeout: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("timeout took %v, expected ~100ms", elapsed)
	}
}

// A cancelled context (e.g. Ctrl+C via the interrupt-aware flash context)
// must abort the open attempt immediately.
func TestOpenPortBoundedContextCancel(t *testing.T) {
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		time.Sleep(5 * time.Second)
		return nil, errors.New("late")
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	_, err := openPortBounded(ctx, "/dev/ttyespbrew-test-absent", &serial.Mode{BaudRate: 115200}, 0)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

// The happy path: an open that succeeds returns the port.
func TestOpenPortBoundedSuccess(t *testing.T) {
	want := &mockPort{}
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		return want, nil
	})

	got, err := openPortBounded(context.Background(), "/dev/ttyespbrew-test-absent", &serial.Mode{BaudRate: 115200}, time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != serial.Port(want) {
		t.Errorf("expected the opened port back")
	}
}

// openPortWithRetries must apply the per-attempt cap: a permanently wedged
// open fails with a timeout error instead of exhausting retries silently.
func TestOpenPortWithRetriesAppliesTimeout(t *testing.T) {
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		time.Sleep(5 * time.Second)
		return nil, errors.New("late")
	})

	start := time.Now()
	_, err := openPortWithRetries(context.Background(), "/dev/ttyespbrew-test-absent", &serial.Mode{BaudRate: 115200}, 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected a timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error should mention the timeout: %v", err)
	}
	// The first attempt's cap fires; the timeout error is not a busy error,
	// so no retries follow.
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, expected a single capped attempt", elapsed)
	}
}

// Busy ports are still retried (the pre-existing behaviour), and the retry
// loop succeeds once the holder releases.
func TestOpenPortWithRetriesBusyThenSuccess(t *testing.T) {
	attempts := 0
	// isBusyError matches the "Serial port busy" message surfaced by
	// go.bug.st/serial for a held port.
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		attempts++
		if attempts < 3 {
			return nil, errors.New("Serial port busy")
		}
		return &mockPort{}, nil
	})

	_, err := openPortWithRetries(context.Background(), "/dev/ttyespbrew-test-absent", &serial.Mode{BaudRate: 115200}, time.Second)
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if attempts != 3 {
		t.Errorf("expected 3 open attempts, got %d", attempts)
	}
}

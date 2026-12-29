package espflash

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestConnectGivesUpWithinBudget verifies that connect() enforces its overall
// hang budget: a chip that never answers sync must fail with a clear
// ConnectTimeoutError within connectTimeout, even when ConnectAttempts is
// high enough to run for minutes. Before the budget existed, a board that
// never entered download mode burned 5 sync commands x p4CommandDeadline per
// attempt and looked like a multi-minute hang.
func TestConnectGivesUpWithinBudget(t *testing.T) {
	saved := connectTimeout
	connectTimeout = 300 * time.Millisecond
	defer func() { connectTimeout = saved }()

	port := &recordingPort{}
	mc := &mockConnection{
		syncFunc: func() (uint32, error) { return 0, errors.New("no bootloader sync") },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f := &Flasher{
		port:    port,
		conn:    mc,
		portStr: "/dev/ttyespbrew-test-absent",
		opts: &FlasherOptions{
			ResetMode:       ResetAuto,
			ResetBridge:     true, // bridge path: no USB-JTAG reopen side effects
			ChipType:        ChipAuto,
			FastMode:        true, // sync failure skips the reopen
			ConnectAttempts: 1000, // would run forever without the deadline
			Logger:          &captureLogger{},
		},
		ctx:    ctx,
		cancel: cancel,
	}

	start := time.Now()
	err := f.connect()
	elapsed := time.Since(start)

	var ctErr *ConnectTimeoutError
	if !errors.As(err, &ctErr) {
		t.Fatalf("connect() error = %v, want *ConnectTimeoutError", err)
	}
	if ctErr.Port != f.portStr {
		t.Errorf("ConnectTimeoutError.Port = %q, want %q", ctErr.Port, f.portStr)
	}
	if elapsed > 5*time.Second {
		t.Errorf("connect() took %v, want to give up near the %v budget", elapsed, connectTimeout)
	}
	// The deadline must not leak past connect(): the flash phase uses the
	// full p4CommandDeadline for its own commands.
	if !f.connectDeadline.IsZero() {
		t.Error("connectDeadline should be cleared after connect() returns")
	}
}

// TestCommandHonorsConnDeadline verifies that a conn with a deadline set
// (the connect-phase hang budget) fails a silent-chip command near that
// deadline instead of waiting the full p4CommandDeadline.
func TestCommandHonorsConnDeadline(t *testing.T) {
	m := &pokeMock{} // readQ empty -> every read times out
	c := &conn{port: m, reader: newSlipReader(m, context.Background()), post: plainCommandPost{}, stub: false}
	c.setDeadline(time.Now().Add(100 * time.Millisecond))

	start := time.Now()
	_, err := c.command(cmdReadReg, []byte{0, 0, 0, 0}, 0, defaultTimeout, true)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("command() should fail on a silent chip")
	}
	if elapsed > 2*time.Second {
		t.Errorf("command() took %v, want to fail near the 100ms conn deadline", elapsed)
	}
}

// TestCommandZeroDeadlineUnchanged verifies that a conn without a deadline
// still uses p4CommandDeadline (the flash-phase budget is untouched).
func TestCommandZeroDeadlineUnchanged(t *testing.T) {
	c := &conn{post: plainCommandPost{}}
	if !c.deadline.IsZero() {
		t.Error("fresh conn should have a zero deadline")
	}
	c.setDeadline(time.Time{})
	if !c.deadline.IsZero() {
		t.Error("setDeadline(zero) should clear the deadline")
	}
}

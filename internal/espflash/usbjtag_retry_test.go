package espflash

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.bug.st/serial"
)

// countingFailingPort simulates the wedge signature at the fd level: the
// device re-enumerated mid-sequence, so every modem line write fails — but
// the writes are counted so tests can verify the sequence was re-run.
type countingFailingPort struct {
	writes int
}

func (p *countingFailingPort) SetDTR(bool) error          { p.writes++; return errors.New("device gone") }
func (p *countingFailingPort) SetRTS(bool) error          { p.writes++; return errors.New("device gone") }
func (p *countingFailingPort) Write([]byte) (int, error)  { return 0, nil }
func (p *countingFailingPort) Read([]byte) (int, error)   { return 0, nil }
func (p *countingFailingPort) SetMode(*serial.Mode) error { return nil }
func (p *countingFailingPort) Close() error               { return nil }
func (p *countingFailingPort) ResetInputBuffer() error    { return nil }
func (p *countingFailingPort) ResetOutputBuffer() error   { return nil }
func (p *countingFailingPort) GetModemStatusBits() (*serial.ModemStatusBits, error) {
	return nil, nil
}
func (p *countingFailingPort) Break(time.Duration) error           { return nil }
func (p *countingFailingPort) Drain() error                        { return nil }
func (p *countingFailingPort) SetReadTimeout(time.Duration) error  { return nil }
func (p *countingFailingPort) SetWriteTimeout(time.Duration) error { return nil }

// silentPort records line writes like recordingPort but fails reads, so the
// real conn built by reopenPort() fails its sync reads immediately instead of
// waiting out the connect deadline.
type silentPort struct {
	*recordingPort
}

func (p *silentPort) Read([]byte) (int, error) { return 0, errors.New("no bootloader data") }

// TestUSBJTAGSerialResetReturnsWriteError verifies the reset sequence reports
// failed line writes instead of swallowing them. A lost write — especially
// the final "EN released" write — can leave the chip held in reset while the
// USB-Serial-JTAG controller keeps enumerating (the wedge in
// wiki/usb-wedge-after-successful-flash.md), so callers must know about it.
func TestUSBJTAGSerialResetReturnsWriteError(t *testing.T) {
	if err := usbJTAGSerialReset(&countingFailingPort{}); err == nil {
		t.Error("usbJTAGSerialReset on a failing port = nil, want write error")
	}
	if err := usbJTAGSerialReset(&recordingPort{}); err != nil {
		t.Errorf("usbJTAGSerialReset on a healthy port = %v, want nil", err)
	}
}

// TestConnectViaUSBJTAGRetriesSequenceOnReopenedPort verifies the esptool
// ResetStrategy discipline in connectViaUSBJTAG: when the reset sequence's
// line writes fail (device re-enumerated mid-sequence) or the chip never
// answers sync, the WHOLE sequence is re-run on the reopened port so the
// final "EN released" write lands. Without this, a lost release write wedges
// the board (enumerated, opens, 0 bytes) until a physical replug.
//
// Scenario: attempt 1 runs the sequence on a failing port (writes lost) and
// the reopen eventually lands on healthy1; sync fails, so attempt 2 re-runs
// the sequence on healthy1 and reopens onto healthy2; attempt 3 re-runs it on
// healthy2. Every reopened port must have received the sequence — that is the
// fix: the release write lands on a fresh fd.
func TestConnectViaUSBJTAGRetriesSequenceOnReopenedPort(t *testing.T) {
	healthy1 := &silentPort{recordingPort: &recordingPort{}}
	healthy2 := &silentPort{recordingPort: &recordingPort{}}

	openCalls := 0
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		openCalls++
		switch openCalls {
		case 1:
			return nil, errors.New("not yet re-enumerated")
		case 2:
			return healthy1, nil
		default:
			return healthy2, nil
		}
	})
	savedBudget := reopenPortBudget
	reopenPortBudget = 20 * time.Millisecond
	t.Cleanup(func() { reopenPortBudget = savedBudget })

	// Shrink the per-command deadline so the real conns built by reopenPort()
	// fail their sync reads in milliseconds instead of busy-looping for the
	// full command budget against a silent port.
	savedCmdDeadline := p4CommandDeadline
	p4CommandDeadline = 100 * time.Millisecond
	t.Cleanup(func() { p4CommandDeadline = savedCmdDeadline })

	log := &captureLogger{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stale := &countingFailingPort{}
	f := &Flasher{
		port:    stale,
		conn:    &mockConnection{},
		portStr: "/dev/ttyespbrew-test-absent",
		opts:    &FlasherOptions{BaudRate: 115200, Logger: log},
		ctx:     ctx,
		cancel:  cancel,
	}
	// Generous budget: the point of this test is the retry discipline, not
	// the deadline (which TestConnectViaUSBJTAGHonorsConnectDeadline covers).
	f.connectDeadline = time.Now().Add(10 * time.Second)

	if f.connectViaUSBJTAG() {
		t.Fatal("connectViaUSBJTAG = true against a silent port, want false")
	}

	// The stale port saw one full sequence whose writes were all lost.
	if stale.writes < 8 {
		t.Errorf("stale port line writes = %d, want >= 8 (one full sequence)", stale.writes)
	}
	// The sequence must have been re-run on the reopened ports — that is the
	// whole point of the retry: the "EN released" write has to land on a
	// fresh fd after the device re-enumerated.
	if len(healthy1.rtsCalls) == 0 {
		t.Error("reopened port healthy1 never received the reset sequence")
	}
	if len(healthy2.rtsCalls) == 0 {
		t.Error("reopened port healthy2 never received the reset sequence")
	}
	if !log.has("line write failed") {
		t.Errorf("expected a warning about the failed line writes, got: %v", log.msgs)
	}
	if !log.has("did not enter bootloader") {
		t.Errorf("expected a warning about the failed sync, got: %v", log.msgs)
	}
}

// TestConnectViaUSBJTAGHonorsConnectDeadline verifies the retry loop is
// bounded by the connect-phase budget: once connectDeadline has passed,
// connectViaUSBJTAG gives up immediately instead of burning more reset
// cycles (the 20s hang budget must hold even with retries).
func TestConnectViaUSBJTAGHonorsConnectDeadline(t *testing.T) {
	savedBudget := reopenPortBudget
	reopenPortBudget = 20 * time.Millisecond
	t.Cleanup(func() { reopenPortBudget = savedBudget })

	log := &captureLogger{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stale := &countingFailingPort{}
	f := &Flasher{
		port:    stale,
		conn:    &mockConnection{},
		portStr: "/dev/ttyespbrew-test-absent",
		opts:    &FlasherOptions{BaudRate: 115200, Logger: log},
		ctx:     ctx,
		cancel:  cancel,
	}
	f.connectDeadline = time.Now().Add(-time.Second) // already exhausted

	start := time.Now()
	if f.connectViaUSBJTAG() {
		t.Fatal("connectViaUSBJTAG = true with an exhausted budget, want false")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("connectViaUSBJTAG took %s with an exhausted budget, want immediate give-up", elapsed)
	}
	if stale.writes != 0 {
		t.Errorf("reset sequence ran %d line writes after the budget expired, want 0", stale.writes)
	}
	if !log.has("exhausted the connect budget") {
		t.Errorf("expected a budget-exhausted warning, got: %v", log.msgs)
	}
}

// TestNewClosesPortWithLinesDeasserted verifies the connect-failure path in
// New(): when the bootloader connect fails (e.g. the probe's context expired
// mid-reset-sequence), the port must be closed through Flasher.Close() — which
// deasserts DTR/RTS first — not through a raw port close. Closing with the
// lines asserted can leave the chip held in reset while the USB-Serial-JTAG
// controller keeps enumerating: the wedge in
// wiki/usb-wedge-after-successful-flash.md.
func TestNewClosesPortWithLinesDeasserted(t *testing.T) {
	var opened *recordingPort
	withFakeOpen(t, func(string, *serial.Mode) (serial.Port, error) {
		opened = &recordingPort{}
		return opened, nil
	})
	savedCmd := p4CommandDeadline
	p4CommandDeadline = 50 * time.Millisecond
	t.Cleanup(func() { p4CommandDeadline = savedCmd })
	savedCT := connectTimeout
	connectTimeout = 300 * time.Millisecond
	t.Cleanup(func() { connectTimeout = savedCT })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opts := DefaultOptions()
	opts.ConnectAttempts = 1
	opts.OpenTimeout = time.Second

	f, err := New(ctx, "/dev/ttyespbrew-test-absent", opts)
	if err == nil {
		_ = f.Close()
		t.Fatal("New succeeded against a silent port, want error")
	}
	if opened == nil {
		t.Fatal("port was never opened")
	}
	if opened.closeCount != 1 {
		t.Errorf("closeCount = %d, want 1", opened.closeCount)
	}
	if len(opened.dtrCalls) == 0 || opened.dtrCalls[len(opened.dtrCalls)-1] != false {
		t.Errorf("last DTR write = %v, want false (deassert before close on the error path)", lastOf(opened.dtrCalls))
	}
	if len(opened.rtsCalls) == 0 || opened.rtsCalls[len(opened.rtsCalls)-1] != false {
		t.Errorf("last RTS write = %v, want false (deassert before close on the error path)", lastOf(opened.rtsCalls))
	}
}

// TestConnectViaUSBJTAGStopsOnContextCancel verifies the retry loop honours
// caller cancellation, not just the connect budget: when the caller's context
// is done (e.g. the port probe's short timeout), connectViaUSBJTAG must stop
// immediately instead of firing more reset/re-enumeration cycles at a board
// whose probe was abandoned.
func TestConnectViaUSBJTAGStopsOnContextCancel(t *testing.T) {
	savedBudget := reopenPortBudget
	reopenPortBudget = 20 * time.Millisecond
	t.Cleanup(func() { reopenPortBudget = savedBudget })

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled

	log := &captureLogger{}
	stale := &countingFailingPort{}
	f := &Flasher{
		port:    stale,
		conn:    &mockConnection{},
		portStr: "/dev/ttyespbrew-test-absent",
		opts:    &FlasherOptions{BaudRate: 115200, Logger: log},
		ctx:     ctx,
		cancel:  cancel,
	}
	f.connectDeadline = time.Now().Add(10 * time.Second) // budget NOT exhausted

	start := time.Now()
	if f.connectViaUSBJTAG() {
		t.Fatal("connectViaUSBJTAG = true with a cancelled context, want false")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("connectViaUSBJTAG took %s with a cancelled context, want immediate stop", elapsed)
	}
	if stale.writes != 0 {
		t.Errorf("reset sequence ran %d line writes after cancellation, want 0", stale.writes)
	}
}

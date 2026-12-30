package espflash

import (
	"context"
	"errors"
	"testing"

	"go.bug.st/serial"
)

// failingPort simulates a port whose device re-enumerated away: every modem
// line write fails, like writes to a stale fd on macOS.
type failingPort struct {
	*recordingPort
}

func (p *failingPort) SetDTR(bool) error { return errors.New("device gone") }
func (p *failingPort) SetRTS(bool) error { return errors.New("device gone") }

// TestHardResetReturnsWriteError verifies hardReset reports failed line
// writes instead of silently swallowing them — a failed write means the chip
// may still be held in reset and the caller must retry.
func TestHardResetReturnsWriteError(t *testing.T) {
	p := &failingPort{recordingPort: &recordingPort{}}
	if err := hardReset(p, true); err == nil {
		t.Error("hardReset(usesUSB=true) = nil, want write error")
	}
	if err := hardReset(p, false); err == nil {
		t.Error("hardReset(usesUSB=false) = nil, want write error")
	}
}

// TestHardResetUSBResilientRetries verifies the esptool-style
// retry-on-disconnect discipline: when the hard reset's line writes fail
// (the device re-enumerated after flashEnd), the flasher closes the stale
// fd, reopens the port and retries the sequence so the final "EN released"
// write lands. Without this, a lost release write leaves the chip held in
// reset while the USB controller keeps enumerating — the wedge in
// wiki/usb-wedge-after-successful-flash.md.
func TestHardResetUSBResilientRetries(t *testing.T) {
	healthy := &recordingPort{}

	saved := openPortFn
	openPortFn = func(string, *serial.Mode) (serial.Port, error) { return healthy, nil }
	t.Cleanup(func() { openPortFn = saved })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	log := &captureLogger{}
	f := &Flasher{
		port:    &failingPort{recordingPort: &recordingPort{}},
		conn:    &mockConnection{}, // isStub=false, flashEnd no-op
		opts:    &FlasherOptions{BaudRate: 115200, Logger: log},
		portStr: "/dev/ttyespbrew-test-absent",
		usesUSB: true,
		ctx:     ctx,
		cancel:  cancel,
	}

	f.hardResetUSBResilient()

	if f.port != serial.Port(healthy) {
		t.Errorf("port was not replaced by the reopened one")
	}
	if log.has("could not complete") {
		t.Errorf("retry should have succeeded on the reopened port, got: %v", log.has("could not complete"))
	}
	if !log.has("USB hard reset write failed") {
		t.Error("expected a warning about the failed first attempt")
	}
	// The healthy port must have received the full sequence and ended with
	// the lines deasserted (EN released).
	if len(healthy.rtsCalls) == 0 {
		t.Fatal("reopened port received no RTS writes")
	}
	if healthy.rtsCalls[len(healthy.rtsCalls)-1] != false {
		t.Errorf("last RTS write = true, want false (chip must not be left held in reset)")
	}
}

// TestCloseDeassertsLines verifies Close() deasserts DTR/RTS before closing
// the port, so a port is never closed with the chip held in reset.
func TestCloseDeassertsLines(t *testing.T) {
	port := &recordingPort{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	f := &Flasher{
		port:    port,
		conn:    &mockConnection{},
		opts:    &FlasherOptions{},
		portStr: "/dev/ttyespbrew-test-absent",
		ctx:     ctx,
		cancel:  cancel,
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if port.closeCount != 1 {
		t.Errorf("closeCount = %d, want 1", port.closeCount)
	}
	if len(port.dtrCalls) == 0 || port.dtrCalls[len(port.dtrCalls)-1] != false {
		t.Errorf("last DTR write = %v, want false (deassert before close)", lastOf(port.dtrCalls))
	}
	if len(port.rtsCalls) == 0 || port.rtsCalls[len(port.rtsCalls)-1] != false {
		t.Errorf("last RTS write = %v, want false (deassert before close)", lastOf(port.rtsCalls))
	}
}

func lastOf(b []bool) interface{} {
	if len(b) == 0 {
		return "<none>"
	}
	return b[len(b)-1]
}

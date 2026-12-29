package flash

import (
	"testing"

	"github.com/georgik/espbrew-go/internal/espflash"
)

// TestNewFlasherZeroValueDefaults verifies that a partially-built
// FlasherOptions gets the library defaults for the fields whose zero value is
// a trap. ResetMode is the critical one: espflash.ResetDefault is the iota
// zero, so a caller that leaves it unset used to silently get the DTR/RTS
// bridge reset for every board — native USB-JTAG chips (ESP32-C3/S3) never
// answer sync under that strategy and the flash stalls.
func TestNewFlasherZeroValueDefaults(t *testing.T) {
	opts := &FlasherOptions{
		BaudRate:      115200,
		FlashBaudRate: 921600,
		Compress:      false, // explicit choice: must be preserved
	}
	f := NewFlasher(opts)

	if f.opts.ResetMode != espflash.ResetAuto {
		t.Errorf("ResetMode = %v, want ResetAuto (zero value must not mean ResetDefault)", f.opts.ResetMode)
	}
	if f.opts.BaudRate != 115200 {
		t.Errorf("BaudRate = %d, want 115200 (explicit value preserved)", f.opts.BaudRate)
	}
	if f.opts.FlashBaudRate != 921600 {
		t.Errorf("FlashBaudRate = %d, want 921600 (explicit value preserved)", f.opts.FlashBaudRate)
	}
	if f.opts.Compress {
		t.Error("Compress = true, want false (explicit choice preserved)")
	}
}

func TestNewFlasherNilOpts(t *testing.T) {
	f := NewFlasher(nil)
	if f.opts.ResetMode != espflash.ResetAuto {
		t.Errorf("ResetMode = %v, want ResetAuto", f.opts.ResetMode)
	}
	if f.opts.BaudRate != 115200 || f.opts.FlashBaudRate != 460800 {
		t.Errorf("bauds = %d/%d, want 115200/460800", f.opts.BaudRate, f.opts.FlashBaudRate)
	}
	if !f.opts.Compress {
		t.Error("Compress = false, want true (nil opts historically default to compression on)")
	}
}

func TestNewFlasherFillsZeroBauds(t *testing.T) {
	f := NewFlasher(&FlasherOptions{})
	if f.opts.BaudRate != 115200 {
		t.Errorf("BaudRate = %d, want 115200", f.opts.BaudRate)
	}
	if f.opts.FlashBaudRate != 460800 {
		t.Errorf("FlashBaudRate = %d, want 460800", f.opts.FlashBaudRate)
	}
}

//go:build windows

package espflash

import (
	"time"

	"go.bug.st/serial"
)

// hardResetUSB performs a hardware reset for USB-JTAG/Serial devices on Windows.
// On Windows, a single hardReset is not sufficient for USB CDC devices.
// Performing two resets (first non-USB, then USB timing) reliably triggers
// the chip to restart. It returns the first write error so callers can retry
// on a re-enumerated device (see Flasher.hardResetUSBResilient).
func hardResetUSB(port serial.Port) error {
	err := hardReset(port, false)
	time.Sleep(defaultResetDelay)
	if err2 := hardReset(port, true); err2 != nil && err == nil {
		err = err2
	}
	return err
}

//go:build !windows

package espflash

import "go.bug.st/serial"

// hardResetUSB performs a hardware reset for USB-JTAG/Serial devices.
// On non-Windows platforms, this delegates to the standard hardReset
// which uses SetRTS/SetDTR through the serial library. It returns the
// first write error so callers can retry on a re-enumerated device
// (see Flasher.hardResetUSBResilient).
func hardResetUSB(port serial.Port) error {
	return hardReset(port, true)
}

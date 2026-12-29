package main

import (
	"fmt"
	"strings"

	"github.com/georgik/espbrew-go/internal/device"
)

// findESPDeviceOrExplain picks the first ESP device on this machine. When no
// ESP device is found it returns an error that says what was actually seen on
// the serial bus, so "nothing plugged in" and "ports exist but none is an ESP"
// are distinguishable. The bare "--port required or no ESP devices found"
// message left the user guessing whether espbrew had looked in the right place.
func findESPDeviceOrExplain() (string, error) {
	scanner := device.NewScanner()
	espPorts, espErr := scanner.ScanESP()
	if espErr == nil && len(espPorts) > 0 {
		return espPorts[0].Path, nil
	}

	// Nothing matched. List what the scanner actually saw so the error is
	// actionable instead of opaque.
	all, scanErr := scanner.Scan()
	if scanErr != nil {
		return "", fmt.Errorf("no ESP device found and the serial scan failed (%v). Connect a board, or pass --port", scanErr)
	}
	if len(all) == 0 {
		return "", fmt.Errorf("no ESP device found: no serial ports at all. Connect a board, or pass --port")
	}
	paths := make([]string, len(all))
	for i, p := range all {
		paths[i] = p.Path
	}
	return "", fmt.Errorf("no ESP device found. Scanned serial ports: %s. None reports an Espressif VID/PID. Connect an ESP board, or pass --port",
		strings.Join(paths, ", "))
}

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/device"
	"github.com/georgik/espbrew-go/internal/espflash"
	"github.com/rs/zerolog/log"
)

// findESPDeviceOrExplain picks the first ESP device on this machine. When no
// ESP device is found it returns an error that says what was actually seen on
// the serial bus, so "nothing plugged in" and "ports exist but none is an ESP"
// are distinguishable. The bare "--port required or no ESP devices found"
// message left the user guessing whether espbrew had looked in the right place.
func findESPDeviceOrExplain() (string, error) {
	return findESPDeviceForChip(0)
}

// findESPDeviceForChip is findESPDeviceOrExplain with chip awareness: when the
// project's chip is known and several ESP devices are attached, it probes each
// port's chip identity and picks the one that matches. Without this, a two-
// board rig auto-flashed the S3 project into the C3 board's port (first ESP
// VID/PID wins), and the mismatch only surfaced as an opaque stub-load timeout.
func findESPDeviceForChip(chip chips.Chip) (string, error) {
	scanner := device.NewScanner()
	espPorts, espErr := scanner.ScanESP()
	if espErr == nil && len(espPorts) > 0 {
		return selectESPDevice(espPorts, chip, probePortChip)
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

// selectESPDevice picks one of the scanned ESP ports. A single port is taken
// as-is (no probing — the board is not disturbed). With several ports and a
// known project chip, each port is probed for its chip identity and the first
// match wins. probe is injected so the selection logic is testable without
// hardware.
func selectESPDevice(ports []device.DeviceInfo, chip chips.Chip, probe func(string) (chips.Chip, error)) (string, error) {
	if len(ports) == 1 {
		return ports[0].Path, nil
	}

	if chip != 0 {
		for _, p := range ports {
			got, err := probe(p.Path)
			if err != nil {
				log.Debug().Err(err).Str("port", p.Path).Msg("Port probe failed while matching project chip")
				continue
			}
			if got == chip {
				log.Info().Str("port", p.Path).Str("chip", chip.String()).
					Msg("Auto-selected ESP device matching the project chip")
				return p.Path, nil
			}
		}
		log.Warn().Str("chip", chip.String()).Str("port", ports[0].Path).
			Msg("No ESP port answered as the project chip; falling back to the first ESP device")
	} else {
		paths := make([]string, len(ports))
		for i, p := range ports {
			paths[i] = p.Path
		}
		log.Warn().Strs("ports", paths).Str("port", ports[0].Path).
			Msg("Multiple ESP devices found; using the first one — pass --port to choose")
	}
	return ports[0].Path, nil
}

// probePortChip opens a port, connects to its ROM bootloader and reads the
// chip identity, then resets the chip so it keeps running its app. It tries
// the auto reset strategy first and the native USB-JTAG reset second (a
// UART-bridge board answers to DTR/RTS, a native USB-JTAG board to the
// peripheral reset). The whole probe is capped well under the 20 s operation
// budget so a dead board cannot stall device selection.
func probePortChip(port string) (chips.Chip, error) {
	var lastErr error
	for _, mode := range []espflash.ResetMode{espflash.ResetAuto, espflash.ResetUSBJTAG} {
		opts := espflash.DefaultOptions()
		opts.ResetMode = mode
		opts.ConnectAttempts = 2
		opts.OpenTimeout = 3 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		f, err := espflash.New(ctx, port, opts)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		name := f.ChipName()
		// Let the chip boot its app again — probing must not leave the board
		// sitting in the bootloader.
		f.Reset()
		_ = f.Close()
		cancel()
		chip, ok := chips.ParseChip(name)
		if !ok {
			return 0, fmt.Errorf("port %s answered as unknown chip %q", port, name)
		}
		return chip, nil
	}
	return 0, fmt.Errorf("port %s did not answer: %w", port, lastErr)
}

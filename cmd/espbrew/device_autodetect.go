package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/device"
	"github.com/georgik/espbrew-go/internal/espflash"
	flashlib "github.com/georgik/espbrew-go/internal/flash"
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
		return selectESPDevice(espPorts, chip, func(p string) (chips.Chip, error) {
			return probePortChip(p, chip)
		})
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
//
// When the project chip is known (chip != 0) it is forced onto the probe
// connection: native USB-JTAG families are then routed straight to the
// peripheral reset on the first attempt (no wasted bridge-reset dance that
// leaves the board mid-re-enumeration), and finishConnect verifies the port's
// actual identity — a different board fails fast as a chip mismatch instead
// of being probed with both reset strategies.
func probePortChip(port string, chip chips.Chip) (chips.Chip, error) {
	var lastErr error
	for _, mode := range []espflash.ResetMode{espflash.ResetAuto, espflash.ResetUSBJTAG} {
		opts := espflash.DefaultOptions()
		opts.ResetMode = mode
		opts.ConnectAttempts = 2
		opts.OpenTimeout = 3 * time.Second
		if chip != 0 {
			opts.ChipType = flashlib.EspflashChipType(chip)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		f, err := espflash.New(ctx, port, opts)
		if err != nil {
			cancel()
			lastErr = err
			var mismatch *espflash.ChipMismatchError
			if errors.As(err, &mismatch) {
				// The port answered — it is just a different board. Retrying
				// with the other reset strategy cannot change that.
				return 0, err
			}
			continue
		}
		name := f.ChipName()
		// Let the chip boot its app again — probing must not leave the board
		// sitting in the bootloader.
		f.Reset()
		_ = f.Close()
		cancel()
		// Settle delay: the probe's reset toggles EN through the USB-Serial-JTAG
		// controller, which can make the device re-enumerate. Give macOS time
		// to finish that before the caller (the flash) opens the port again —
		// opening inside the re-enumeration window attaches to a dying instance
		// and the device then fails every USB transaction (kernel log:
		// 0xe00002ed transaction errors on all endpoints), which wedges the
		// board until a physical replug. Observed intermittently on the
		// ESP-IDF VoCat bench (wiki/usb-wedge-after-successful-flash.md).
		time.Sleep(300 * time.Millisecond)
		chipName, ok := chips.ParseChip(name)
		if !ok {
			return 0, fmt.Errorf("port %s answered as unknown chip %q", port, name)
		}
		return chipName, nil
	}
	return 0, fmt.Errorf("port %s did not answer: %w", port, lastErr)
}

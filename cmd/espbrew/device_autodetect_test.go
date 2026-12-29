package main

import (
	"errors"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/device"
)

// TestSelectESPDevice covers the chip-aware port selection used when several
// ESP boards are attached. The probe function is injected, so no hardware is
// needed.
func TestSelectESPDevice(t *testing.T) {
	ports := []device.DeviceInfo{
		{Path: "/dev/ttyespbrew-test-a"},
		{Path: "/dev/ttyespbrew-test-b"},
	}

	t.Run("single port needs no probe", func(t *testing.T) {
		probeCalled := false
		probe := func(string) (chips.Chip, error) {
			probeCalled = true
			return 0, errors.New("must not be called")
		}
		got, err := selectESPDevice([]device.DeviceInfo{{Path: "/dev/ttyespbrew-test-a"}}, chips.ChipESP32S3, probe)
		if err != nil || got != "/dev/ttyespbrew-test-a" {
			t.Fatalf("got %q, %v", got, err)
		}
		if probeCalled {
			t.Error("single port must be taken as-is without probing")
		}
	})

	t.Run("picks the port matching the project chip", func(t *testing.T) {
		// The rig trap: the C3 board enumerates first, the S3 project must
		// still land on the S3's port.
		probe := func(port string) (chips.Chip, error) {
			switch port {
			case "/dev/ttyespbrew-test-a":
				return chips.ChipESP32C3, nil
			case "/dev/ttyespbrew-test-b":
				return chips.ChipESP32S3, nil
			}
			return 0, errors.New("unexpected port")
		}
		got, err := selectESPDevice(ports, chips.ChipESP32S3, probe)
		if err != nil {
			t.Fatal(err)
		}
		if got != "/dev/ttyespbrew-test-b" {
			t.Errorf("got %q, want the S3's port /dev/ttyespbrew-test-b", got)
		}
	})

	t.Run("probe failures are skipped", func(t *testing.T) {
		probe := func(port string) (chips.Chip, error) {
			if port == "/dev/ttyespbrew-test-a" {
				return 0, errors.New("port busy")
			}
			return chips.ChipESP32S3, nil
		}
		got, err := selectESPDevice(ports, chips.ChipESP32S3, probe)
		if err != nil || got != "/dev/ttyespbrew-test-b" {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("no match falls back to the first port", func(t *testing.T) {
		probe := func(string) (chips.Chip, error) {
			return chips.ChipESP32C3, nil
		}
		got, err := selectESPDevice(ports, chips.ChipESP32S3, probe)
		if err != nil {
			t.Fatal(err)
		}
		if got != "/dev/ttyespbrew-test-a" {
			t.Errorf("got %q, want the first port as fallback", got)
		}
	})

	t.Run("unknown chip uses the first port without probing", func(t *testing.T) {
		probeCalled := false
		probe := func(string) (chips.Chip, error) {
			probeCalled = true
			return 0, nil
		}
		got, err := selectESPDevice(ports, 0, probe)
		if err != nil || got != "/dev/ttyespbrew-test-a" {
			t.Fatalf("got %q, %v", got, err)
		}
		if probeCalled {
			t.Error("unknown chip must not trigger probes")
		}
	})
}

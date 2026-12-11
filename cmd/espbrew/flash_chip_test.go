package main

import (
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestChipInFeaturesS31 guards the chip feature list against a typical
// esp-hal Cargo.toml, where the chip is named in an esp-hal features array:
//
//	esp-hal = { git = "...", features = ["esp32s31", "unstable"] }
//
// Before "esp32s31" was added to the list, detection returned 0 and the
// client silently fell back to converting the S31 ELF as an ESP32-C3 image.
func TestChipInFeaturesS31(t *testing.T) {
	line := `esp-hal = { git = "https://github.com/esp-rs/esp-hal.git", rev = "08cad71", features = ["esp32s31", "unstable"] }`
	chip, ok := chipInFeatures("esp-hal", line)
	if !ok {
		t.Fatal("chipInFeatures did not detect esp32s31")
	}
	if chip != chips.ChipESP32S31 {
		t.Errorf("chip = %s, want esp32s31", chip)
	}
}

// TestChipInFeaturesNoFalsePositive makes sure "esp32" does not match inside
// a longer chip name like "esp32s31" (the quoted-string match must be exact).
func TestChipInFeaturesNoFalsePositive(t *testing.T) {
	line := `esp-hal = { features = ["esp32s31"] }`
	chip, ok := chipInFeatures("esp-hal", line)
	if !ok {
		t.Fatal("chipInFeatures did not detect esp32s31")
	}
	if chip != chips.ChipESP32S31 {
		t.Errorf("chip = %s, want esp32s31 (not %s)", chip, chips.ChipESP32)
	}
}

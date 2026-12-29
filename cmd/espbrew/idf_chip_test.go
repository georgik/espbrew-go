package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestDetectChipFromIDFProject verifies that an ESP-IDF project's target is
// read from sdkconfig (falling back to sdkconfig.defaults). Without this,
// ChipType stays ChipAuto and the espflash layer picks the UART-bridge reset
// strategy, which cannot reliably latch a native USB-JTAG board (ESP32-C3/S3)
// into download mode — the chip never answers sync and the flash stalls.
func TestDetectChipFromIDFProject(t *testing.T) {
	t.Run("sdkconfig", func(t *testing.T) {
		dir := t.TempDir()
		content := "CONFIG_IDF_TARGET_ARCH_RISCV=y\nCONFIG_IDF_TARGET_ARCH=\"riscv\"\nCONFIG_IDF_TARGET=\"esp32c3\"\n"
		if err := os.WriteFile(filepath.Join(dir, "sdkconfig"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectChipFromIDFProject(dir); got != chips.ChipESP32C3 {
			t.Errorf("detectChipFromIDFProject = %v, want %v", got, chips.ChipESP32C3)
		}
	})

	t.Run("sdkconfig.defaults fallback", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sdkconfig.defaults"), []byte("CONFIG_IDF_TARGET=\"esp32s3\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectChipFromIDFProject(dir); got != chips.ChipESP32S3 {
			t.Errorf("detectChipFromIDFProject = %v, want %v", got, chips.ChipESP32S3)
		}
	})

	t.Run("sdkconfig wins over defaults", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sdkconfig"), []byte("CONFIG_IDF_TARGET=\"esp32c6\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sdkconfig.defaults"), []byte("CONFIG_IDF_TARGET=\"esp32s3\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectChipFromIDFProject(dir); got != chips.ChipESP32C6 {
			t.Errorf("detectChipFromIDFProject = %v, want %v", got, chips.ChipESP32C6)
		}
	})

	t.Run("missing files", func(t *testing.T) {
		if got := detectChipFromIDFProject(t.TempDir()); got != 0 {
			t.Errorf("detectChipFromIDFProject = %v, want 0", got)
		}
	})

	t.Run("unknown target", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sdkconfig"), []byte("CONFIG_IDF_TARGET=\"esp3299\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectChipFromIDFProject(dir); got != 0 {
			t.Errorf("detectChipFromIDFProject = %v, want 0", got)
		}
	})

	// CONFIG_IDF_TARGET_ARCH must not be mistaken for CONFIG_IDF_TARGET.
	t.Run("arch line ignored", func(t *testing.T) {
		dir := t.TempDir()
		content := "CONFIG_IDF_TARGET_ARCH=\"riscv\"\n"
		if err := os.WriteFile(filepath.Join(dir, "sdkconfig"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectChipFromIDFProject(dir); got != 0 {
			t.Errorf("detectChipFromIDFProject = %v, want 0 (ARCH line is not a target)", got)
		}
	})
}

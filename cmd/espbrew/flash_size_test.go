package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the flash-size resolution that fixes the sub-4MB Rust
// flash bug (wiki/rust-cluster-flash-size.md): the partition table is
// generated from the resolved size, so it can never exceed the target's
// declared flash. They are machine-independent: sdkconfig fixtures live in
// t.TempDir() and the package-level resolution state is saved/restored.

// resetFlashSizeState snapshots the flash-size resolution globals and restores
// them after the test, so tests do not leak state into each other.
func resetFlashSizeState(t *testing.T) {
	t.Helper()
	savedFlag, savedExplicit, savedDevice := flashOpts.flashSize, fsFlagExplicit, deviceFlashSizeMB
	savedDir, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() {
		flashOpts.flashSize = savedFlag
		fsFlagExplicit = savedExplicit
		deviceFlashSizeMB = savedDevice
		_ = os.Chdir(savedDir)
	})
	flashOpts.flashSize = "keep"
	fsFlagExplicit = false
	deviceFlashSizeMB = 0
}

func TestParseFlashSizeMB(t *testing.T) {
	tests := []struct {
		in   string
		want uint32
		ok   bool
	}{
		{"2MB", 2, true},
		{"4MB", 4, true},
		{"16MB", 16, true},
		{"128MB", 128, true},
		{"2mb", 2, true},
		{"2M", 2, true},
		{"2", 2, true},
		{" 8MB ", 8, true},
		{"3MB", 0, false},  // not a supported SPI flash size
		{"0", 0, false},    //
		{"keep", 0, false}, //
		{"", 0, false},     //
		{"abc", 0, false},  //
	}
	for _, tc := range tests {
		got, ok := parseFlashSizeMB(tc.in)
		assert.Equal(t, tc.ok, ok, "parseFlashSizeMB(%q) ok", tc.in)
		if ok {
			assert.Equal(t, tc.want, got, "parseFlashSizeMB(%q)", tc.in)
		}
	}
}

func TestResolveFlashSizeMB_FlagWins(t *testing.T) {
	resetFlashSizeState(t)

	// Explicit --fs beats everything, including a device property.
	deviceFlashSizeMB = 8
	fsFlagExplicit = true
	flashOpts.flashSize = "2MB"
	mb, err := resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(2), mb)

	// An invalid explicit value is a hard error, not a silent fallback.
	flashOpts.flashSize = "3MB"
	_, err = resolveFlashSizeMB()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --fs value")
}

func TestResolveFlashSizeMB_DeviceProperty(t *testing.T) {
	resetFlashSizeState(t)

	// espbrew.toml flash_size (network-device mode) applies when --fs was not
	// set explicitly.
	deviceFlashSizeMB = 2
	mb, err := resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(2), mb)

	// ...and it beats a project-declared size from flash_args: the device
	// property is the user's explicit statement about the physical board.
	deviceFlashSizeMB = 2
	flashOpts.flashSize = "4MB" // populated from flash_args, not --fs
	mb, err = resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(2), mb)
}

func TestResolveFlashSizeMB_SDKConfig(t *testing.T) {
	resetFlashSizeState(t)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sdkconfig"),
		[]byte("CONFIG_IDF_TARGET=\"esp32c3\"\nCONFIG_ESPTOOLPY_FLASHSIZE=\"2MB\"\n"), 0o644))
	require.NoError(t, os.Chdir(dir))

	mb, err := resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(2), mb)

	// sdkconfig.defaults is the fallback when sdkconfig is absent.
	require.NoError(t, os.Remove(filepath.Join(dir, "sdkconfig")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sdkconfig.defaults"),
		[]byte("CONFIG_ESPTOOLPY_FLASHSIZE=\"4MB\"\n"), 0o644))
	mb, err = resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(4), mb)

	// An unparseable value is ignored (with a warning), not fatal.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sdkconfig.defaults"),
		[]byte("CONFIG_ESPTOOLPY_FLASHSIZE=\"3MB\"\n"), 0o644))
	mb, err = resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(0), mb, "unparseable sdkconfig value falls through to the chip default")
}

func TestResolveFlashSizeMB_Default(t *testing.T) {
	resetFlashSizeState(t)

	// No source at all: 0 = chip default (4MB, 16MB on P4), with a warning.
	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	mb, err := resolveFlashSizeMB()
	require.NoError(t, err)
	assert.Equal(t, uint32(0), mb)
}

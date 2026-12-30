package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the --verify-images pre-flash validation wiring
// (wiki/validate-image-checksum-before-flash.md). The test image is
// hand-crafted byte-by-byte — no fixtures, no hardware, no network.

// buildTestESPImage returns a minimal valid ESP-IDF-format image:
// 24-byte header (1 segment) + one 4-byte segment + padding so the checksum
// byte lands at offset 47 (≡ 15 mod 16) + the checksum byte.
//
//	checksum = 0xEF ^ 0x01 ^ 0x02 ^ 0x03 ^ 0x04 = 0xEB
func buildTestESPImage(t *testing.T) []byte {
	t.Helper()
	img := make([]byte, 48)
	img[0] = 0xE9 // magic
	img[1] = 1    // segment count
	// Segment header at 24: addr=0x40370000, len=4.
	img[24] = 0x00
	img[25] = 0x00
	img[26] = 0x37
	img[27] = 0x40
	img[28] = 0x04
	img[29] = 0x00
	img[30] = 0x00
	img[31] = 0x00
	// Segment data at 32.
	img[32] = 0x01
	img[33] = 0x02
	img[34] = 0x03
	img[35] = 0x04
	// Checksum byte at 47.
	img[47] = 0xEB
	return img
}

func resetVerifyMode(t *testing.T, mode string) {
	t.Helper()
	saved := verifyImagesOpts.mode
	verifyImagesOpts.mode = mode
	t.Cleanup(func() { verifyImagesOpts.mode = saved })
}

func TestVerifyFlashImageData_Modes(t *testing.T) {
	valid := buildTestESPImage(t)

	// A corrupt copy: flip one byte of segment data so the stored checksum
	// (0xEB) disagrees with the computed one (0x14).
	corrupt := make([]byte, len(valid))
	copy(corrupt, valid)
	corrupt[32] ^= 0xFF

	t.Run("error mode rejects corrupt images", func(t *testing.T) {
		resetVerifyMode(t, "error")
		require.NoError(t, verifyFlashImageData(valid, "good.bin", 0x10000))
		err := verifyFlashImageData(corrupt, "bad.bin", 0x0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "bad.bin")
		assert.Contains(t, err.Error(), "checksum invalid")
		assert.Contains(t, err.Error(), "artifact is corrupt")
		assert.Contains(t, err.Error(), "--verify-images=warn")
	})

	t.Run("default mode is error", func(t *testing.T) {
		resetVerifyMode(t, "")
		err := verifyFlashImageData(corrupt, "bad.bin", 0x0)
		require.Error(t, err)
	})

	t.Run("warn mode flashes anyway", func(t *testing.T) {
		resetVerifyMode(t, "warn")
		require.NoError(t, verifyFlashImageData(valid, "good.bin", 0x0))
		require.NoError(t, verifyFlashImageData(corrupt, "bad.bin", 0x0),
			"warn mode must not fail the flash")
	})

	t.Run("off mode skips validation", func(t *testing.T) {
		resetVerifyMode(t, "off")
		require.NoError(t, verifyFlashImageData(corrupt, "bad.bin", 0x0))
	})

	t.Run("invalid mode value is a usage error", func(t *testing.T) {
		resetVerifyMode(t, "bogus")
		err := verifyFlashImageData(valid, "good.bin", 0x0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --verify-images value")
	})

	t.Run("non-ESP inputs are skipped", func(t *testing.T) {
		resetVerifyMode(t, "error")
		// Partition-table-like data and ELFs carry no checksum.
		require.NoError(t, verifyFlashImageData([]byte{0x50, 0xAA, 0x01, 0x02}, "partitions.bin", 0x8000))
		require.NoError(t, verifyFlashImageData([]byte{0x7F, 'E', 'L', 'F'}, "firmware.elf", 0x10000))
	})
}

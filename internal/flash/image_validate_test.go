package flash

import (
	"os"
	"strings"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash/espfmt"
	"github.com/georgik/espbrew-go/internal/flash/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the pre-flash image validation requested in
// wiki/validate-image-checksum-before-flash.md: a corrupt ESP-IDF-format
// artifact must be rejected before upload instead of flashing
// "successfully" and boot-looping the target.
//
// They are machine-independent: the conversions run offline with synthetic
// ELFs and a synthetic P4 bootloader — no fixtures, no network.

// validateTestImages converts a synthetic P4 ELF and returns the bootloader
// and app parts of the produced image.
func validateTestImages(t *testing.T) (bootloader, app []byte) {
	t.Helper()
	installSyntheticP4Bootloader(t)
	elf, err := testutil.SyntheticELF{
		Entry:   0x40000100,
		Machine: 243, // RISC-V
		Sections: []testutil.SyntheticSection{
			{Name: ".text", Addr: 0x40000100, Data: []byte{0x6f, 0x00, 0x00, 0x00, 0x13, 0x00, 0x00, 0x00}, Type: 1, Flags: 0x2},
		},
	}.Build()
	require.NoError(t, err)

	img, err := ConvertELFToESPImage(elf, chips.ChipESP32P4, 0, 0)
	require.NoError(t, err)
	parts, err := ParseMultiPartImage(img)
	require.NoError(t, err)
	for _, p := range parts {
		switch p.Offset {
		case 0x2000:
			bootloader = p.Data
		case 0x10000:
			app = p.Data
		}
	}
	require.NotEmpty(t, bootloader)
	require.NotEmpty(t, app)
	return bootloader, app
}

// TestValidateFlashImage_AcceptsValidImages: images produced by espbrew's own
// builder (which guards the converters) all pass validation.
func TestValidateFlashImage_AcceptsValidImages(t *testing.T) {
	bootloader, app := validateTestImages(t)

	assert.NoError(t, ValidateFlashImage(bootloader), "builder-produced bootloader")
	assert.NoError(t, ValidateFlashImage(app), "builder-produced app")

	// TinyGo images use the same header/checksum format.
	tinygoELF, err := testutil.SyntheticELF{
		Entry:   0x4038115c,
		Machine: 243,
		Sections: []testutil.SyntheticSection{
			{Name: ".iram", Addr: 0x40381144, Data: make([]byte, 0x10), Type: 1, Flags: 0x2},
			{Name: ".text", Addr: 0x420000a0, Data: make([]byte, 0x20), Type: 1, Flags: 0x2},
		},
	}.Build()
	require.NoError(t, err)
	tgImg, err := ConvertELFToTinyGoImage(tinygoELF, chips.ChipESP32C3)
	require.NoError(t, err)
	assert.NoError(t, ValidateFlashImage(tgImg), "TinyGo image")
}

// TestValidateFlashImage_RejectsCorruptChecksum covers the failure class that
// motivated the guard: a single flipped byte in segment data makes the stored
// checksum disagree with the computed one; the error must name both values.
func TestValidateFlashImage_RejectsCorruptChecksum(t *testing.T) {
	_, app := validateTestImages(t)

	corrupt := make([]byte, len(app))
	copy(corrupt, app)
	// Flip a byte inside the first segment's data (header is 24 bytes, the
	// first segment header is 8 bytes, so data starts at 32).
	corrupt[40] ^= 0xFF

	err := ValidateFlashImage(corrupt)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "checksum invalid")
	assert.Contains(t, err.Error(), "stored 0x")
	assert.Contains(t, err.Error(), "computed 0x")
}

// TestValidateFlashImage_RejectsTruncated: an image cut short of its checksum
// (or of a segment's data) is rejected instead of flashing partially.
func TestValidateFlashImage_RejectsTruncated(t *testing.T) {
	_, app := validateTestImages(t)

	// Cut inside the first segment's data (the first segment's data starts at
	// offset 32 and runs well past 100 bytes).
	truncated := app[:100]
	err := ValidateFlashImage(truncated)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "truncated")

	// Cut exactly at the checksum byte (image data intact, checksum missing).
	noChecksum := app[:len(app)-33] // 33 = checksum byte + appended SHA256
	err = ValidateFlashImage(noChecksum)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "truncated")
}

// TestValidateFlashImage_SkipsNonESPImages: partition tables, raw data and
// ELFs carry no checksum; validation must skip them, not reject them.
func TestValidateFlashImage_SkipsNonESPImages(t *testing.T) {
	// Partition-table-like data: starts with a 0x50AA partition magic, not
	// 0xE9.
	partitionTable := []byte{0x50, 0xAA, 0x01, 0x02}
	assert.NoError(t, ValidateFlashImage(partitionTable))

	// ELF magic.
	assert.NoError(t, ValidateFlashImage([]byte{0x7F, 'E', 'L', 'F'}))

	// Empty and tiny inputs.
	assert.NoError(t, ValidateFlashImage(nil))
	assert.NoError(t, ValidateFlashImage([]byte{0xE9}))
}

// TestValidateFlashImage_P4BootloaderGroundTruth confirms the checksum
// algorithm against real-world images other than espbrew's own output: both
// revision variants of the downloaded ESP32-P4 bootloader must validate.
// (This class of check also caught the .gitattributes line-ending corruption
// of the previously embedded binaries — see wiki/handover.md.)
//
// It needs network access (the bootloaders are downloaded from espflash on
// first use), so it is opt-in:
//
//	ESPBREW_P4_BOOTLOADER_GROUNDTRUTH=1 go test ./internal/flash -run GroundTruth
func TestValidateFlashImage_P4BootloaderGroundTruth(t *testing.T) {
	if os.Getenv("ESPBREW_P4_BOOTLOADER_GROUNDTRUTH") == "" {
		t.Skip("set ESPBREW_P4_BOOTLOADER_GROUNDTRUTH=1 to run the P4 bootloader ground-truth test (downloads from espflash)")
	}
	for _, rev := range []int{0, 301} {
		bl, err := espfmt.GetBootloader(espfmt.ChipESP32P4, espfmt.Xtal40MHz, rev)
		require.NoError(t, err, "revision %d", rev)
		assert.NoError(t, ValidateFlashImage(bl), "downloaded P4 bootloader rev %d", rev)
	}
}

// TestValidateFlashImage_RejectsZeroSegments: a header declaring no segments
// is malformed (every real image has at least one).
func TestValidateFlashImage_RejectsZeroSegments(t *testing.T) {
	data := make([]byte, 64)
	data[0] = 0xE9
	data[1] = 0 // segment count
	err := ValidateFlashImage(data)
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "0 segments"))
}

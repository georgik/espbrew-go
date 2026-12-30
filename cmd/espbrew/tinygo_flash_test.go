package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash/testutil"
	"github.com/georgik/espbrew-go/internal/project"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TinyGo flash-path wiring tests. The ELFs and images below are synthetic
// (testutil.SyntheticELF / hand-built 0xE9 headers) so no binary fixtures
// live in version control. Byte-exact conversion correctness is covered by
// internal/flash's synthetic-layout tests and its opt-in ground-truth test
// (ESPBREW_TINYGO_GROUNDTRUTH=1); here we only assert the flash-path wiring:
// offsets, conversion flags, chip inference and multi-image layout.

const (
	shtProgbits = 1
	shfAlloc    = 0x2
)

func writeSyntheticELF(t *testing.T, dir, name string, machine uint16, iramAddr uint32) string {
	t.Helper()
	// The S3 conversion path requires both an IROM and a DROM segment, and
	// places IROM page-aligned right after the RAM portion: the .text low 16
	// address bits must equal ramImageSize's low 16 bits, and .rodata must
	// follow .text without excessive padding. ramImageSize for one RAM
	// segment of S bytes is 24 + 8 + S, 16-byte aligned, plus the 32-byte
	// SHA256; S = 0x50 gives exactly 0xa0, matching .text @ 0x420000a0.
	// .rodata @ 0x3c0000e0 lands right after .text (0xa0 + 0x40 = 0xe0).
	// The S3 path also patches the _irom_flash_addr/_drom_flash_addr symbols,
	// so the ELF carries a symbol table with both symbols in the RAM segment.
	iramSize := uint32(0x50)
	data, err := testutil.SyntheticELF{
		Entry:   iramAddr + iramSize,
		Machine: machine,
		Sections: []testutil.SyntheticSection{
			{Name: ".iram", Addr: iramAddr, Data: make([]byte, iramSize), Type: shtProgbits, Flags: shfAlloc},
			{Name: ".text", Addr: 0x420000a0, Data: make([]byte, 0x40), Type: shtProgbits, Flags: shfAlloc},
			{Name: ".rodata", Addr: 0x3c0000e0, Data: make([]byte, 0x20), Type: shtProgbits, Flags: shfAlloc},
			{Name: ".strtab", Type: 3},
		},
		Symbols: []testutil.SyntheticSymbol{
			{Name: "_irom_flash_addr", Value: iramAddr + 0x10, Info: 0x11},
			{Name: "_drom_flash_addr", Value: iramAddr + 0x20, Info: 0x11},
		},
	}.Build()
	require.NoError(t, err)
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, 0644))
	return p
}

func writeTinyGoBin(t *testing.T, dir, name string, chipID uint16) string {
	t.Helper()
	data := make([]byte, 24)
	data[0] = 0xE9
	data[2] = 2 // spi_mode DIO
	binaryPutUint16(data[12:14], chipID)
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, data, 0644))
	return p
}

func binaryPutUint16(b []byte, v uint16) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
}

// resetTinyGoGlobals restores the project-detection globals to a known state
// for the duration of a test.
func resetTinyGoGlobals(t *testing.T) {
	t.Helper()
	savedType, savedChip := detectedProjectType, detectedChip
	savedApp, savedBootloader, savedPartitions, savedData := flashOpts.app, flashOpts.bootloader, flashOpts.partitions, flashOpts.data
	savedChipFlag := flashOpts.chip
	t.Cleanup(func() {
		detectedProjectType, detectedChip = savedType, savedChip
		flashOpts.app, flashOpts.bootloader, flashOpts.partitions, flashOpts.data = savedApp, savedBootloader, savedPartitions, savedData
		flashOpts.chip = savedChipFlag
	})
	detectedProjectType = project.ProjectTypeNone
	detectedChip = 0
	flashOpts.app = ""
	flashOpts.bootloader = ""
	flashOpts.partitions = ""
	flashOpts.data = ""
	flashOpts.chip = "auto"
}

func TestResolveFlashImage_TinyGoELF(t *testing.T) {
	resetTinyGoGlobals(t)
	detectedProjectType = project.ProjectTypeTinyGo
	detectedChip = chips.ChipESP32C3

	p := writeSyntheticELF(t, t.TempDir(), "app.elf", 243, 0x40381144)
	payload, err := resolveFlashImage(p)
	require.NoError(t, err)
	assert.True(t, payload.converted, "TinyGo ELF is converted to an image")
	assert.Equal(t, 0, payload.offset, "TinyGo image flashes at 0x0")
	assert.NotEmpty(t, payload.data)

	// The converted payload is a valid TinyGo image for the C3.
	require.GreaterOrEqual(t, len(payload.data), 24)
	assert.Equal(t, byte(0xE9), payload.data[0])
	assert.Equal(t, uint16(5), uint16(payload.data[12])|uint16(payload.data[13])<<8, "C3 chip_id stamped")
}

func TestResolveFlashImage_TinyGoELFChipInferred(t *testing.T) {
	resetTinyGoGlobals(t)
	detectedProjectType = project.ProjectTypeTinyGo
	detectedChip = 0 // no --chip, no project chip detection

	// Xtensa ELF with an S3 IRAM section: the chip must be inferred as S3.
	p := writeSyntheticELF(t, t.TempDir(), "app.elf", 94, 0x4037c000)
	payload, err := resolveFlashImage(p)
	require.NoError(t, err)
	assert.True(t, payload.converted)
	assert.Equal(t, 0, payload.offset)
	assert.Equal(t, uint16(9), uint16(payload.data[12])|uint16(payload.data[13])<<8, "S3 chip_id stamped")
}

func TestResolveFlashImage_TinyGoBinPassthrough(t *testing.T) {
	resetTinyGoGlobals(t)
	detectedProjectType = project.ProjectTypeTinyGo

	p := writeTinyGoBin(t, t.TempDir(), "app.bin", 5)
	payload, err := resolveFlashImage(p)
	require.NoError(t, err)
	assert.False(t, payload.converted, "a .bin is already the exact image")
	assert.Equal(t, 0, payload.offset)
	assert.Equal(t, byte(0xE9), payload.data[0])
}

func TestResolveFlashImage_TinyGoNoChip(t *testing.T) {
	resetTinyGoGlobals(t)
	detectedProjectType = project.ProjectTypeTinyGo
	detectedChip = 0
	flashOpts.chip = "auto"

	// A bare ELF header with an unknown machine type: the chip cannot be
	// inferred, so the conversion must fail loudly rather than flash a
	// wrong-format image.
	data := make([]byte, 64)
	copy(data, []byte{0x7F, 'E', 'L', 'F'})
	data[4] = 1
	data[5] = 1
	p := filepath.Join(t.TempDir(), "bare.elf")
	require.NoError(t, os.WriteFile(p, data, 0644))

	_, err := resolveFlashImage(p)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "chip")
}

func TestBuildMultiImageImages_TinyGoAppAtZero(t *testing.T) {
	resetTinyGoGlobals(t)
	detectedProjectType = project.ProjectTypeTinyGo
	flashOpts.app = "build/app.bin"
	flashOpts.chip = "auto"

	images := buildMultiImageImages(nil, nil)
	require.Len(t, images, 1)
	assert.Equal(t, "app", images[0].name)
	assert.Equal(t, 0, images[0].offset, "TinyGo app is the complete image for 0x0")
}

func TestBuildMultiImageImages_NonTinyGoAppAtPreset(t *testing.T) {
	resetTinyGoGlobals(t)
	detectedProjectType = project.ProjectTypeESPIDF
	flashOpts.app = "build/firmware.bin"
	flashOpts.chip = "auto"

	images := buildMultiImageImages(nil, nil)
	require.Len(t, images, 1)
	assert.NotZero(t, images[0].offset, "non-TinyGo apps keep the preset offset")
}

func TestDetectChipFromTinyGoArtifact(t *testing.T) {
	resetTinyGoGlobals(t)
	dir := t.TempDir()

	assert.Equal(t, chips.ChipESP32C3,
		detectChipFromTinyGoArtifact(writeSyntheticELF(t, dir, "c3.elf", 243, 0x40381144)),
		"RISC-V ELF with a C3 IRAM section")
	assert.Equal(t, chips.ChipESP32S3,
		detectChipFromTinyGoArtifact(writeSyntheticELF(t, dir, "s3.elf", 94, 0x4037c000)),
		"Xtensa ELF with an S3 IRAM section")
	assert.Equal(t, chips.ChipESP32C3,
		detectChipFromTinyGoArtifact(writeTinyGoBin(t, dir, "c3.bin", 5)),
		"chip_id from the image header")

	assert.Equal(t, chips.Chip(0), detectChipFromTinyGoArtifact(""), "missing path")
	assert.Equal(t, chips.Chip(0), detectChipFromTinyGoArtifact(filepath.Join(dir, "nope.elf")), "missing file")
}

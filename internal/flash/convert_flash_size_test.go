package flash

import (
	"encoding/binary"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests cover the flash-size fix for the "partition 2 invalid ...
// exceeds flash chip size" boot abort on sub-4MB targets (wiki/
// rust-cluster-flash-size.md): the converters take an explicit flash size and
// generate the partition table FROM it, so the table can never exceed the
// declared flash.
//
// They use the ESP32-P4 with a synthetic bootloader installed via the custom
// path (installSyntheticP4Bootloader) — the conversion runs fully offline,
// with no fixtures and no network.

// p4SyntheticELF builds a minimal RISC-V ELF with one flash-mapped section,
// enough for the converters to produce a partition table + app image.
func p4SyntheticELF(t *testing.T) []byte {
	t.Helper()
	return buildSyntheticELF(t, testutil.SyntheticELF{
		Entry:   0x40000100,
		Machine: 243, // RISC-V
		Sections: []testutil.SyntheticSection{
			{
				Name:  ".text",
				Addr:  0x40000100,
				Data:  []byte{0x6f, 0x00, 0x00, 0x00}, // a NOP-ish RISC-V instruction
				Type:  shtProgbits,
				Flags: shfAlloc,
			},
		},
	})
}

// parsePartitionTable walks a partition-table image and returns its entries,
// stopping at the first entry that is not a valid 0x50AA-magic entry (the
// table is 0xFF-padded to the sector size).
func parsePartitionTable(t *testing.T, table []byte) []struct {
	pType, subType uint8
	offset, size   uint32
	label          string
} {
	t.Helper()
	const entrySize = 32
	var entries []struct {
		pType, subType uint8
		offset, size   uint32
		label          string
	}
	for off := 0; off+entrySize <= len(table); off += entrySize {
		e := table[off : off+entrySize]
		if binary.LittleEndian.Uint16(e[0:2]) != 0x50AA {
			break
		}
		label := string(e[8:24])
		for i := 0; i < len(label); i++ {
			if label[i] == 0 {
				label = label[:i]
				break
			}
		}
		entries = append(entries, struct {
			pType, subType uint8
			offset, size   uint32
			label          string
		}{
			pType:   e[2],
			subType: e[3],
			offset:  binary.LittleEndian.Uint32(e[4:8]),
			size:    binary.LittleEndian.Uint32(e[8:12]),
			label:   label,
		})
	}
	return entries
}

// TestConvertELF_RejectsInvalidFlashSize: a flash size that the image format
// cannot declare (not 1/2/4/8/16/32/64/128 MB) fails fast with a clear error
// instead of silently producing an image.
func TestConvertELF_RejectsInvalidFlashSize(t *testing.T) {
	installSyntheticP4Bootloader(t)
	elf := p4SyntheticELF(t)

	_, err := ConvertELFToESPImage(elf, chips.ChipESP32P4, 0, 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid flash size")

	_, err = ConvertELFToPartitionAndAppImage(elf, chips.ChipESP32P4, 0, 3)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid flash size")

	_, err = ConvertELFToFlashImage(elf, chips.ChipESP32P4, 0, 0)
	require.NoError(t, err, "0 means chip default and must stay valid")
}

// TestConvertELFToPartitionAndAppImage_FitsDeclaredFlashSize is the regression
// test for the 2MB-flash boot loop: with an explicit 2MB declaration the
// generated partition table must fit entirely inside 2MB (the old hardcoded
// 4MB default produced a factory partition of 0x3f0000 at 0x10000, which
// exceeds a 0x200000 chip and aborts the boot with "partition 2 invalid").
func TestConvertELFToPartitionAndAppImage_FitsDeclaredFlashSize(t *testing.T) {
	installSyntheticP4Bootloader(t)
	elf := p4SyntheticELF(t)

	blob, err := ConvertELFToPartitionAndAppImage(elf, chips.ChipESP32P4, 0, 2)
	require.NoError(t, err)

	// The blob is contiguous and flashed at 0x8000: partition table at blob
	// offset 0, app at blob offset 0x8000 (0xE9 magic), 0xFF-padded between.
	require.Greater(t, len(blob), 0x8000+4, "blob must cover table + app")
	assert.Equal(t, byte(0xE9), blob[0x8000], "app image magic must sit at blob offset 0x8000")

	const chipSize = 2 * 1024 * 1024
	table := blob[:0x8000]
	entries := parsePartitionTable(t, table)
	require.NotEmpty(t, entries, "partition table has no entries")

	var factorySize uint32
	for _, e := range entries {
		assert.LessOrEqual(t, e.offset+e.size, uint32(chipSize),
			"partition %q (%s) ends at 0x%x, beyond the declared 0x%x flash",
			e.label, e.label, e.offset+e.size, chipSize)
		if e.pType == 0x00 { // app
			factorySize = e.size
		}
	}
	// espflash formula: factory app = flash_size - 0x10000 (capped at 16MB).
	assert.Equal(t, uint32(chipSize-0x10000), factorySize,
		"factory partition must be sized to the declared flash")
}

// TestConvertELFToESPImage_BootloaderDeclaresFlashSize verifies that the
// bootloader header's spi_size field — the value the ROM uses to seed
// g_rom_flashchip.chip_size, and thus the one partition-table verification
// checks against — matches the explicit flash size.
func TestConvertELFToESPImage_BootloaderDeclaresFlashSize(t *testing.T) {
	installSyntheticP4Bootloader(t)
	elf := p4SyntheticELF(t)

	img, err := ConvertELFToESPImage(elf, chips.ChipESP32P4, 0, 2)
	require.NoError(t, err)

	parts, err := ParseMultiPartImage(img)
	require.NoError(t, err)

	var bootloader []byte
	for _, p := range parts {
		if p.Offset == 0x2000 { // P4 bootloader offset
			bootloader = p.Data
		}
	}
	require.NotEmpty(t, bootloader, "image must contain the P4 bootloader at 0x2000")
	require.GreaterOrEqual(t, len(bootloader), 24)

	// Header byte 3: flash_config = spi_size nibble << 4 | freq nibble.
	sizeIdx := bootloader[3] >> 4
	assert.Equal(t, uint8(0x01), sizeIdx, "bootloader spi_size must declare 2MB (index 1)")
}

package flash

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TinyGo flash-path tests.
//
// The synthetic ELFs below are built in code (testutil.SyntheticELF) so no
// binary fixtures live in version control. The byte-layout tests assert the
// image structure computed by hand from the TinyGo format
// (tinygo-org/tinygo builder/esp.go); the ground-truth test at the bottom
// regenerates real TinyGo output on demand and byte-compares it.

const (
	shtProgbits = 1
	shfAlloc    = 0x2
)

func buildSyntheticELF(t *testing.T, e testutil.SyntheticELF) []byte {
	t.Helper()
	data, err := e.Build()
	require.NoError(t, err)
	return data
}

// tinyGoImageHeader decodes the 24-byte TinyGo ESP boot image header.
type tinyGoImageHeader struct {
	magic        uint8
	segmentCount uint8
	spiMode      uint8
	spiSpeedSize uint8
	entry        uint32
	wpPin        uint8
	chipID       uint16
	minChipRev   uint8
	hashAppended bool
}

func parseTinyGoHeader(t *testing.T, img []byte) tinyGoImageHeader {
	t.Helper()
	require.GreaterOrEqual(t, len(img), 24)
	return tinyGoImageHeader{
		magic:        img[0],
		segmentCount: img[1],
		spiMode:      img[2],
		spiSpeedSize: img[3],
		entry:        binary.LittleEndian.Uint32(img[4:8]),
		wpPin:        img[8],
		chipID:       binary.LittleEndian.Uint16(img[12:14]),
		minChipRev:   img[14],
		hashAppended: img[23] != 0,
	}
}

// ramSegmentLayout walks the inline RAM segments of an image and returns
// their addresses, lengths and the offset just past the last segment.
func ramSegmentLayout(img []byte) (addrs, lengths []uint32, end int) {
	off := 24
	count := int(img[1])
	for i := 0; i < count; i++ {
		addrs = append(addrs, binary.LittleEndian.Uint32(img[off:off+4]))
		lengths = append(lengths, binary.LittleEndian.Uint32(img[off+4:off+8]))
		off += 8 + int(lengths[i])
	}
	return addrs, lengths, off
}

// TestConvertELFToTinyGoImage_C3ByteLayout exercises the C3 1:1 flash
// placement path against a hand-computed expected image.
//
// Synthetic sections:
//
//	.iram   @ 0x40381144, len 0x5c  (RAM; C3 IRAM window 0x40380000+)
//	.text   @ 0x420000a0, len 0x40  (IROM; 1:1 at image offset 0xa0)
//	.rodata @ 0x3c0013f0, len 0x20  (DROM; 1:1 at image offset 0x13f0)
//
// Expected image layout:
//
//	0x00  header (24)
//	0x18  segment header (8) + 0x5c data          -> 0x7c
//	0x7c  pad 3 zeros                             -> 0x7f
//	0x7f  XOR checksum byte                       -> 0x80
//	0x80  SHA256 (32)                             -> 0xa0
//	0xa0  .text (0x40)                            -> 0xe0
//	0xe0  zero pad                                -> 0x13f0
//	0x13f0 .rodata (0x20)                         -> 0x1410
func TestConvertELFToTinyGoImage_C3ByteLayout(t *testing.T) {
	iram := make([]byte, 0x5c)
	for i := range iram {
		iram[i] = byte(i * 7) // non-zero data so the checksum is meaningful
	}
	text := make([]byte, 0x40)
	for i := range text {
		text[i] = byte(0xC0 + i)
	}
	rodata := make([]byte, 0x20)
	for i := range rodata {
		rodata[i] = byte(0x30 + i)
	}

	elfData := buildSyntheticELF(t, testutil.SyntheticELF{
		Entry:   0x4038115c,
		Machine: 243, // RISC-V
		Sections: []testutil.SyntheticSection{
			{Name: ".iram", Addr: 0x40381144, Data: iram, Type: shtProgbits, Flags: shfAlloc},
			{Name: ".text", Addr: 0x420000a0, Data: text, Type: shtProgbits, Flags: shfAlloc},
			{Name: ".rodata", Addr: 0x3c0013f0, Data: rodata, Type: shtProgbits, Flags: shfAlloc},
		},
	})

	img, err := ConvertELFToTinyGoImage(elfData, chips.ChipESP32C3)
	require.NoError(t, err)

	// --- Header ---
	h := parseTinyGoHeader(t, img)
	assert.Equal(t, byte(0xE9), h.magic)
	assert.Equal(t, uint8(1), h.segmentCount, "one RAM segment")
	assert.Equal(t, byte(2), h.spiMode, "DIO")
	assert.Equal(t, byte(0x1f), h.spiSpeedSize, "C3 spi_speed_size")
	assert.Equal(t, uint32(0x4038115c), h.entry)
	assert.Equal(t, byte(0xEE), h.wpPin)
	assert.Equal(t, uint16(5), h.chipID, "C3 chip_id")
	assert.True(t, h.hashAppended)

	// --- RAM segment ---
	addrs, lengths, segEnd := ramSegmentLayout(img)
	require.Len(t, addrs, 1)
	assert.Equal(t, uint32(0x40381144), addrs[0])
	assert.Equal(t, uint32(0x5c), lengths[0])
	assert.Equal(t, 0x7c, segEnd)
	assert.Equal(t, iram, img[0x20:0x20+0x5c], "RAM segment data inline")

	// --- Footer: pad to 0x7f, checksum, SHA256 ---
	padLen := 15 - segEnd%16
	assert.Equal(t, 3, padLen)
	checksumPos := segEnd + padLen
	assert.Equal(t, 0x7f, checksumPos)
	assert.Equal(t, []byte{0, 0, 0}, img[segEnd:checksumPos], "footer padding")

	wantChecksum := byte(0xEF)
	for _, b := range iram {
		wantChecksum ^= b
	}
	assert.Equal(t, wantChecksum, img[checksumPos], "XOR checksum")

	hashStart := checksumPos + 1
	assert.Equal(t, 0x80, hashStart)
	hash := sha256.Sum256(img[:hashStart])
	assert.Equal(t, hash[:], img[hashStart:hashStart+32], "SHA256 over everything before it")
	assert.Equal(t, 0xa0, hashStart+32, "flash placement starts right after the hash")

	// --- C3 1:1 flash placement ---
	assert.Equal(t, text, img[0xa0:0xa0+0x40], ".text at addr&0x7FFFFF = 0xa0")
	assert.Equal(t, rodata, img[0x13f0:0x13f0+0x20], ".rodata at addr&0x7FFFFF = 0x13f0")
	assert.Len(t, img, 0x1410, "image ends after the last flash segment")
}

// TestConvertELFToTinyGoImage_S3SymbolPatching exercises the ESP32-S3
// page-aligned placement and the _irom_flash_addr/_drom_flash_addr patching.
//
// Synthetic sections:
//
//	.iram0  @ 0x40380000, len 0x10000  (RAM; holds the two symbol slots)
//	.text   @ 0x42000050, len 0x40     (IROM; low16 0x50 == ramImageSize&0xFFFF)
//	.rodata @ 0x3c000090, len 0x20     (DROM; low16 0x90 == iromEnd&0xFFFF)
//
// ramImageSize = 24 + 8 + 0x10000 = 0x10020 -> +16 (16-align) -> 0x10030 -> +32 = 0x10050.
// iromOffset = (0x10050 &^ 0xFFFF) + 0x50 = 0x10050 == ramImageSize (no padding error).
// iromEnd = 0x10090; dromOffset = (0x10090 &^ 0xFFFF) + 0x90 = 0x10090 (padding 0).
// Patched symbol values: 0x10050 &^ 0xFFFF = 0x10000 and 0x10090 &^ 0xFFFF = 0x10000.
//
// Expected image layout:
//
//	0x00000  header (24) + segment header (8) + 0x10000 data -> 0x10020
//	0x10020  pad 15 zeros                                    -> 0x1002f
//	0x1002f  checksum byte                                   -> 0x10030
//	0x10030  SHA256 (32)                                     -> 0x10050
//	0x10050  .text (0x40)                                    -> 0x10090
//	0x10090  .rodata (0x20)                                  -> 0x100b0
func TestConvertELFToTinyGoImage_S3SymbolPatching(t *testing.T) {
	const ramSize = 0x10000
	iram := make([]byte, ramSize)
	// Symbol slots inside the RAM segment, initialised to 0xFFFFFFFF so the
	// patch is observable.
	binary.LittleEndian.PutUint32(iram[0x10:], 0xFFFFFFFF) // _irom_flash_addr @ 0x40380010
	binary.LittleEndian.PutUint32(iram[0x20:], 0xFFFFFFFF) // _drom_flash_addr @ 0x40380020

	text := make([]byte, 0x40)
	rodata := make([]byte, 0x20)

	elfData := buildSyntheticELF(t, testutil.SyntheticELF{
		Entry:   0x40380100,
		Machine: 94, // Xtensa
		Sections: []testutil.SyntheticSection{
			{Name: ".iram0", Addr: 0x40380000, Data: iram, Type: shtProgbits, Flags: shfAlloc},
			{Name: ".text", Addr: 0x42000050, Data: text, Type: shtProgbits, Flags: shfAlloc},
			{Name: ".rodata", Addr: 0x3c000090, Data: rodata, Type: shtProgbits, Flags: shfAlloc},
			{Name: ".strtab", Type: 3},
		},
		Symbols: []testutil.SyntheticSymbol{
			{Name: "_irom_flash_addr", Value: 0x40380010, Info: 0x11},
			{Name: "_drom_flash_addr", Value: 0x40380020, Info: 0x11},
		},
	})
	// (The .symtab section is added automatically by the builder; the
	// caller supplies the .strtab it links to.)

	img, err := ConvertELFToTinyGoImage(elfData, chips.ChipESP32S3)
	require.NoError(t, err)

	h := parseTinyGoHeader(t, img)
	assert.Equal(t, uint8(1), h.segmentCount)
	assert.Equal(t, uint16(9), h.chipID, "S3 chip_id")

	// Symbol slots patched with page-aligned flash offsets.
	assert.Equal(t, uint32(0x10000), binary.LittleEndian.Uint32(img[0x20+0x10:0x20+0x14]),
		"_irom_flash_addr patched to the page-aligned IROM offset")
	assert.Equal(t, uint32(0x10000), binary.LittleEndian.Uint32(img[0x20+0x20:0x20+0x24]),
		"_drom_flash_addr patched to the page-aligned DROM offset")

	// Footer + hash at the computed positions.
	_, _, segEnd := ramSegmentLayout(img)
	assert.Equal(t, 0x10020, segEnd)
	checksumPos := segEnd + (15 - segEnd%16)
	assert.Equal(t, 0x1002f, checksumPos)
	hashStart := checksumPos + 1
	assert.Equal(t, 0x10030, hashStart)
	hash := sha256.Sum256(img[:hashStart])
	assert.Equal(t, hash[:], img[hashStart:hashStart+32])

	// S3 placement: IROM at 0x10050, DROM right after at 0x10090.
	assert.Equal(t, 0x10050, hashStart+32)
	assert.Equal(t, text, img[0x10050:0x10090], ".text at the page-aligned IROM offset")
	assert.Equal(t, rodata, img[0x10090:0x100b0], ".rodata right after IROM")
	assert.Len(t, img, 0x100b0)
}

func TestConvertELFToTinyGoImage_C6Placement(t *testing.T) {
	iram := make([]byte, 0x40)
	text := make([]byte, 0x20)
	elfData := buildSyntheticELF(t, testutil.SyntheticELF{
		Entry:   0x40380040,
		Machine: 243,
		Sections: []testutil.SyntheticSection{
			{Name: ".iram", Addr: 0x40800000, Data: iram, Type: shtProgbits, Flags: shfAlloc},
			{Name: ".text", Addr: 0x42000100, Data: text, Type: shtProgbits, Flags: shfAlloc},
		},
	})
	img, err := ConvertELFToTinyGoImage(elfData, chips.ChipESP32C6)
	require.NoError(t, err)

	h := parseTinyGoHeader(t, img)
	assert.Equal(t, uint16(0xd), h.chipID, "C6 chip_id")
	assert.Equal(t, byte(0x10), h.spiSpeedSize, "C6 spi_speed_size")
	// C6/H2: offset = addr - 0x42000000 = 0x100.
	// RAM portion: 24 + 8 + 0x40 = 0x60 -> pad 15 -> 0x6f -> checksum 0x6f
	// -> 0x70 -> SHA256 -> 0x90. Zero-pad to 0x100, then .text.
	_, _, segEnd := ramSegmentLayout(img)
	assert.Equal(t, 0x60, segEnd)
	hashEnd := segEnd + (15 - segEnd%16) + 1 + 32
	assert.Equal(t, 0x90, hashEnd, "hash ends at 0x90")
	assert.Equal(t, text, img[0x100:0x120])
	assert.Len(t, img, 0x120)
}

func TestConvertELFToTinyGoImage_Structure(t *testing.T) {
	elfData := buildSyntheticELF(t, testutil.SyntheticELF{
		Entry:   0x4038115c,
		Machine: 243,
		Sections: []testutil.SyntheticSection{
			{Name: ".iram", Addr: 0x40381144, Data: make([]byte, 0x5c), Type: shtProgbits, Flags: shfAlloc},
			{Name: ".text", Addr: 0x420000a0, Data: make([]byte, 0x40), Type: shtProgbits, Flags: shfAlloc},
		},
	})
	img, err := ConvertELFToTinyGoImage(elfData, chips.ChipESP32C3)
	require.NoError(t, err)

	h := parseTinyGoHeader(t, img)
	assert.Equal(t, byte(0xE9), h.magic)
	assert.Greater(t, h.segmentCount, uint8(0))
	assert.Equal(t, byte(2), h.spiMode)
	assert.NotZero(t, h.entry)
	assert.Equal(t, byte(0xEE), h.wpPin)

	// All inline segments are RAM (outside the C3 flash windows).
	addrs, _, _ := ramSegmentLayout(img)
	for _, addr := range addrs {
		assert.False(t, (addr >= 0x3C000000 && addr < 0x3C800000) ||
			(addr >= 0x42000000 && addr < 0x42800000),
			"segment %#x classified as RAM", addr)
	}

	// Footer alignment invariant: RAM portion (through the checksum byte) is
	// a multiple of 16 bytes.
	_, _, segEnd := ramSegmentLayout(img)
	checksumPos := segEnd + 15 - segEnd%16
	assert.Equal(t, 0, (checksumPos+1)%16)

	// SHA256 position.
	hashStart := checksumPos + 1
	hash := sha256.Sum256(img[:hashStart])
	assert.Equal(t, hash[:], img[hashStart:hashStart+32])
}

func TestDetectTinyGoChip(t *testing.T) {
	cases := []struct {
		name    string
		machine uint16
		addr    uint32
		want    chips.Chip
	}{
		{"c3", 243, 0x40381144, chips.ChipESP32C3},
		{"s3-iram", 94, 0x4037c000, chips.ChipESP32S3},
		{"s3-drom", 94, 0x3c000020, chips.ChipESP32S3},
		{"esp32", 94, 0x40080000, chips.ChipESP32},
		{"c6-h2", 243, 0x40800000, chips.ChipESP32C6},
		{"p4", 243, 0x4ff40000, chips.ChipESP32P4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			elfData := buildSyntheticELF(t, testutil.SyntheticELF{
				Entry:   tc.addr,
				Machine: tc.machine,
				Sections: []testutil.SyntheticSection{
					{Name: ".text", Addr: tc.addr, Data: []byte{1, 2, 3, 4}, Type: shtProgbits, Flags: shfAlloc},
				},
			})
			got, err := DetectTinyGoChip(elfData)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("not-an-elf", func(t *testing.T) {
		_, err := DetectTinyGoChip([]byte("nope"))
		assert.Error(t, err)
	})

	t.Run("unsupported-machine", func(t *testing.T) {
		data := make([]byte, 64)
		copy(data, []byte{0x7F, 'E', 'L', 'F'})
		data[4] = 1 // 32-bit
		data[5] = 1 // little-endian
		binary.LittleEndian.PutUint16(data[18:20], 0)
		_, err := DetectTinyGoChip(data)
		assert.Error(t, err)
	})

	t.Run("riscv-unknown-window", func(t *testing.T) {
		elfData := buildSyntheticELF(t, testutil.SyntheticELF{
			Entry:   0x12345678,
			Machine: 243,
			Sections: []testutil.SyntheticSection{
				{Name: ".text", Addr: 0x12345678, Data: []byte{1}, Type: shtProgbits, Flags: shfAlloc},
			},
		})
		_, err := DetectTinyGoChip(elfData)
		assert.Error(t, err)
	})
}

func TestTinyGoChipFromBin(t *testing.T) {
	makeBin := func(chipID uint16) []byte {
		data := make([]byte, 24)
		data[0] = 0xE9
		binary.LittleEndian.PutUint16(data[12:14], chipID)
		return data
	}
	assert.Equal(t, chips.ChipESP32C3, TinyGoChipFromBin(makeBin(5)))
	assert.Equal(t, chips.ChipESP32S3, TinyGoChipFromBin(makeBin(9)))
	assert.Equal(t, chips.ChipESP32C6, TinyGoChipFromBin(makeBin(0xd)))

	assert.Equal(t, chips.Chip(0), TinyGoChipFromBin([]byte("nope")))
	assert.Equal(t, chips.Chip(0), TinyGoChipFromBin(nil))
	assert.Equal(t, chips.Chip(0), TinyGoChipFromBin(makeBin(0x99)), "unknown chip_id")
}

func TestConvertELFToTinyGoImage_Errors(t *testing.T) {
	synthELF := func() []byte {
		return buildSyntheticELF(t, testutil.SyntheticELF{
			Entry:   0x4038115c,
			Machine: 243,
			Sections: []testutil.SyntheticSection{
				{Name: ".iram", Addr: 0x40381144, Data: make([]byte, 0x5c), Type: shtProgbits, Flags: shfAlloc},
			},
		})
	}

	t.Run("unsupported-chip", func(t *testing.T) {
		_, err := ConvertELFToTinyGoImage(synthELF(), chips.ChipESP32S2)
		assert.Error(t, err)
	})

	t.Run("not-an-elf", func(t *testing.T) {
		_, err := ConvertELFToTinyGoImage([]byte("nope"), chips.ChipESP32C3)
		assert.Error(t, err)
	})

	t.Run("too-short", func(t *testing.T) {
		_, err := ConvertELFToTinyGoImage([]byte{0x7F, 'E', 'L', 'F'}, chips.ChipESP32C3)
		assert.Error(t, err)
	})

	t.Run("s3-missing-irom", func(t *testing.T) {
		elfData := buildSyntheticELF(t, testutil.SyntheticELF{
			Entry:   0x40380100,
			Machine: 94,
			Sections: []testutil.SyntheticSection{
				{Name: ".iram0", Addr: 0x40380000, Data: make([]byte, 0x40), Type: shtProgbits, Flags: shfAlloc},
				{Name: ".rodata", Addr: 0x3c000090, Data: make([]byte, 0x20), Type: shtProgbits, Flags: shfAlloc},
			},
		})
		_, err := ConvertELFToTinyGoImage(elfData, chips.ChipESP32S3)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "IROM")
	})
}

// TestConvertELFToTinyGoImage_GroundTruth regenerates real TinyGo output and
// byte-compares it against ConvertELFToTinyGoImage. It is opt-in because it
// needs the tinygo toolchain:
//
//	ESPBREW_TINYGO_GROUNDTRUTH=1 go test ./internal/flash -run GroundTruth
//
// The build happens in a temp directory; nothing is written to the repo.
func TestConvertELFToTinyGoImage_GroundTruth(t *testing.T) {
	if os.Getenv("ESPBREW_TINYGO_GROUNDTRUTH") == "" {
		t.Skip("set ESPBREW_TINYGO_GROUNDTRUTH=1 to run the TinyGo ground-truth test (needs the tinygo toolchain)")
	}
	tinygo, err := exec.LookPath("tinygo")
	if err != nil {
		t.Skip("tinygo not on PATH")
	}

	cases := []struct {
		name   string
		target string
		chip   chips.Chip
	}{
		{"esp32c3", "esp32c3-generic", chips.ChipESP32C3},
		{"esp32s3", "esp32s3-generic", chips.ChipESP32S3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module groundtruth\n\ngo 1.21\n"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(
				"package main\n\nimport \"machine\"\n\nfunc main() {\n\tled := machine.Pin(2)\n\tled.Configure(machine.PinConfig{Mode: machine.PinOutput})\n\tfor {\n\t\tled.High()\n\t\tfor i := 0; i < 1000000; i++ {\n\t\t}\n\t\tled.Low()\n\t\tfor i := 0; i < 1000000; i++ {\n\t\t}\n\t}\n}\n"), 0644))

			elfPath := filepath.Join(dir, "app.elf")
			build := exec.Command(tinygo, "build", "-no-debug", "-target", tc.target, "-o", elfPath)
			build.Dir = dir
			out, err := build.CombinedOutput()
			require.NoError(t, err, "tinygo build failed: %s", out)

			elfData, err := os.ReadFile(elfPath)
			require.NoError(t, err)

			got, err := ConvertELFToTinyGoImage(elfData, tc.chip)
			require.NoError(t, err)

			binPath := filepath.Join(dir, "app.bin")
			build = exec.Command(tinygo, "build", "-no-debug", "-target", tc.target, "-o", binPath)
			build.Dir = dir
			out, err = build.CombinedOutput()
			require.NoError(t, err, "tinygo build (.bin) failed: %s", out)
			want, err := os.ReadFile(binPath)
			require.NoError(t, err)

			require.Len(t, got, len(want), "image length differs from tinygo output")
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("byte %#x differs: got %#x want %#x", i, got[i], want[i])
				}
			}
		})
	}
}

package espfmt

import (
	"encoding/binary"
	"testing"
)

// TestS31FlashRegionClassification guards the ESP32-S31 flash-window fix.
//
// The S31 maps flash (IROM and DROM) at 0x40000000..0x54000000. Before the
// chipFlashRegion case existed, S31 segments fell into the default
// 0x42000000/0x3C000000 windows and BuildAppImage classified every segment as
// RAM: the app descriptor never bubbled to segment 0 and the address-sorted
// SRAM segment (0x2F000000) landed first, so the IDF bootloader rejected the
// image with "Failed to fetch app description header!" / "Factory app
// partition is not bootable".
func TestS31FlashRegionClassification(t *testing.T) {
	if !isInIROM(ChipESP32S31, 0x40000020) {
		t.Error("0x40000020 must be inside the S31 IROM window")
	}
	if !isInDROM(ChipESP32S31, 0x40000020) {
		t.Error("0x40000020 must be inside the S31 DROM window")
	}
	if isInIROM(ChipESP32S31, 0x2F000000) || isInDROM(ChipESP32S31, 0x2F000000) {
		t.Error("S31 SRAM (0x2F000000) must NOT be classified as flash")
	}
}

// TestS31AppDescriptorIsSegmentZero builds an S31 app image the way the Rust
// ELF conversion does (appdesc+rodata segment, text segment, SRAM segment)
// and asserts the IDF bootloader's requirement: segment 0 must start with the
// app descriptor magic word.
func TestS31AppDescriptorIsSegmentZero(t *testing.T) {
	builder := NewImageBuilder(ChipESP32S31)

	// App descriptor + rodata at 0x40000020 (mirrors .flash.appdesc + .rodata).
	appDesc := make([]byte, 0x100)
	binary.LittleEndian.PutUint32(appDesc[0:4], appDescriptorMagicWord)
	builder.AddSegment(0x40000020, appDesc)

	// Text at 0x4011985C.
	builder.AddSegment(0x4011985C, make([]byte, 0x200))

	// SRAM data at 0x2F000000 — lowest address, so a RAM-first ordering bug
	// would put it in segment 0.
	builder.AddSegment(0x2F000000, make([]byte, 0x100))

	image, err := builder.BuildAppImage()
	if err != nil {
		t.Fatalf("BuildAppImage: %v", err)
	}

	// Walk segments; segment 0 must carry the app descriptor magic.
	segCount := int(image[1])
	if segCount < 1 {
		t.Fatalf("segment count = %d, want >= 1", segCount)
	}
	off := 24
	addr := binary.LittleEndian.Uint32(image[off : off+4])
	size := binary.LittleEndian.Uint32(image[off+4 : off+8])
	if size < 4 {
		t.Fatalf("segment 0 too small: %d", size)
	}
	magic := binary.LittleEndian.Uint32(image[off+8 : off+12])
	if magic != appDescriptorMagicWord {
		t.Errorf("segment 0 (addr %#x) does not start with the app descriptor magic (got %#x); bootloader would reject the image", addr, magic)
	}
	if addr != 0x40000020 {
		t.Errorf("segment 0 addr = %#x, want 0x40000020 (appdesc segment first)", addr)
	}
}

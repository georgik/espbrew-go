package flash

import (
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestFlashRangesS31 guards the ESP32-S31 ELF segment ranges. Without an
// entry, GetROMSegments/GetRAMSegments return nothing and ParseELF fails
// with ErrNoSegments, so a Rust S31 ELF could never be converted to a flash
// image. Values follow esptool's ESP32S31ROM MEMORY_MAP: flash-mapped
// IROM/DROM at 0x40000000..0x54000000, SRAM at 0x2F000000..0x2F080000.
func TestFlashRangesS31(t *testing.T) {
	r, ok := flashRanges[chips.ChipESP32S31]
	if !ok {
		t.Fatal("flashRanges missing ESP32-S31 entry")
	}
	if r.IROMStart != 0x40000000 || r.IROMEnd != 0x54000000 {
		t.Errorf("IROM range = 0x%08X..0x%08X, want 0x40000000..0x54000000", r.IROMStart, r.IROMEnd)
	}
	if r.DROMStart != 0x40000000 || r.DROMEnd != 0x54000000 {
		t.Errorf("DROM range = 0x%08X..0x%08X, want 0x40000000..0x54000000", r.DROMStart, r.DROMEnd)
	}
	if r.IRAMStart != 0x2F000000 || r.IRAMEnd != 0x2F080000 {
		t.Errorf("IRAM range = 0x%08X..0x%08X, want 0x2F000000..0x2F080000", r.IRAMStart, r.IRAMEnd)
	}
}

// TestGetROMSegmentsS31 checks that a section at an S31 flash-mapped address
// is picked up as a ROM segment (the failure mode before the flashRanges
// entry existed: empty segment lists → ErrNoSegments).
func TestGetROMSegmentsS31(t *testing.T) {
	sections := []ELFSection{
		{Name: ".flash.text", Addr: 0x42000000, Data: []byte{1, 2, 3, 4}, Type: 1},
		{Name: ".data", Addr: 0x2F001000, Data: []byte{5, 6}, Type: 1},
	}
	rom := GetROMSegments(sections, chips.ChipESP32S31)
	if len(rom) != 1 || rom[0].Addr != 0x42000000 {
		t.Fatalf("GetROMSegments = %+v, want one segment at 0x42000000", rom)
	}
	ram := GetRAMSegments(sections, chips.ChipESP32S31)
	if len(ram) != 1 || ram[0].Addr != 0x2F001000 {
		t.Fatalf("GetRAMSegments = %+v, want one segment at 0x2F001000", ram)
	}
}

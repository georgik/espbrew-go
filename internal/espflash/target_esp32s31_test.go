package espflash

import "testing"

// TestESP32S31ChipDef verifies the ESP32-S31 definition matches the values
// published by esptool (esptool/targets/esp32s31.py) and espflash (Rust,
// espflash/src/target/mod.rs): chip ID 32 via GET_SECURITY_INFO, SPI register
// base 0x20501000, bootloader at flash offset 0x2000.
func TestESP32S31ChipDef(t *testing.T) {
	def, ok := chipDefs[ChipESP32S31]
	if !ok {
		t.Fatal("chipDefs missing definition for ESP32-S31")
	}
	if def.Name != "ESP32-S31" {
		t.Errorf("Name = %q, want ESP32-S31", def.Name)
	}
	if def.ImageChipID != 32 {
		t.Errorf("ImageChipID = %d, want 32", def.ImageChipID)
	}
	if def.UsesMagicValue {
		t.Error("ESP32-S31 must not use magic-value detection (chip ID only)")
	}
	if def.SPIRegBase != 0x20501000 {
		t.Errorf("SPIRegBase = 0x%08X, want 0x20501000", def.SPIRegBase)
	}
	if def.SPIAddrRegMSB {
		t.Error("SPIAddrRegMSB must be false on ESP32-S31 (esptool override)")
	}
	if def.BootloaderFlashOffset != 0x2000 {
		t.Errorf("BootloaderFlashOffset = 0x%X, want 0x2000", def.BootloaderFlashOffset)
	}
	if !def.ROMHasCompressedFlash || !def.ROMHasChangeBaud || !def.SupportsEncryptedFlash {
		t.Error("ESP32-S31 ROM must support compressed flash, change-baud and encrypted flash")
	}
}

// TestESP32S31ChipIDDetection mirrors the chip-ID matching loop in
// Flasher.detectChip: a GET_SECURITY_INFO response carrying chip ID 32 must
// resolve to the ESP32-S31 definition. Before S31 support was added this fell
// through to the magic-value fallback and failed with
// "failed to detect chip type (magic value: 0x00000000)".
func TestESP32S31ChipIDDetection(t *testing.T) {
	chipID := uint32(32)
	var matched *chipDef
	for _, def := range chipDefs {
		if def.UsesMagicValue {
			continue
		}
		if def.ImageChipID == chipID {
			matched = def
			break
		}
	}
	if matched == nil {
		t.Fatal("no chip definition matches chip ID 32 (ESP32-S31)")
	}
	if matched.ChipType != ChipESP32S31 {
		t.Errorf("chip ID 32 matched %s, want ESP32-S31", matched.Name)
	}
}

// TestESP32S31Stub loads the embedded S31 stub and sanity-checks its load
// addresses: the stub must land in the S31 SRAM window (0x2F000000..0x2F080000
// per esptool's ESP32S31ROM MEMORY_MAP).
func TestESP32S31Stub(t *testing.T) {
	s, ok := stubFor(ChipESP32S31)
	if !ok || s == nil {
		t.Fatal("stubFor(ESP32-S31) returned no stub")
	}
	if len(s.text) == 0 || s.textStart == 0 || s.entry == 0 {
		t.Fatal("S31 stub has empty text/entry")
	}
	const sramStart, sramEnd = uint32(0x2F000000), uint32(0x2F080000)
	if s.textStart < sramStart || s.textStart >= sramEnd {
		t.Errorf("stub text_start 0x%08X outside S31 SRAM window", s.textStart)
	}
	if s.entry < sramStart || s.entry >= sramEnd {
		t.Errorf("stub entry 0x%08X outside S31 SRAM window", s.entry)
	}
}

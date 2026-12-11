package flash

import (
	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash/espfmt"
)

// DataPartitionOffset is the flash offset of the raw `data` partition used by
// the ESP32-S31 for auxiliary data files. Re-exported from espfmt so the flash
// command and the partition-table generator stay in lockstep.
const DataPartitionOffset = espfmt.DataPartitionOffset

// Bootloader flash offsets per chip family (where the bootloader image lives).
// These are the flash offsets where bootloader images are located.
const (
	BootloaderOffsetESP8266 = 0x0
	BootloaderOffsetESP32   = 0x1000
	BootloaderOffsetESP32S2 = 0x1000
	BootloaderOffsetESP32S3 = 0x0
	BootloaderOffsetESP32C2 = 0x0
	BootloaderOffsetESP32C3 = 0x0
	BootloaderOffsetESP32C5 = 0x2000
	BootloaderOffsetESP32C6 = 0x0
	BootloaderOffsetESP32H2 = 0x0
	BootloaderOffsetESP32P4 = 0x2000
	// ESP32-S31: espflash Chip::boot_address() returns 0x2000 (verified
	// against the espflash source + the board's factory image layout).
	BootloaderOffsetESP32S31 = 0x2000
)

// Common preset offsets
const (
	PresetOffsetPartitions = 0x8000
	PresetOffsetApp        = 0x10000
)

// BootloaderOffset returns the bootloader flash offset for a given chip name.
// Returns false if chip name is unknown. The name may be given in any of the
// accepted spellings ("esp32s31", "ESP32-S31", "esp32-s31", …) — it is first
// normalized through chips.ParseChip, which is what the CLI passes.
func BootloaderOffset(chipName string) (uint32, bool) {
	// Normalize first: the CLI passes lowercase forms like "esp32s31", which
	// the legacy uppercase cases below would never match (this silent miss
	// made the S31 bootloader default to offset 0 and brick the boot).
	if chip, ok := chips.ParseChip(chipName); ok {
		return BootloaderOffsetChip(chip)
	}
	// ESP8266 has no chips.Chip variant; keep its legacy offset.
	if chips.NormalizeChipName(chipName) == "esp8266" {
		return BootloaderOffsetESP8266, true
	}
	return 0, false
}

// BootloaderOffsetChip is BootloaderOffset for a parsed chips.Chip value.
// The switch uses the Chip constants directly — Chip.String() returns
// lowercase forms ("esp32s31") that the old uppercase string cases never
// matched.
func BootloaderOffsetChip(chip chips.Chip) (uint32, bool) {
	switch chip {
	case chips.ChipESP32:
		return BootloaderOffsetESP32, true
	case chips.ChipESP32S2:
		return BootloaderOffsetESP32S2, true
	case chips.ChipESP32S3:
		return BootloaderOffsetESP32S3, true
	case chips.ChipESP32C2:
		return BootloaderOffsetESP32C2, true
	case chips.ChipESP32C3:
		return BootloaderOffsetESP32C3, true
	case chips.ChipESP32C5:
		return BootloaderOffsetESP32C5, true
	case chips.ChipESP32C6:
		return BootloaderOffsetESP32C6, true
	case chips.ChipESP32H2:
		return BootloaderOffsetESP32H2, true
	case chips.ChipESP32P4:
		return BootloaderOffsetESP32P4, true
	case chips.ChipESP32S31:
		return BootloaderOffsetESP32S31, true
	default:
		return 0, false
	}
}

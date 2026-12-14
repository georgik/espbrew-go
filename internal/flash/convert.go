package flash

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash/espfmt"
	"github.com/rs/zerolog/log"
)

// ConvertELFToESPImage converts an ELF file to ESP-IDF binary format with bootloader.
//
// revision selects the revision-aware ESP32-P4 bootloader variant (v0 for
// rev < 3.0, v3 for rev >= 3.0); it is ignored for every other chip. A revision
// of 0 means "unknown" and falls back to the v0 variant.
func ConvertELFToESPImage(elfData []byte, chip chips.Chip, revision int) ([]byte, error) {
	// Extract entry point from ELF header (offset 24, 4 bytes, little-endian)
	if len(elfData) < 28 {
		return nil, fmt.Errorf("ELF file too short")
	}
	entryPoint := binary.LittleEndian.Uint32(elfData[24:28])
	log.Info().Uint32("entry_point", entryPoint).Msg("ELF entry point")

	// Parse ELF into ROM and RAM segments
	romSegments, ramSegments, err := ParseELF(elfData, chip)
	if err != nil {
		return nil, err
	}

	log.Info().Int("rom_segments", len(romSegments)).Int("ram_segments", len(ramSegments)).Msg("ELF segments extracted")

	// Create image builder
	builder := espfmt.NewImageBuilder(espfmt.Chip(chip))
	builder.SetEntry(entryPoint)

	// Stamp the ELF SHA256 into the app descriptor's app_elf_sha256 field,
	// matching espflash (image_format/idf.rs). The descriptor is a fixed 256-
	// byte region at the start of its segment, so writing the hash IN PLACE at
	// its app_elf_sha256 field (offset 144) never shifts or overwrites code.
	elfSHA256 := sha256.Sum256(elfData)
	builder.SetAppDescriptorSha256(elfSHA256)
	log.Info().Str("sha256", fmt.Sprintf("%x", elfSHA256)).Msg("ELF SHA256 calculated")

	// Set flash size based on chip type. The ESP32-P4 Function Eval Board ships
	// with a 16MB flash chip, so its app image header must declare 16MB
	// (flash_config 0x40) to match espflash; a 4MB declaration would make the
	// header disagree with the board and the bootloader.
	//
	// The ESP32-S3-BOX-3, by contrast, has only 4MB of flash. Declaring 16MB for
	// S3 is the bug that made the S3 refuse to boot: DefaultPartitionTable sizes
	// its factory partition to flashSize-0x10000 (capped at 0xfa0000), so a 16MB
	// declaration produced partition 2 at offset 0x10000 / size 0xfa0000, which
	// exceeds the 4MB chip and the bootloader aborts ("partition 2 invalid ...
	// exceeds flash chip size 0x400000"). Keep S3 on the 4MB default so the
	// partition table matches the board.
	flashSize := 4 * 1024 * 1024
	if chip == chips.ChipESP32P4 {
		flashSize = 16 * 1024 * 1024
		log.Info().Int("flash_size_mb", 16).Msg("Using 16MB flash size")
	}
	builder.SetFlashSize(espfmt.FlashSizeFromMB(uint32(flashSize / (1024 * 1024))))

	// Get bootloader (downloads from GitHub if not cached)
	bootloader, err := espfmt.GetBootloader(espfmt.Chip(chip), espfmt.Xtal40MHz, revision)
	if err != nil {
		log.Warn().Err(err).Msg("No bootloader available, building app-only image")
	} else {
		// Patch the bootloader header's flash-config byte so the bootloader
		// reads the SPI flash at 40 MHz. The ROM and 2nd-stage bootloader read
		// flash using the flash-config byte in the *bootloader's own* header,
		// not the app header. The bundled P4 bootloaders ship with an 80 MHz
		// config; flashing them verbatim makes the 2nd-stage bootloader read
		// the app at 80 MHz and crash with an Illegal instruction on flash that
		// cannot keep up. espflash patches this byte (image_format/idf.rs)
		// before flashing, defaulting to the chip's default frequency (40 MHz
		// for P4). We replicate that here so the image boots the same way.
		//
		// The frequency nibble (0x0 = 40 MHz) is what sets the read speed.
		//
		// The size nibble matters just as much: the bootloader prints
		// "SPI Flash Size" from its own header's spi_size field, and the ROM
		// seeds g_rom_flashchip.chip_size from the same field — the partition
		// table verification (esp_partition_table_verify) checks every
		// partition against THAT value, not against the detected chip size.
		// The bundled espflash P4 bootloaders ship spi_size=2MB; flashing them
		// verbatim next to a 16MB partition table aborts the boot with
		// "partition 2 invalid ... exceeds flash chip size 0x200000". Patch
		// the header so the bootloader declares the SAME flash size the
		// partition table was generated for.
		bootloader = espfmt.PatchBootloaderFlashConfig(
			bootloader,
			espfmt.FlashSizeFromMB(uint32(flashSize/(1024*1024))),
			espfmt.FlashFreq40MHz,
		)
		builder.SetBootloader(bootloader)
		log.Info().Int("bootloader_size", len(bootloader)).Msg("Using bootloader")
	}

	// Generate default partition table
	partitionTable := espfmt.DefaultPartitionTable(espfmt.Chip(chip), uint32(flashSize))
	builder.SetPartitionTable(partitionTable)

	// Convert ROM segments
	for _, seg := range romSegments {
		builder.AddSegment(seg.Addr, seg.Data)
	}

	// Convert RAM segments (these should be in the image too!)
	for _, seg := range ramSegments {
		builder.AddSegment(seg.Addr, seg.Data)
	}

	// RAM segments can also be used for padding if needed
	var ramSegs []espfmt.Segment
	for _, seg := range ramSegments {
		ramSegs = append(ramSegs, espfmt.Segment{Addr: seg.Addr, Data: seg.Data})
	}
	builder.SetRAMSegments(ramSegs)

	// Build the full image (bootloader + partition + app)
	parts, err := builder.BuildFullImage()
	if err != nil {
		return nil, err
	}

	log.Info().Int("parts", len(parts)).Msg("Image parts built")

	// For ELF files, we need to return bootloader + partition + app
	// Combine all parts into a single format that can be split by the flasher
	// Format: each part prefixed with 8-byte header [offset(4) + length(4)]
	var result []byte
	for _, part := range parts {
		log.Info().Str("part", part.Name).Int("size", len(part.Data)).Uint32("offset", part.Offset).Msg("Including image part")

		// Write part header: offset (4 bytes) + length (4 bytes)
		header := make([]byte, 8)
		header[0] = byte(part.Offset >> 24)
		header[1] = byte(part.Offset >> 16)
		header[2] = byte(part.Offset >> 8)
		header[3] = byte(part.Offset)
		header[4] = byte(len(part.Data) >> 24)
		header[5] = byte(len(part.Data) >> 16)
		header[6] = byte(len(part.Data) >> 8)
		header[7] = byte(len(part.Data))

		result = append(result, header...)
		result = append(result, part.Data...)
	}

	return result, nil
}

// ImagePart represents a single part of the image with offset and data
type ImagePart struct {
	Offset uint32
	Data   []byte
}

// ConvertELFToFlashImage turns an ELF into a single contiguous "flash blob" that
// can be written to flash at offset 0 in one shot.
//
// It reuses ConvertELFToESPImage to build the bootloader + partition-table +
// app parts (each at its real flash offset), then flattens those parts into one
// contiguous buffer, padding the gaps between parts with 0xFF (the erased flash
// state). The result is exactly what espflash/esptool would write to the chip:
//
//	bootloader  @ 0x00000
//	... 0xFF padding ...
//	partitions  @ 0x08000
//	... 0xFF padding ...
//	app         @ 0x10000
//
// This is deliberately what the spi-slave S31 expects: it relays a single byte
// stream to the C3's ROM bootloader via the serial-flash protocol at a fixed
// offset, with no knowledge of the multi-part container format. Sending this
// blob instead of the raw ELF also sidesteps the server's upload-size guard —
// the blob is only the flashable bytes (a few hundred KB) rather than the whole
// ELF, which is dominated by debug info and symbol tables (several MB).
func ConvertELFToFlashImage(elfData []byte, chip chips.Chip, revision int) ([]byte, error) {
	multi, err := ConvertELFToESPImage(elfData, chip, revision)
	if err != nil {
		return nil, err
	}

	parts, err := ParseMultiPartImage(multi)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("ELF produced no flashable parts")
	}

	// Find the highest end address across all parts so the blob is big enough
	// to hold every part at its real offset.
	var end uint32
	for _, p := range parts {
		e := p.Offset + uint32(len(p.Data))
		if e > end {
			end = e
		}
	}
	if end == 0 {
		return nil, fmt.Errorf("ELF produced an empty flash image")
	}

	// Build a contiguous, 0xFF-padded blob and copy each part into place.
	blob := make([]byte, end)
	for i := range blob {
		blob[i] = 0xFF
	}
	for _, p := range parts {
		if uint32(len(p.Data)) == 0 {
			continue
		}
		copy(blob[p.Offset:p.Offset+uint32(len(p.Data))], p.Data)
	}

	return blob, nil
}

// appImageOffset is the flash offset of the application image in the standard
// ESP32 split flash layout (bootloader / partition-table / app). It is the
// offset espflash uses for a standalone Rust app image, and the offset we flash
// an app-only image at so the target's existing bootloader can find it.
const appImageOffset = 0x10000

// ConvertELFToAppImage converts an ELF into a standalone application image only
// (bootloader and partition table omitted), matching what `espflash save-image`
// produces for a Rust no_std project. Such a project ships a single self
// contained app ELF that is meant to run under the target's *existing* 2nd
// stage bootloader and partition table, so there is nothing to merge.
//
// It reuses ConvertELFToESPImage to build the full bootloader + partition + app
// parts, then returns only the app part. This keeps the app image byte-for-byte
// identical to the full-image path (same header, segments, app descriptor and
// appended SHA256 digest) so the result boots exactly like espflash's output.
func ConvertELFToAppImage(elfData []byte, chip chips.Chip, revision int) ([]byte, error) {
	multi, err := ConvertELFToESPImage(elfData, chip, revision)
	if err != nil {
		return nil, err
	}
	parts, err := ParseMultiPartImage(multi)
	if err != nil {
		return nil, err
	}
	for _, p := range parts {
		if p.Offset == appImageOffset {
			return p.Data, nil
		}
	}
	return nil, fmt.Errorf("ELF produced no app image part")
}

// partitionTableImageOffset is the flash offset of the partition table in the
// standard ESP32 split flash layout (bootloader / partition-table / app). It is
// the offset we flash a partition-table + app blob at so the target's existing
// bootloader keeps running while the table and app are rewritten.
const partitionTableImageOffset = 0x8000

// ConvertELFToPartitionAndAppImage converts an ELF into a contiguous "flash
// blob" containing the partition table and the application image, with the
// bootloader omitted.
//
// The two parts are placed at their real flash offsets relative to the upload
// start (partition table at 0x8000, app at 0x10000) and the whole blob is
// flashed at offset 0x8000, so:
//
//	partition_table @ 0x8000 (start of blob)
//	... 0xFF padding ...
//	app             @ 0x10000
//
// This re-flashes the partition table (fixing a stale or wrong one) and the app
// image, while leaving the existing 2nd-stage bootloader untouched. It is the
// right choice for Rust no_std projects whose bootloader is not guaranteed to
// be compatible with a generic esp-download bootloader (e.g. the ESP32-S3-BOX-3,
// with its PSRAM and specific flash/WiFi hardware): we keep the known-good
// bootloader but still ship a correct 4 MB partition table, so the chip boots
// instead of aborting on a "partition 2 invalid - size 0xfa0000 exceeds flash
// chip size 0x400000" error.
func ConvertELFToPartitionAndAppImage(elfData []byte, chip chips.Chip, revision int) ([]byte, error) {
	multi, err := ConvertELFToESPImage(elfData, chip, revision)
	if err != nil {
		return nil, err
	}
	parts, err := ParseMultiPartImage(multi)
	if err != nil {
		return nil, err
	}

	// Keep only the partition table and app parts; drop the bootloader.
	// Rebase every kept part so the blob is relative to the upload offset
	// (0x8000): the partition table starts at blob offset 0 and the app at
	// 0x8000, so flashing the blob at chip offset 0x8000 lands each part at
	// its true flash offset.
	const uploadOffset = partitionTableImageOffset
	var wanted []ImagePart
	for _, p := range parts {
		if p.Offset == partitionTableImageOffset || p.Offset == appImageOffset {
			wanted = append(wanted, ImagePart{
				Offset: p.Offset - uploadOffset,
				Data:   p.Data,
			})
		}
	}
	if len(wanted) == 0 {
		return nil, fmt.Errorf("ELF produced no partition table or app part")
	}

	// Build a contiguous, 0xFF-padded blob covering from offset 0 to the
	// highest part end (relative to the upload offset).
	var end uint32
	for _, p := range wanted {
		e := p.Offset + uint32(len(p.Data))
		if e > end {
			end = e
		}
	}
	if end == 0 {
		return nil, fmt.Errorf("ELF produced an empty flash image")
	}

	blob := make([]byte, end)
	for i := range blob {
		blob[i] = 0xFF
	}
	for _, p := range wanted {
		if uint32(len(p.Data)) == 0 {
			continue
		}
		copy(blob[p.Offset:p.Offset+uint32(len(p.Data))], p.Data)
	}

	return blob, nil
}

// ParseMultiPartImage parses the multi-part image format returned by ConvertELFToESPImage
// Format: [offset(4) + length(4) + data] repeated for each part
func ParseMultiPartImage(data []byte) ([]ImagePart, error) {
	var parts []ImagePart
	offset := 0

	for offset < len(data) {
		if offset+8 > len(data) {
			return nil, fmt.Errorf("invalid multipart image: incomplete header at offset %d", offset)
		}

		// Read offset and length from header
		partOffset := uint32(data[offset])<<24 | uint32(data[offset+1])<<16 |
			uint32(data[offset+2])<<8 | uint32(data[offset+3])
		partLength := uint32(data[offset+4])<<24 | uint32(data[offset+5])<<16 |
			uint32(data[offset+6])<<8 | uint32(data[offset+7])

		offset += 8

		if offset+int(partLength) > len(data) {
			return nil, fmt.Errorf("invalid multipart image: incomplete data at offset %d", offset)
		}

		parts = append(parts, ImagePart{
			Offset: partOffset,
			Data:   data[offset : offset+int(partLength)],
		})

		offset += int(partLength)
	}

	return parts, nil
}

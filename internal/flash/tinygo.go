package flash

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TinyGo flash support.
//
// A TinyGo ESP32 app is a single image flashed at offset 0x0 and loaded
// directly by the ROM — no 2nd-stage bootloader, no partition table. The
// image format is TinyGo's own (tinygo-org/tinygo builder/esp.go), a variant
// of the ESP boot image format: a 24-byte header, the RAM segments inline
// (each with an 8-byte load-address header), a 16-byte-aligned footer with an
// XOR checksum, an appended SHA256 over everything before it, and then the
// flash-mapped (IROM/DROM) segments placed at chip-specific flash offsets.
//
// This file replicates that format exactly so espbrew can flash TinyGo
// projects the same way `tinygo flash` does, without requiring TinyGo to be
// installed: `tinygo build -o out.bin` output and ConvertELFToTinyGoImage
// output are byte-identical for the same ELF.

// tinyGoChipInfo captures the per-chip constants TinyGo's image builder
// stamps into the ESP boot image header and uses to classify and place
// flash-mapped segments. The values mirror tinygo-org/tinygo builder/esp.go.
type tinyGoChipInfo struct {
	chipID       uint16 // chip_id field of the image header (informational for TinyGo images)
	spiSpeedSize uint8  // flash size/frequency byte (byte 3 of the header)
	isFlash      func(addr uint32) bool
}

var tinyGoChipInfos = map[chips.Chip]tinyGoChipInfo{
	chips.ChipESP32: {
		chipID: 0x0000, spiSpeedSize: 0x1f,
		isFlash: func(a uint32) bool {
			return (a >= 0x3F400000 && a < 0x3F800000) || (a >= 0x400D0000 && a < 0x40400000)
		},
	},
	chips.ChipESP32C3: {
		chipID: 0x0005, spiSpeedSize: 0x1f,
		isFlash: func(a uint32) bool {
			return (a >= 0x3C000000 && a < 0x3C800000) || (a >= 0x42000000 && a < 0x42800000)
		},
	},
	chips.ChipESP32S3: {
		chipID: 0x0009, spiSpeedSize: 0x1f,
		isFlash: func(a uint32) bool {
			// The DBUS cache window runs to 0x3E000000, but its upper half is
			// reserved for PSRAM; only the DROM half below 0x3D000000 is
			// flash-mapped (same rationale as TinyGo's builder/esp.go).
			return (a >= 0x3C000000 && a < 0x3D000000) || (a >= 0x42000000 && a < 0x44000000)
		},
	},
	chips.ChipESP32C6: {
		chipID: 0x000d, spiSpeedSize: 0x10,
		isFlash: func(a uint32) bool { return a >= 0x42000000 && a < 0x43000000 },
	},
	chips.ChipESP32H2: {
		chipID: 0x0010, spiSpeedSize: 0x1f,
		isFlash: func(a uint32) bool { return a >= 0x42000000 && a < 0x43000000 },
	},
	chips.ChipESP32P4: {
		chipID: 0x0012, spiSpeedSize: 0x10,
		isFlash: func(a uint32) bool { return a >= 0x40000000 && a < 0x44000000 },
	},
}

// tinyGoSegment is one loadable section destined for the image.
type tinyGoSegment struct {
	addr uint32
	data []byte // padded to a multiple of 4
}

// ConvertELFToTinyGoImage converts a TinyGo-built ELF into the ESP boot image
// that `tinygo build -o out.bin` produces. The result is flashed at offset
// 0x0 as a single image, mirroring `tinygo flash`.
//
// The conversion follows tinygo-org/tinygo builder/esp.go step for step:
//
//   - every SHT_PROGBITS + SHF_ALLOC section becomes a segment, its data
//     padded to 4 bytes, segments sorted by address;
//   - sections inside the chip's flash-mapped windows become flash segments,
//     everything else is a RAM segment the ROM bootloader loads;
//   - on ESP32/ESP32-S3 the startup code needs the physical flash page of
//     each flash segment; TinyGo patches the _drom_flash_addr (ESP32) and
//     _irom_flash_addr/_drom_flash_addr (S3) symbols in the RAM segments
//     before the checksum/hash are computed — replicated here;
//   - header + RAM segments + 16-byte-aligned footer + XOR checksum +
//     SHA256 of everything before it;
//   - flash segments appended at their chip-specific offsets (C3: 1:1 within
//     the 8 MB window; S3: 64 KB-page-aligned, no excessive padding; C6/H2:
//     addr - 0x42000000; P4: addr - 0x40000000 - 0x2000; ESP32: DROM then
//     IROM at 64 KB-aligned offsets after the RAM portion).
func ConvertELFToTinyGoImage(elfData []byte, chip chips.Chip) ([]byte, error) {
	info, ok := tinyGoChipInfos[chip]
	if !ok {
		return nil, fmt.Errorf("chip %s: TinyGo image conversion supports esp32, esp32c3, esp32c6, esp32h2, esp32s3 and esp32p4", chip)
	}
	if len(elfData) < 28 {
		return nil, ErrInvalidELF
	}
	if elfData[0] != 0x7F || elfData[1] != 'E' || elfData[2] != 'L' || elfData[3] != 'F' {
		return nil, ErrInvalidELF
	}
	entry := binary.LittleEndian.Uint32(elfData[24:28])

	sections, err := ParseELFSections(elfData)
	if err != nil {
		return nil, err
	}

	// Collect loadable sections (TinyGo uses sections, not PT_LOAD segments).
	var all []tinyGoSegment
	for _, s := range sections {
		if s.Type != 1 { // SHT_PROGBITS
			continue
		}
		if len(s.Data) == 0 {
			continue
		}
		if s.Flags&0x2 == 0 { // SHF_ALLOC
			continue
		}
		data := s.Data
		for len(data)%4 != 0 {
			data = append(data, 0) // align segment to 4 bytes
		}
		all = append(all, tinyGoSegment{addr: s.Addr, data: data})
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].addr < all[j].addr })

	var ramSegs, flashSegs []tinyGoSegment
	for _, seg := range all {
		if info.isFlash(seg.addr) {
			flashSegs = append(flashSegs, seg)
		} else {
			ramSegs = append(ramSegs, seg)
		}
	}

	// RAM-portion size: header (24) + per-segment (8 + data) + footer padding
	// to a 16-byte boundary + checksum byte + 32-byte SHA256. Used by the
	// ESP32/S3 page-offset computations below.
	ramImageSize := 24
	for _, seg := range ramSegs {
		ramImageSize += 8 + len(seg.data)
	}
	ramImageSize += 16 - ramImageSize%16
	ramImageSize += 32

	// S3/ESP32: patch the flash-page symbols the startup code uses to program
	// the cache MMU. This MUST happen before the checksum/hash are computed so
	// the patched values are covered by both (mirrors builder/esp.go).
	var s3IromOffset, s3DromOffset int
	var esp32DromFlashAddr uint32
	switch chip {
	case chips.ChipESP32S3:
		if len(flashSegs) > 0 {
			var iromSeg, dromSeg *tinyGoSegment
			for i := range flashSegs {
				switch {
				case flashSegs[i].addr >= 0x42000000 && flashSegs[i].addr < 0x44000000:
					if iromSeg != nil {
						return nil, fmt.Errorf("ESP32-S3: multiple IROM segments")
					}
					iromSeg = &flashSegs[i]
				case flashSegs[i].addr >= 0x3C000000 && flashSegs[i].addr < 0x3D000000:
					if dromSeg != nil {
						return nil, fmt.Errorf("ESP32-S3: multiple DROM segments")
					}
					dromSeg = &flashSegs[i]
				}
			}
			if iromSeg == nil {
				return nil, fmt.Errorf("ESP32-S3: IROM segment not found")
			}
			if dromSeg == nil {
				return nil, fmt.Errorf("ESP32-S3: DROM segment not found")
			}

			const pageSize = 0x10000
			// First offset at or after minOffset with the same low 16 bits as
			// addr, since the MMU maps whole 64 KB pages.
			offsetForVMA := func(minOffset int, addr uint32) int {
				offset := (minOffset &^ (pageSize - 1)) + int(addr&uint32(pageSize-1))
				if offset < minOffset {
					offset += pageSize
				}
				return offset
			}
			s3IromOffset = offsetForVMA(ramImageSize, iromSeg.addr)
			s3DromOffset = offsetForVMA(s3IromOffset+len(iromSeg.data), dromSeg.addr)

			// Normal .bin images should not contain excessive padding.
			if s3IromOffset != ramImageSize {
				return nil, fmt.Errorf("ESP32-S3: unexpected padding before IROM: image ends at 0x%x, IROM starts at 0x%x", ramImageSize, s3IromOffset)
			}
			if dromPadding := s3DromOffset - (s3IromOffset + len(iromSeg.data)); dromPadding >= 16 {
				return nil, fmt.Errorf("ESP32-S3: excessive padding before DROM: %d bytes", dromPadding)
			}

			syms, err := elfSymbolValues(elfData)
			if err != nil {
				return nil, fmt.Errorf("ESP32-S3: %w", err)
			}
			if err := patchSymbolInSegments(ramSegs, syms, "_irom_flash_addr", uint32(s3IromOffset)&^(0x10000-1)); err != nil {
				return nil, fmt.Errorf("ESP32-S3: %w", err)
			}
			if err := patchSymbolInSegments(ramSegs, syms, "_drom_flash_addr", uint32(s3DromOffset)&^(0x10000-1)); err != nil {
				return nil, fmt.Errorf("ESP32-S3: %w", err)
			}
		}

	case chips.ChipESP32:
		if len(flashSegs) > 0 {
			// ESP32 flash XIP: the DROM segment is placed page-aligned right
			// after the RAM portion (esptool flashes the image at 0x1000).
			const esp32FlashBase = 0x1000
			const esp32PageSize = 0x10000
			esp32DromFlashAddr = uint32(esp32FlashBase+ramImageSize+esp32PageSize-1) &^ (esp32PageSize - 1)

			syms, err := elfSymbolValues(elfData)
			if err != nil {
				return nil, fmt.Errorf("ESP32: %w", err)
			}
			if err := patchSymbolInSegments(ramSegs, syms, "_drom_flash_addr", esp32DromFlashAddr); err != nil {
				return nil, fmt.Errorf("ESP32: %w", err)
			}
		}
	}

	// XOR checksum over the RAM segment data (footer).
	checksum := uint8(0xEF)
	for _, seg := range ramSegs {
		for _, b := range seg.data {
			checksum ^= b
		}
	}

	// Build the RAM portion in memory: header, segments, footer, checksum,
	// SHA256. The hash covers everything written before it.
	out := &bytes.Buffer{}
	binary.Write(out, binary.LittleEndian, struct {
		magic          uint8
		segment_count  uint8
		spi_mode       uint8
		spi_speed_size uint8
		entry_addr     uint32
		wp_pin         uint8
		spi_pin_drv    [3]uint8
		chip_id        uint16
		min_chip_rev   uint8
		reserved       [8]uint8
		hash_appended  bool
	}{
		magic:          0xE9,
		segment_count:  byte(len(ramSegs)),
		spi_mode:       2, // ESP_IMAGE_SPI_MODE_DIO
		spi_speed_size: info.spiSpeedSize,
		entry_addr:     entry,
		wp_pin:         0xEE, // disable WP pin
		chip_id:        info.chipID,
		hash_appended:  true,
	})
	for _, seg := range ramSegs {
		binary.Write(out, binary.LittleEndian, struct {
			addr   uint32
			length uint32
		}{
			addr:   seg.addr,
			length: uint32(len(seg.data)),
		})
		out.Write(seg.data)
	}
	// The entire RAM image size must be a multiple of 16, so pad the image to
	// one byte less than that before writing the checksum.
	out.Write(make([]byte, 15-out.Len()%16))
	out.WriteByte(checksum)
	hash := sha256.Sum256(out.Bytes())
	out.Write(hash[:])

	// Append the flash-mapped segments at their chip-specific offsets.
	switch chip {
	case chips.ChipESP32C3:
		// ESP32-C3 IROM and DROM are mapped 1:1, so the offset in the 8 MB
		// flash address space is the offset in the image.
		sort.SliceStable(flashSegs, func(i, j int) bool {
			return flashSegs[i].addr&0x7FFFFF < flashSegs[j].addr&0x7FFFFF
		})
		for _, seg := range flashSegs {
			offset := int(seg.addr & 0x7FFFFF)
			if out.Len() > offset {
				return nil, fmt.Errorf("ESP32-C3: segment at 0x%x overlaps the previous one", seg.addr)
			}
			out.Write(make([]byte, offset-out.Len()))
			out.Write(seg.data)
		}

	case chips.ChipESP32S3:
		if len(flashSegs) > 0 {
			if out.Len() > s3IromOffset {
				return nil, fmt.Errorf("ESP32-S3: RAM image overlaps IROM")
			}
			out.Write(make([]byte, s3IromOffset-out.Len()))
			for _, seg := range flashSegs {
				if seg.addr >= 0x42000000 && seg.addr < 0x44000000 {
					out.Write(seg.data)
				}
			}
			if out.Len() > s3DromOffset {
				return nil, fmt.Errorf("ESP32-S3: IROM overlaps DROM")
			}
			out.Write(make([]byte, s3DromOffset-out.Len()))
			for _, seg := range flashSegs {
				if seg.addr >= 0x3C000000 && seg.addr < 0x3D000000 {
					out.Write(seg.data)
				}
			}
		}

	case chips.ChipESP32C6, chips.ChipESP32H2:
		// The startup code maps flash 1:1 at 0x42000000 and this image starts
		// at flash offset 0.
		sort.SliceStable(flashSegs, func(i, j int) bool { return flashSegs[i].addr < flashSegs[j].addr })
		for _, seg := range flashSegs {
			offset := int(seg.addr - 0x42000000)
			if out.Len() > offset {
				return nil, fmt.Errorf("%s: segment at 0x%x overlaps the previous one", chip, seg.addr)
			}
			out.Write(make([]byte, offset-out.Len()))
			out.Write(seg.data)
		}

	case chips.ChipESP32P4:
		sort.SliceStable(flashSegs, func(i, j int) bool { return flashSegs[i].addr < flashSegs[j].addr })
		for _, seg := range flashSegs {
			offset := int(seg.addr-0x40000000) - 0x2000
			if out.Len() > offset {
				return nil, fmt.Errorf("ESP32-P4: segment at 0x%x overlaps the previous one", seg.addr)
			}
			out.Write(make([]byte, offset-out.Len()))
			out.Write(seg.data)
		}

	case chips.ChipESP32:
		if len(flashSegs) > 0 {
			const flashBase = 0x1000
			const pageSize = 0x10000
			var dromSegs, iromSegs []tinyGoSegment
			for _, seg := range flashSegs {
				if seg.addr >= 0x3F400000 && seg.addr < 0x3F800000 {
					dromSegs = append(dromSegs, seg)
				} else {
					iromSegs = append(iromSegs, seg)
				}
			}
			// Write DROM segments at the computed page-aligned flash offset.
			dromSize := 0
			if len(dromSegs) > 0 {
				targetImageOffset := int(esp32DromFlashAddr - flashBase)
				if out.Len() > targetImageOffset {
					return nil, fmt.Errorf("ESP32: RAM segments too large (%d bytes), overlap DROM at flash 0x%x", out.Len(), esp32DromFlashAddr)
				}
				out.Write(make([]byte, targetImageOffset-out.Len()))
				for _, seg := range dromSegs {
					out.Write(seg.data)
					dromSize += len(seg.data)
				}
			}
			// Write IROM segments immediately after DROM, at the next page
			// boundary (must match the computation in the startup assembly).
			if len(iromSegs) > 0 {
				dromPages := (dromSize + pageSize - 1) / pageSize
				if dromPages == 0 {
					dromPages = 1
				}
				iromFlashAddr := esp32DromFlashAddr + uint32(dromPages)*pageSize
				targetImageOffset := int(iromFlashAddr - flashBase)
				if out.Len() > targetImageOffset {
					return nil, fmt.Errorf("ESP32: DROM too large, overlaps IROM at flash 0x%x", iromFlashAddr)
				}
				out.Write(make([]byte, targetImageOffset-out.Len()))
				for _, seg := range iromSegs {
					out.Write(seg.data)
				}
			}
		}
	}

	return out.Bytes(), nil
}

// DetectTinyGoChip infers the target chip from a TinyGo-built ELF so the
// TinyGo flash path can convert the image and pick the matching port on a
// multi-board rig.
//
// The ELF machine type splits the family in two: Xtensa (e_machine 94) is
// ESP32/ESP32-S3, RISC-V (e_machine 243) is ESP32-C3/C6/H2/P4. The exact
// chip within a family is read off the linker-placed section addresses:
// each chip's IRAM/DRAM windows do not overlap.
//
// ESP32-C6 and ESP32-H2 share an identical memory layout and image format
// (only the header chip_id differs, which the ROM ignores for TinyGo
// images), so they are indistinguishable from the ELF alone; C6 is returned
// for that layout. Pass --chip esp32h2 explicitly to stamp the H2 chip_id.
func DetectTinyGoChip(elfData []byte) (chips.Chip, error) {
	if len(elfData) < 20 ||
		elfData[0] != 0x7F || elfData[1] != 'E' || elfData[2] != 'L' || elfData[3] != 'F' {
		return 0, ErrInvalidELF
	}
	machine := binary.LittleEndian.Uint16(elfData[18:20])

	sections, err := ParseELFSections(elfData)
	if err != nil {
		return 0, err
	}

	switch machine {
	case 94: // Xtensa: ESP32 or ESP32-S3
		for _, s := range sections {
			a := s.Addr
			// S3 IRAM (0x40370000+) or S3 DROM (0x3C000000+). The classic
			// ESP32 uses 0x40080000 IRAM / 0x3F400000 DROM instead.
			if (a >= 0x40370000 && a < 0x403E0000) || (a >= 0x3C000000 && a < 0x3D000000) {
				return chips.ChipESP32S3, nil
			}
		}
		return chips.ChipESP32, nil

	case 243: // RISC-V: ESP32-C3, C6, H2 or P4
		for _, s := range sections {
			a := s.Addr
			switch {
			case a >= 0x40380000 && a < 0x403A0000: // C3 IRAM
				return chips.ChipESP32C3, nil
			case a >= 0x4FF00000 && a < 0x50000000: // P4 SRAM
				return chips.ChipESP32P4, nil
			case a >= 0x40800000 && a < 0x40880000: // C6/H2 IRAM (see doc comment)
				return chips.ChipESP32C6, nil
			}
		}
		return 0, fmt.Errorf("cannot infer chip from TinyGo ELF: no section in a known RISC-V ESP memory window")

	default:
		return 0, fmt.Errorf("unsupported ELF machine type %d: TinyGo ESP32 builds are Xtensa (94) or RISC-V (243)", machine)
	}
}

// TinyGoChipFromBin reads the chip_id field of a TinyGo ESP boot image
// header (bytes 12..14, little-endian) and maps it back to a chips.Chip.
// It returns 0 when the data is not a TinyGo image or the chip_id is not a
// known TinyGo target. Used to recover the chip when flashing an explicit
// `tinygo build -o out.bin` artifact whose ELF is not at hand.
func TinyGoChipFromBin(data []byte) chips.Chip {
	if len(data) < 14 || data[0] != 0xE9 {
		return 0
	}
	chipID := binary.LittleEndian.Uint16(data[12:14])
	for chip, info := range tinyGoChipInfos {
		if info.chipID == chipID {
			return chip
		}
	}
	return 0
}

// elfSymbolValues extracts the ELF symbol table (name -> value) from a
// 32-bit little-endian ELF. Used to patch the _irom_flash_addr /
// _drom_flash_addr symbols the TinyGo ESP32-S3/ESP32 startup code reads.
func elfSymbolValues(elfData []byte) (map[string]uint64, error) {
	sections, err := ParseELFSections(elfData)
	if err != nil {
		return nil, err
	}
	var symtab, strtab []byte
	for _, s := range sections {
		switch s.Type {
		case 2: // SHT_SYMTAB
			symtab = s.Data
		case 3: // SHT_STRTAB
			if s.Name == ".strtab" {
				strtab = s.Data
			}
		}
	}
	if symtab == nil {
		return nil, fmt.Errorf("no symbol table in ELF")
	}
	if len(symtab)%16 != 0 {
		return nil, fmt.Errorf("malformed symbol table")
	}

	syms := make(map[string]uint64, len(symtab)/16)
	for i := 0; i+16 <= len(symtab); i += 16 {
		nameIdx := binary.LittleEndian.Uint32(symtab[i : i+4])
		value := binary.LittleEndian.Uint32(symtab[i+4 : i+8])
		if int(nameIdx) >= len(strtab) {
			continue
		}
		end := bytes.IndexByte(strtab[nameIdx:], 0)
		if end < 0 {
			continue
		}
		name := string(strtab[nameIdx : nameIdx+uint32(end)])
		if name != "" {
			syms[name] = uint64(value)
		}
	}
	return syms, nil
}

// patchSymbolInSegments writes value (4 bytes, little-endian) at the address
// of the named symbol, which must fall inside one of the given RAM segments.
// Mirrors TinyGo's patchSymbol in builder/esp.go.
func patchSymbolInSegments(segs []tinyGoSegment, syms map[string]uint64, name string, value uint32) error {
	addr, ok := syms[name]
	if !ok {
		return fmt.Errorf("symbol %s not found", name)
	}
	for i := range segs {
		start := uint64(segs[i].addr)
		end := start + uint64(len(segs[i].data))
		if addr >= start && addr+4 <= end {
			binary.LittleEndian.PutUint32(segs[i].data[addr-start:], value)
			return nil
		}
	}
	return fmt.Errorf("symbol %s (0x%x) not in a RAM segment", name, addr)
}

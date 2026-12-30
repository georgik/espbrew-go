package flash

import (
	"encoding/binary"
	"fmt"
)

// espImageMagic is the first byte of every ESP-IDF-format image (bootloader,
// app, TinyGo image). Images without it (partition tables, raw data, ELFs)
// carry no checksum and are skipped by ValidateFlashImage.
const espImageMagic = 0xE9

// ValidateFlashImage checks an ESP-IDF-format image for header sanity and
// checksum validity, mirroring the ROM/IDF algorithm (esp_image_format.c,
// reference implementation esptool bin_image.py):
//
//   - the image starts with magic 0xE9 and a 24-byte header whose second byte
//     is the segment count;
//   - every segment is an 8-byte header {addr u32, len u32} followed by len
//     bytes of data (len includes the 4-byte alignment padding);
//   - the checksum is 0xEF XOR-folded over every segment's data bytes (the
//     image header and segment headers are NOT part of it);
//   - the stored checksum byte sits after the image data padded so that it
//     lands at an offset ≡ 15 (mod 16).
//
// Images that are not ESP-IDF-format (no 0xE9 magic — partition tables, raw
// data, ELFs) are skipped: they carry no checksum to verify, so nil is
// returned.
//
// This is the pre-flash guard requested in
// wiki/validate-image-checksum-before-flash.md: an artifact with a bad
// checksum used to flash "successfully" while the target boot-looped with a
// ROM checksum failure. Validating before upload makes that failure honest
// and instant.
func ValidateFlashImage(data []byte) error {
	if len(data) < 24 || data[0] != espImageMagic {
		return nil // not an ESP-IDF-format image; nothing to validate
	}

	segCount := int(data[1])
	if segCount == 0 {
		return fmt.Errorf("image header declares 0 segments")
	}

	pos := 24
	var checksum uint8 = 0xEF
	for i := 0; i < segCount; i++ {
		if pos+8 > len(data) {
			return fmt.Errorf("image truncated: segment %d header beyond end of image (%d bytes)", i, len(data))
		}
		segLen := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		// esptool rejects segments of 16MB or more; mirror that bound so a
		// corrupt length field fails here instead of overflowing the walk.
		if segLen >= 16*1024*1024 {
			return fmt.Errorf("segment %d length 0x%x exceeds the 16MB image limit", i, segLen)
		}
		end := pos + 8 + int(segLen)
		if end > len(data) {
			return fmt.Errorf("image truncated: segment %d data (%d bytes) exceeds image size %d", i, segLen, len(data))
		}
		for _, b := range data[pos+8 : end] {
			checksum ^= b
		}
		pos = end
	}

	// The checksum byte sits after the image data, padded so it lands at an
	// offset ≡ 15 (mod 16) — esptool's align_file_position(16) before writing
	// it (bin_image.py: append_checksum/read_checksum).
	ckPos := pos + 15 - pos%16
	if ckPos+1 > len(data) {
		return fmt.Errorf("image truncated: checksum byte missing (expected at offset %d, image is %d bytes)", ckPos, len(data))
	}
	if stored := data[ckPos]; stored != checksum {
		return fmt.Errorf("image checksum invalid: stored 0x%02x, computed 0x%02x", stored, checksum)
	}
	return nil
}

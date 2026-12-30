package main

import (
	"fmt"
	"os"

	flashlib "github.com/georgik/espbrew-go/internal/flash"
	"github.com/rs/zerolog/log"
)

// verifyImagesOpts holds the --verify-images flag value. Registered on both
// `flash` and `flash-batch` so every image-bearing flash path honours it.
//
//	error (default) — validate every ESP-IDF-format image before upload; a
//	                  bad checksum or malformed header fails the flash
//	                  immediately, naming the artifact
//	warn            — validate, but only log a warning and flash anyway
//	                  (experimentation with known-odd artifacts)
//	off             — skip validation entirely
var verifyImagesOpts struct {
	mode string
}

// verifyFlashImageData validates raw flash bytes against the --verify-images
// mode. Images that are not ESP-IDF-format (no 0xE9 magic — partition tables,
// raw data, ELFs converted client-side) are skipped by the validator itself,
// so this is safe to call on every artifact regardless of type.
//
// This is the pre-flash guard requested in
// wiki/validate-image-checksum-before-flash.md: an artifact with a bad
// checksum used to flash "successfully" while the target boot-looped with a
// ROM checksum failure. Validating here makes that failure honest and instant
// — before a flash cycle is spent.
func verifyFlashImageData(data []byte, name string, offset int) error {
	switch verifyImagesOpts.mode {
	case "", "error":
	case "warn":
	case "off":
		return nil
	default:
		return fmt.Errorf("invalid --verify-images value %q (use error, warn or off)", verifyImagesOpts.mode)
	}

	err := flashlib.ValidateFlashImage(data)
	if err == nil {
		return nil
	}
	if verifyImagesOpts.mode == "warn" {
		log.Warn().
			Err(err).
			Str("file", name).
			Int("offset", offset).
			Msg("Image validation failed; flashing anyway (--verify-images=warn)")
		return nil
	}
	return fmt.Errorf("%s (flash offset 0x%05x): %w — the artifact is corrupt; "+
		"rebuild it or check the toolchain/core version "+
		"(or pass --verify-images=warn to flash it anyway)", name, offset, err)
}

// verifyFlashImageFile reads an artifact and validates it (see
// verifyFlashImageData). The extra read is negligible next to the flash itself
// and keeps the offset in the error message accurate.
func verifyFlashImageFile(path, name string, offset int) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return verifyFlashImageData(data, name, offset)
}

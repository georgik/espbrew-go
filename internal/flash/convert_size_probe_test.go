package flash

import (
	"os"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// Probe: run the real conversion on a known ELF and print sizes.
func TestConvertSizeProbe(t *testing.T) {
	for _, path := range []string{
		"/Users/georgik/research/spi-interceptor/repos/s31_c3_flasher/build/s31_c3_flasher.elf",
		"/Users/georgik/research/spi-interceptor/repos/rust_chip_inverter/demo/dummy_firmware.elf",
	} {
		elf, err := os.ReadFile(path)
		if err != nil {
			t.Logf("skip %s: %v", path, err)
			continue
		}
		t.Logf("%s: raw=%d bytes  detect=%v", path, len(elf), DetectFileType(elf))

		// full merged image (old path)
		full, err := ConvertELFToFlashImage(elf, chips.ChipESP32C3, 0)
		if err == nil {
			t.Logf("  ConvertELFToFlashImage(C3)  = %d bytes", len(full))
		} else {
			t.Logf("  ConvertELFToFlashImage(C3) err: %v", err)
		}

		// app-only image (new path)
		app, err := ConvertELFToAppImage(elf, chips.ChipESP32C3, 0)
		if err == nil {
			t.Logf("  ConvertELFToAppImage(C3)    = %d bytes", len(app))
		} else {
			t.Logf("  ConvertELFToAppImage(C3) err: %v", err)
		}

		// show the raw ELF section sizes (largest sections)
		secs, err := ParseELFSections(elf)
		if err == nil {
			max := 0
			var maxName string
			for _, s := range secs {
				if s.Size > uint32(max) {
					max = int(s.Size)
					maxName = s.Name
				}
			}
			t.Logf("  largest ELF section: %q = %d bytes", maxName, max)
		}
	}
}

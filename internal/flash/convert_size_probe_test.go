package flash

import (
	"os"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestConvertSizeProbe is a developer-only diagnostic: it runs the real
// conversion on a prebuilt firmware ELF and logs the resulting image sizes.
//
// The ELF path comes from the EB_PROBE_ELF environment variable; the test
// skips when the variable is unset or the file is absent, so the probe never
// runs in CI and no developer path is hardcoded.
func TestConvertSizeProbe(t *testing.T) {
	path := os.Getenv("EB_PROBE_ELF")
	if path == "" {
		t.Skip("EB_PROBE_ELF not set, skipping size probe")
	}
	elf, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("skip %s: %v", path, err)
	}
	t.Logf("%s: raw=%d bytes  detect=%v", path, len(elf), DetectFileType(elf))

	// full merged image (old path)
	full, err := ConvertELFToFlashImage(elf, chips.ChipESP32C3, 0, 0)
	if err == nil {
		t.Logf("  ConvertELFToFlashImage(C3)  = %d bytes", len(full))
	} else {
		t.Logf("  ConvertELFToFlashImage(C3) err: %v", err)
	}

	// app-only image (new path)
	app, err := ConvertELFToAppImage(elf, chips.ChipESP32C3, 0, 0)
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

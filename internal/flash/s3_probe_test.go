package flash

import (
	"os"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestS3ConvertAppOnlyProbe verifies that ConvertELFToAppImage produces the
// standalone app image for the S3-BOX-3 Rust ELF, and that it is byte-identical
// to what espflash's `save-image` writes (so the target boots exactly like
// espflash: app-only, no merged bootloader/partition table).
func TestS3ConvertAppOnlyProbe(t *testing.T) {
	elf, err := os.ReadFile("/tmp/s3_box.elf")
	if err != nil {
		t.Skipf("skipping: /tmp/s3_box.elf not present (%v)", err)
	}
	app, err := ConvertELFToAppImage(elf, chips.ChipESP32S3, 0, 0)
	if err != nil {
		t.Fatalf("convert app-only: %v", err)
	}
	t.Logf("app-only size: %d bytes (0x%x)", len(app), len(app))

	// espflash save-image wrote its app-only image here earlier.
	if esp, err := os.ReadFile("/tmp/espflash_probe/app_only.bin"); err == nil {
		if len(esp) != len(app) {
			t.Fatalf("size mismatch: espflash=%d espbrew=%d", len(esp), len(app))
		}
		same := true
		for i := range app {
			if app[i] != esp[i] {
				same = false
				t.Fatalf("byte %d differs: espbrew=0x%02x espflash=0x%02x", i, app[i], esp[i])
			}
		}
		if same {
			t.Logf("app-only image is BYTE-IDENTICAL to espflash's output")
		}
	} else {
		t.Logf("note: espflash app_only.bin not present, skipping comparison")
	}

	if err := os.WriteFile("/tmp/espbrew_apponly.bin", app, 0644); err != nil {
		t.Logf("note: could not write app-only: %v", err)
	}
}

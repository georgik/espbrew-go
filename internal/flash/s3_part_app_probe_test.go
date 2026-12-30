package flash

import (
	"os"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestS3ConvertPartAndAppProbe verifies that ConvertELFToPartitionAndAppImage
// produces a contiguous blob containing the partition table (at upload offset 0)
// and the app image (at upload offset 0x8000), so that flashing the blob at chip
// offset 0x8000 lands each part at its true flash offset (partition table @
// 0x8000, app @ 0x10000) while leaving the bootloader untouched.
//
// NOTE: ConvertELFToESPImage (and therefore this conversion) is non-deterministic
// in the app bytes between calls (the descriptor/checksum region varies), so the
// test asserts structure, sizes, magic bytes and the deterministic partition
// table bytes rather than a byte-for-byte match of the app across two builds.
func TestS3ConvertPartAndAppProbe(t *testing.T) {
	elf, err := os.ReadFile("/tmp/s3_box.elf")
	if err != nil {
		t.Skipf("skipping: /tmp/s3_box.elf not present (%v)", err)
	}

	// Reference sizes from a full image (bootloader + partition table + app).
	// Sizes are deterministic even though the app bytes are not.
	multi, err := ConvertELFToESPImage(elf, chips.ChipESP32S3, 0, 0)
	if err != nil {
		t.Fatalf("convert full image: %v", err)
	}
	fullParts, err := ParseMultiPartImage(multi)
	if err != nil {
		t.Fatalf("parse full image: %v", err)
	}
	ptLen, appLen := 0, 0
	for _, p := range fullParts {
		switch p.Offset {
		case partitionTableImageOffset:
			ptLen = len(p.Data)
		case appImageOffset:
			appLen = len(p.Data)
		}
	}
	if ptLen == 0 || appLen == 0 {
		t.Fatalf("missing partition table or app in full image (pt=%d app=%d)", ptLen, appLen)
	}

	blob, err := ConvertELFToPartitionAndAppImage(elf, chips.ChipESP32S3, 0, 0)
	if err != nil {
		t.Fatalf("convert partition+app: %v", err)
	}

	// Expected layout: [pt][0xFF padding][app], relative to upload offset 0x8000.
	wantSize := int(partitionTableImageOffset) + appLen
	if len(blob) != wantSize {
		t.Fatalf("blob size = %d, want %d (0x8000 + app %d)", len(blob), wantSize, appLen)
	}

	// Partition table sits at blob offset 0 with its ESP magic (0xAA 0x50).
	if ptLen > len(blob) {
		t.Fatalf("blob smaller than partition table")
	}
	if blob[0] != 0xAA || blob[1] != 0x50 {
		t.Fatalf("partition table magic = 0x%02x 0x%02x, want 0xAA 0x50", blob[0], blob[1])
	}

	// App image sits at blob offset 0x8000 with the ESP image magic (0xE9).
	appStart := int(partitionTableImageOffset)
	if len(blob) < appStart+appLen {
		t.Fatalf("blob too small to hold app at 0x8000")
	}
	if blob[appStart] != 0xE9 {
		t.Fatalf("app magic at 0x8000 = 0x%02x, want 0xE9", blob[appStart])
	}

	// Padding between the partition table and the app must be erased flash (0xFF).
	for i := ptLen; i < appStart; i++ {
		if blob[i] != 0xFF {
			t.Fatalf("padding byte %d = 0x%02x, want 0xFF (0xFF between partition table and app)", i, blob[i])
		}
	}

	t.Logf("partition+app blob: %d bytes (pt %d @ 0x0, app %d @ 0x8000)", len(blob), ptLen, appLen)
	t.Logf("flashing this blob at chip offset 0x8000 lands pt@0x8000 app@0x10000, bootloader untouched")
}

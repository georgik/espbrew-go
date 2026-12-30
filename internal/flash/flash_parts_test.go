package flash

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/georgik/espbrew-go/internal/chips"
)

// TestFlashPartsNoParts verifies the empty-plan guard.
func TestFlashPartsNoParts(t *testing.T) {
	f := NewFlasher(nil)
	res := f.FlashParts(context.Background(), &FlashPartsRequest{
		Port: "/dev/ttyespbrew-test-absent",
	})
	if res.Success {
		t.Error("FlashParts with no parts should fail")
	}
	if res.Error == nil || !strings.Contains(res.Error.Error(), "no parts") {
		t.Errorf("error = %v, want a 'no parts' message", res.Error)
	}
}

// TestFlashPartsVirtual verifies the virtual-device fallback: the file
// backend has no USB re-enumeration concerns, so FlashParts loops the
// per-image path there instead of opening a single hardware session.
func TestFlashPartsVirtual(t *testing.T) {
	oldHome := os.Getenv("HOME")
	t.Cleanup(func() { os.Setenv("HOME", oldHome) })
	os.Setenv("HOME", t.TempDir())

	f := NewFlasher(nil)
	parts := []FlashPart{
		{Name: "bootloader", Data: make([]byte, 512), Offset: 0x0},
		{Name: "partition-table", Data: make([]byte, 768), Offset: 0x8000},
		{Name: "app", Data: make([]byte, 4096), Offset: 0x10000},
	}
	res := f.FlashParts(context.Background(), &FlashPartsRequest{
		Port:  "wokwi:esp32-s3",
		Parts: parts,
		Chip:  chips.ChipESP32S3,
	})
	if !res.Success {
		t.Fatalf("FlashParts failed: %v", res.Error)
	}
	want := 512 + 768 + 4096
	if res.Bytes != want {
		t.Errorf("Bytes = %d, want %d", res.Bytes, want)
	}
}

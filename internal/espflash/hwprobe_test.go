//go:build hwprobe

// Manual hardware probe — never runs in CI (build tag hwprobe).
// Usage: HWPROBE_PORT=/dev/cu.usbmodem2101 go test ./internal/espflash/ -tags hwprobe -run TestHWProbe -v
package espflash

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestHWProbe(t *testing.T) {
	port := os.Getenv("HWPROBE_PORT")
	if port == "" {
		t.Skip("HWPROBE_PORT not set")
	}
	opts := DefaultOptions()
	opts.ResetMode = ResetUSBJTAG
	opts.ChipType = ChipESP32S3
	opts.ConnectAttempts = 3
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	f, err := New(ctx, port, opts)
	if err != nil {
		t.Fatalf("connect to %s failed after %s: %v", port, time.Since(start), err)
	}
	t.Logf("connected to %s as %s in %s", port, f.ChipName(), time.Since(start))
	f.Reset()
	_ = f.Close()
	t.Logf("done in %s", time.Since(start))
}

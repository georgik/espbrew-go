package espflash

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
)

// securityInfoBytes builds a 20-byte GET_SECURITY_INFO reply carrying chipID.
func securityInfoBytes(chipID uint32) []byte {
	b := make([]byte, 20)
	binary.LittleEndian.PutUint32(b[0:4], 0) // flags
	binary.LittleEndian.PutUint32(b[12:16], chipID)
	binary.LittleEndian.PutUint32(b[16:20], 0) // API version
	return b
}

// TestFinishConnectChipMismatch verifies that a forced ChipType which does
// not match the identity the port answers with fails with a ChipMismatchError
// instead of flashing into the wrong board. The rig scenario: the S3 project
// auto-picked the C3's port; before this check the run died deep in stub load
// with an opaque timeout.
func TestFinishConnectChipMismatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mc := &mockConnection{
		securityInfoFunc: func() ([]byte, error) { return securityInfoBytes(5), nil }, // 5 = ESP32-C3
	}
	f := &Flasher{
		conn:    mc,
		portStr: "/dev/ttyespbrew-test-a",
		opts: &FlasherOptions{
			ChipType: ChipESP32S3, // forced by the project (esp32s3)
			SkipStub: true,
			Logger:   &captureLogger{},
		},
		ctx:    ctx,
		cancel: cancel,
	}

	err := f.finishConnect()
	var mismatch *ChipMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("finishConnect() error = %v, want *ChipMismatchError", err)
	}
	if mismatch.ForcedName != "ESP32-S3" || mismatch.ActualName != "ESP32-C3" {
		t.Errorf("mismatch names = %q/%q, want ESP32-S3/ESP32-C3", mismatch.ForcedName, mismatch.ActualName)
	}
	if mismatch.Port != "/dev/ttyespbrew-test-a" {
		t.Errorf("mismatch port = %q", mismatch.Port)
	}
}

// TestFinishConnectChipMatch verifies the matching chip passes verification.
func TestFinishConnectChipMatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mc := &mockConnection{
		securityInfoFunc: func() ([]byte, error) { return securityInfoBytes(9), nil }, // 9 = ESP32-S3
	}
	f := &Flasher{
		conn:    mc,
		portStr: "/dev/ttyespbrew-test-b",
		opts: &FlasherOptions{
			ChipType: ChipESP32S3,
			SkipStub: true,
			Logger:   &captureLogger{},
		},
		ctx:    ctx,
		cancel: cancel,
	}

	if err := f.finishConnect(); err != nil {
		t.Fatalf("finishConnect() = %v, want nil", err)
	}
	if f.chip == nil || f.chip.ChipType != ChipESP32S3 {
		t.Errorf("chip = %v, want ESP32-S3", f.chip)
	}
}

// TestFinishConnectChipUnverifiable verifies that a port whose identity
// cannot be read (no security info, no magic value) does not fail verification
// — the forced chip is trusted rather than guessed at.
func TestFinishConnectChipUnverifiable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mc := &mockConnection{
		securityInfoFunc: func() ([]byte, error) { return nil, errors.New("unsupported") },
		readRegFunc:      func(uint32) (uint32, error) { return 0, errors.New("no reply") },
	}
	f := &Flasher{
		conn:    mc,
		portStr: "/dev/ttyespbrew-test-b",
		opts: &FlasherOptions{
			ChipType: ChipESP32S3,
			SkipStub: true,
			Logger:   &captureLogger{},
		},
		ctx:    ctx,
		cancel: cancel,
	}

	if err := f.finishConnect(); err != nil {
		t.Fatalf("finishConnect() = %v, want nil (unverifiable identity must not block)", err)
	}
}

// TestFinishConnectChipMismatchViaMagic verifies the magic-value fallback
// path: an ESP32 (magic detection) answering a port forced to ESP32-S3.
func TestFinishConnectChipMismatchViaMagic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mc := &mockConnection{
		securityInfoFunc: func() ([]byte, error) { return nil, errors.New("unsupported") },
		readRegFunc:      func(uint32) (uint32, error) { return 0x00F01D83, nil }, // ESP32 magic
	}
	f := &Flasher{
		conn:    mc,
		portStr: "/dev/ttyespbrew-test-a",
		opts: &FlasherOptions{
			ChipType: ChipESP32S3,
			SkipStub: true,
			Logger:   &captureLogger{},
		},
		ctx:    ctx,
		cancel: cancel,
	}

	var mismatch *ChipMismatchError
	if err := f.finishConnect(); !errors.As(err, &mismatch) {
		t.Fatalf("finishConnect() error = %v, want *ChipMismatchError", err)
	}
	if mismatch.ActualName != "ESP32" {
		t.Errorf("actual = %q, want ESP32", mismatch.ActualName)
	}
}

package flash

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/georgik/espbrew-go/internal/flash/espfmt"
	"github.com/stretchr/testify/require"
)

// installSyntheticP4Bootloader points the default bootloader manager's
// ESP32-P4 custom path at a minimal, checksum-valid synthetic bootloader in a
// temp dir. The real P4 bootloaders are downloaded from espflash on first use
// (they are no longer embedded in the binary), so converter tests install this
// synthetic variant to stay fully offline. Cleanup restores the default
// cache/download path.
func installSyntheticP4Bootloader(t *testing.T) {
	t.Helper()

	// Minimal ESP-IDF image: 24-byte header, one 4-byte segment, checksum.
	// Layout: header [0,24), segment header [24,32), segment data [32,36),
	// checksum byte at 47 (first position ≡ 15 mod 16 after the data).
	data := make([]byte, 64)
	data[0] = 0xE9 // ESP image magic
	data[1] = 1    // one segment
	binary.LittleEndian.PutUint32(data[24:], 0x40000000)
	binary.LittleEndian.PutUint32(data[28:], 4)
	data[32], data[33], data[34], data[35] = 0xDE, 0xAD, 0xBE, 0xEF
	ck := uint8(0xEF) ^ 0xDE ^ 0xAD ^ 0xBE ^ 0xEF
	data[47] = ck

	dir := t.TempDir()
	path := filepath.Join(dir, "esp32p4-v0-bootloader.bin")
	require.NoError(t, os.WriteFile(path, data, 0644))

	espfmt.SetCustomBootloaderPath(espfmt.ChipESP32P4, path)
	mgr, err := espfmt.GetBootloaderManager()
	require.NoError(t, err)
	t.Cleanup(func() { mgr.ClearCustomPath(espfmt.ChipESP32P4) })
}

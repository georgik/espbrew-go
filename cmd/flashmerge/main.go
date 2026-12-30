// Command flashmerge converts a Rust no_std ELF into a merged flash image
// (bootloader + partition-table + app at their real offsets) using the SAME
// client-side conversion the espbrew flash path uses. It is a diagnostic aid
// for validating that the fixed image boots (issue #2), independent of the S31
// USB host / espbrew-client completion path.
//
// Usage: flashmerge <chip> <elf> <out-merged.bin>
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/flash"
)

func main() {
	if len(os.Args) != 4 && len(os.Args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: flashmerge <chip|esp32s3|esp32c3|esp32p4> <elf> <out.bin> [revision]")
		fmt.Fprintln(os.Stderr, "  revision: IDF major*100+minor (v3.1 -> 301); ESP32-P4 defaults to 300 (v3 bootloader variant)")
		os.Exit(2)
	}
	chipName := os.Args[1]
	elfPath := os.Args[2]
	outPath := os.Args[3]
	revision := 0
	if len(os.Args) == 5 {
		n, err := strconv.Atoi(os.Args[4])
		if err != nil {
			fmt.Fprintf(os.Stderr, "bad revision %q\n", os.Args[4])
			os.Exit(2)
		}
		revision = n
	} else if strings.ToLower(chipName) == "esp32p4" || strings.ToLower(chipName) == "p4" {
		revision = 300 // mirror espbrew's P4 default: current P4 silicon is rev >= 3.0
	}

	var chip chips.Chip
	switch strings.ToLower(chipName) {
	case "esp32s3", "s3":
		chip = chips.ChipESP32S3
	case "esp32c3", "c3":
		chip = chips.ChipESP32C3
	case "esp32p4", "p4":
		chip = chips.ChipESP32P4
	default:
		fmt.Fprintf(os.Stderr, "unknown chip %q\n", chipName)
		os.Exit(2)
	}

	elf, err := os.ReadFile(elfPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read elf:", err)
		os.Exit(1)
	}

	img, err := flash.ConvertELFToESPImage(elf, chip, revision, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "convert:", err)
		os.Exit(1)
	}

	parts, err := flash.ParseMultiPartImage(img)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parse:", err)
		os.Exit(1)
	}

	// Print each part and its partition-table entry (for factory size check).
	fmt.Printf("chip=%s converted=%d parts=%d\n", chipName, len(img), len(parts))
	var merged []byte
	var maxEnd int
	for _, p := range parts {
		if e := int(p.Offset) + len(p.Data); e > maxEnd {
			maxEnd = e
		}
	}
	merged = make([]byte, maxEnd)

	for _, p := range parts {
		fmt.Printf("  part offset=0x%08x len=%d (%d B)\n", p.Offset, len(p.Data), len(p.Data))
		copy(merged[p.Offset:], p.Data)

		if factory, foff, ok := factorySizeBinary(p.Data); ok {
			fmt.Printf("    partition-table factory size = 0x%x (%d B)  offset=0x%x\n",
				factory, factory, foff)
		}
	}

	if err := os.WriteFile(outPath, merged, 0644); err != nil {
		fmt.Fprintln(os.Stderr, "write out:", err)
		os.Exit(1)
	}
	fmt.Printf("wrote merged image %s (%d B)\n", outPath, len(merged))
}

// factorySizeBinary parses the binary partition table (0x50AA magic, 32-byte
// entries) and returns the factory entry's size and offset, ok=false if the
// "factory" entry is absent. A factory size of 0x3f0000 == 4MB chip; 0xfa0000
// == the stale 16MB declaration that made the S3 refuse to boot.
func factorySizeBinary(b []byte) (size, offset int, ok bool) {
	off, found := factoryOffset(b)
	if !found {
		return 0, 0, false
	}
	// size field is the 4-byte LE value right after the 4-byte offset field
	// (entry: magic,type,subtype,offset[4],size[4],label[16],flags[4]).
	if off+12+4 > len(b) {
		return 0, 0, false
	}
	size = int(b[off+8]) | int(b[off+9])<<8 | int(b[off+10])<<16 | int(b[off+11])<<24
	return size, off, true
}

func factoryOffset(b []byte) (int, bool) {
	const entrySize = 32
	for i := 0; i+entrySize <= len(b); i += entrySize {
		if b[i] != 0xAA || b[i+1] != 0x50 { // little-endian 0x50AA magic
			continue
		}
		offset := int(b[i+4]) | int(b[i+5])<<8 | int(b[i+6])<<16 | int(b[i+7])<<24
		label := strings.TrimRight(string(b[i+12:i+28]), "\x00") // label field
		if label == "factory" && offset == 0x10000 {
			return i, true
		}
	}
	return 0, false
}

package project

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// TinyGoDetector detects TinyGo ESP32 projects
type TinyGoDetector struct{}

// Name returns "tinygo"
func (d *TinyGoDetector) Name() string {
	return "tinygo"
}

// Detect checks for TinyGo ESP project markers:
// - go.mod with tinygo.org/x dependencies
// - OR source files importing "machine" package (TinyGo hardware abstraction)
func (d *TinyGoDetector) Detect(dir string) bool {
	hasGoMod := fileExists(filepath.Join(dir, "go.mod"))
	if !hasGoMod {
		return false
	}

	// Check for TinyGo dependencies in go.mod
	hasTinyGoDeps, _ := d.hasTinyGoDependencies(filepath.Join(dir, "go.mod"))
	if hasTinyGoDeps {
		return true
	}

	// Fallback: check for machine package import in source files
	return d.hasMachineImport(dir)
}

// hasTinyGoDependencies checks if go.mod contains TinyGo-related dependencies
func (d *TinyGoDetector) hasTinyGoDependencies(goModPath string) (bool, error) {
	f, err := os.Open(goModPath)
	if err != nil {
		return false, err
	}
	defer f.Close()

	tinygoDeps := []string{
		"tinygo.org/x/drivers",
		"tinygo.org/x/tinygl-font",
		"tinygo.org/x/adapters",
		"tinygo.org/x/console",
	}

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		for _, dep := range tinygoDeps {
			if strings.Contains(line, dep) {
				return true, nil
			}
		}
	}
	return false, scanner.Err()
}

// hasMachineImport checks if any .go file imports "machine" package
func (d *TinyGoDetector) hasMachineImport(dir string) bool {
	// Search for .go files (excluding test files for now)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}

		filePath := filepath.Join(dir, entry.Name())
		if d.checkFileForMachineImport(filePath) {
			return true
		}
	}

	return false
}

// checkFileForMachineImport checks a single file for machine import
func (d *TinyGoDetector) checkFileForMachineImport(filePath string) bool {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return false
	}

	// Simple string matching for machine import in various forms:
	// import "machine"
	// import `machine`
	// import machine " ..."
	// import . "machine"
	// import m "machine"
	// import (
	//     "machine"
	//     m "machine"
	//     . "machine"
	// )
	strContent := string(content)

	// Look for import statement followed by machine package reference
	patterns := []string{
		"\"machine\"",
		"`machine`",
		"machine\",", // for cases like m "machine"
		"machine\"",  // for cases like machine "..."
	}

	for _, pattern := range patterns {
		if strings.Contains(strContent, pattern) {
			// Verify it's actually an import statement by checking nearby context
			idx := strings.Index(strContent, pattern)
			if idx > 0 {
				// Check if "import" appears before this pattern
				beforeImport := strContent[max(0, idx-100):idx]
				if strings.Contains(beforeImport, "import") {
					return true
				}
			}
		}
	}

	return false
}

// FindBuildDir locates TinyGo build output
// TinyGo outputs to current directory (no target/ subdirectory like Rust)
func (d *TinyGoDetector) FindBuildDir(dir string) (string, error) {
	// TinyGo builds output to the project directory itself
	// Return the absolute path of the project directory
	absPath, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}

	// Verify it's a valid directory
	if dirExists(absPath) {
		return absPath, nil
	}

	return "", os.ErrNotExist
}

// GetArtifacts returns the path to the TinyGo build output.
//
// TinyGo writes its output wherever the user pointed -o: commonly the
// project root (default `tinygo build`) or a build/ subdirectory
// (`tinygo build -o build/app.elf`). Both are scanned, plus one level of
// nesting under build/, shallowest first.
//
// A valid ESP boot image .bin (the output of `tinygo build -o out.bin`,
// magic 0xE9 with a known TinyGo chip_id) is preferred over an .elf: it is
// the exact image `tinygo flash` writes at 0x0 and needs no conversion.
// When an .elf with the same basename is NEWER than the .bin, the .bin is
// stale and the .elf is returned instead — the flash path converts it with
// the TinyGo-aware converter, which reproduces the .bin byte-for-byte.
func (d *TinyGoDetector) GetArtifacts(buildDir string) (*BuildArtifacts, error) {
	artifacts := &BuildArtifacts{
		BuildDir: buildDir,
	}

	dirs := d.candidateDirs(buildDir)

	var elfs, bins []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			p := filepath.Join(dir, entry.Name())
			switch {
			case strings.HasSuffix(entry.Name(), ".elf") && isELFFileAtPath(p):
				elfs = append(elfs, p)
			case strings.HasSuffix(entry.Name(), ".bin") && isTinyGoImageFile(p):
				bins = append(bins, p)
			case !strings.Contains(entry.Name(), ".") && isELFFileAtPath(p):
				// Extension-less output: `tinygo build` without -o writes
				// an ELF named after the module.
				elfs = append(elfs, p)
			}
		}
	}

	moduleName := d.extractModuleName(filepath.Join(buildDir, "go.mod"))

	// Prefer a module-name match, then the first candidate in shallowest-
	// directory order.
	pick := func(cands []string) string {
		if moduleName != "" {
			for _, p := range cands {
				if strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)) == moduleName {
					return p
				}
			}
		}
		if len(cands) > 0 {
			return cands[0]
		}
		return ""
	}

	// A fresh .bin wins over its .elf sibling; a stale one loses.
	if b := pick(bins); b != "" {
		if sibling := elfSiblingFor(elfs, b); sibling == "" || !older(b, sibling) {
			artifacts.App = b
			return artifacts, nil
		}
	}
	// No (fresh) .bin: fall back to the ELF; the flash path converts it.
	if e := pick(elfs); e != "" {
		artifacts.App = e
		return artifacts, nil
	}

	return artifacts, nil
}

// candidateDirs returns the directories GetArtifacts scans, shallowest
// first: the project root, then build/ and its immediate subdirectories.
func (d *TinyGoDetector) candidateDirs(buildDir string) []string {
	dirs := []string{buildDir}
	sub := filepath.Join(buildDir, "build")
	if dirExists(sub) {
		dirs = append(dirs, sub)
		if entries, err := os.ReadDir(sub); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					if p := filepath.Join(sub, e.Name()); dirExists(p) {
						dirs = append(dirs, p)
					}
				}
			}
		}
	}
	return dirs
}

// elfSiblingFor returns the .elf with the same basename as binPath, or "".
func elfSiblingFor(elfs []string, binPath string) string {
	base := strings.TrimSuffix(filepath.Base(binPath), ".bin")
	for _, p := range elfs {
		if strings.TrimSuffix(filepath.Base(p), ".elf") == base {
			return p
		}
	}
	return ""
}

// older reports whether path a is strictly older than path b (by mtime).
func older(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return ai.ModTime().Before(bi.ModTime())
}

// isELFFileAtPath reports whether the file at path starts with the ELF
// magic. (Named differently from wasm.go's isELFFile([]byte) — both compile
// into the js/wasm build, where the byte-slice variant is used by the
// virtual-FS scanners.)
func isELFFileAtPath(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := f.Read(magic[:]); err != nil {
		return false
	}
	return magic[0] == 0x7F && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
}

// isTinyGoImageFile reports whether path is an ESP boot image with a known
// TinyGo chip_id: magic 0xE9 at offset 0 and the chip_id field (bytes
// 12..14, little-endian) one of the TinyGo targets (esp32=0, c3=5, s3=9,
// c6=13, h2=16, p4=18). This filters out unrelated .bin files while
// accepting everything `tinygo build -o out.bin` produces.
func isTinyGoImageFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var head [14]byte
	if _, err := f.Read(head[:]); err != nil {
		return false
	}
	if head[0] != 0xE9 {
		return false
	}
	chipID := uint16(head[12]) | uint16(head[13])<<8
	switch chipID {
	case 0x0000, 0x0005, 0x0009, 0x000d, 0x0010, 0x0012:
		return true
	}
	return false
}

// extractModuleName reads the module name from go.mod
func (d *TinyGoDetector) extractModuleName(goModPath string) string {
	f, err := os.Open(goModPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "module ") {
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				// Return last path component of module name
				modulePath := parts[1]
				slashes := strings.Split(modulePath, "/")
				return slashes[len(slashes)-1]
			}
		}
	}
	return ""
}

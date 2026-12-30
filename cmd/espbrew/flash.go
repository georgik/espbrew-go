package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/cluster"
	"github.com/georgik/espbrew-go/internal/config"
	flashlib "github.com/georgik/espbrew-go/internal/flash"
	"github.com/georgik/espbrew-go/internal/inventory"
	"github.com/georgik/espbrew-go/internal/project"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

var flashCmd = &cobra.Command{
	Use:   "flash <firmware.bin>",
	Short: "Flash firmware to ESP device",
	RunE:  runFlash,
}

var flashOpts struct {
	clusterURL      string
	configPath      string // espbrew.toml path; client mode: flash network devices from it
	deviceID        string // Device selection by ID, alias, or MAC
	port            string
	baud            int
	offset          int
	preset          string
	chip            string
	chipRev         string // target chip revision (e.g. "3.1" or "301"); selects the ESP32-P4 bootloader variant
	flashMode       string
	flashFreq       string
	flashSize       string
	erase           bool // Enable erase before flash (default: false)
	eraseAll        bool
	noCompress      bool
	resetMode       string
	monitorAfter    bool
	monitorBaud     int
	monitorNoRaw    bool
	monitorDuration int
	monitorReset    bool
	// Hash-based flash optimization
	skipHashCheck bool // Skip hash check (disable optimization)
	// Multi-image mode
	bootloader string
	partitions string
	app        string
	// Data partition image (ESP32-S31): flashed once at the data partition
	// offset so firmware iterations do not re-bake auxiliary data.
	data string
	// ESP-IDF integration
	buildDir string
	// Project detection
	noDetect bool
	// dryRun resolves the flash plan (project detection included) and prints
	// it without touching any device.
	dryRun bool
	// local forces local flashing, overriding --cluster / ESPBREW_CLUSTER.
	local bool
	// Device filtering
	filterBoardModel string   // Filter by board model (e.g., "ESP32-S3-BOX")
	filterTags       []string // Filter by tags (all must match)
	filterChip       string   // Filter by chip type (e.g., "ESP32-S3")
	filterAlias      string   // Filter by alias (e.g., "production-esp1")
	// Auto-retry: number of flash attempts on failure. A UART-bridge board
	// (CH340/CH9102/CP210x) can cascade into a stuck-SPI state at high baud;
	// each new attempt runs its own reset cycle, which clears the hang.
	flashRetries int
	// singleAttempt forces exactly one flash attempt (disables auto-retry).
	// Useful when diagnosing where a flash fails, so the tool does not spin up
	// another flashing process after the first failure.
	singleAttempt bool
}

func init() {
	flashCmd.Flags().StringVar(&flashOpts.clusterURL, "cluster", os.Getenv("ESPBREW_CLUSTER"), "Cluster URL for remote flashing (empty = local; default from ESPBREW_CLUSTER env)")
	flashCmd.Flags().BoolVar(&flashOpts.local, "local", false, "Force local flashing, ignoring --cluster and ESPBREW_CLUSTER")
	flashCmd.Flags().BoolVar(&flashOpts.dryRun, "dry-run", false, "Resolve and print the flash plan (project detection included) without flashing anything")
	flashCmd.Flags().StringVar(&flashOpts.configPath, "config", "", "espbrew.toml path; when set, flash the network devices (http(s) endpoint) matching --filter-*, instead of a local device")
	flashCmd.Flags().StringVar(&flashOpts.deviceID, "device", "", "Device selection by ID, alias, or MAC (from inventory)")
	flashCmd.Flags().StringVarP(&flashOpts.port, "port", "p", "", "Serial port (auto-detect if empty)")
	flashCmd.Flags().IntVar(&flashOpts.baud, "baud", 460800, "Flash baud rate")
	flashCmd.Flags().IntVar(&flashOpts.flashRetries, "flash-retries", 3, "Number of flash attempts on failure (a reset cycle clears the UART-bridge cascade)")
	flashCmd.Flags().BoolVar(&flashOpts.singleAttempt, "single-attempt", false, "Make only one flash attempt (disables auto-retry) — useful to see exactly where a flash fails")
	flashCmd.Flags().IntVar(&flashOpts.offset, "offset", 0, "Flash offset (default 0x0, ignored with --preset)")
	flashCmd.Flags().StringVar(&flashOpts.preset, "preset", "app", "Offset preset: bootloader, partitions, app")
	flashCmd.Flags().StringVar(&flashOpts.chip, "chip", "auto", "Chip type (auto, esp8266, esp32, esp32s2, esp32s3, esp32c3, esp32c6, esp32h2, esp32p4)")
	flashCmd.Flags().StringVar(&flashOpts.chipRev, "chip-rev", "", "Target chip revision, e.g. 3.1 or 301 (ESP32-P4: >=3.0 selects the v3 bootloader variant; default 3.0)")
	flashCmd.Flags().StringVar(&flashOpts.flashMode, "fm", "keep", "Flash mode (keep, qio, qout, dio, dout)")
	flashCmd.Flags().StringVar(&flashOpts.flashFreq, "ff", "keep", "Flash frequency (keep, 80m, 40m, 26m, 20m)")
	flashCmd.Flags().StringVar(&flashOpts.flashSize, "fs", "keep", "Flash size for generated images: partition table + image/bootloader headers (keep, 1MB, 2MB, 4MB, 8MB, 16MB, 32MB, 64MB, 128MB). Defaults to CONFIG_ESPTOOLPY_FLASHSIZE from flash_args/sdkconfig, or the chip default (4MB) with a warning")
	flashCmd.Flags().StringVar(&verifyImagesOpts.mode, "verify-images", "error", "Pre-flash image validation (error: fail on invalid ESP image, warn: log and flash anyway, off: skip)")
	flashCmd.Flags().BoolVar(&flashOpts.erase, "erase", false, "Enable erase before flash (default: false)")
	flashCmd.Flags().BoolVar(&flashOpts.eraseAll, "erase-all", false, "Erase entire flash before writing")
	flashCmd.Flags().BoolVar(&flashOpts.noCompress, "no-compress", false, "Disable compression")
	flashCmd.Flags().StringVar(&flashOpts.resetMode, "reset", "default", "Reset mode (default, no-reset, usb-jtag, auto)")
	flashCmd.Flags().BoolVarP(&flashOpts.monitorAfter, "monitor", "m", false, "Enter monitor mode after flashing")
	flashCmd.Flags().IntVar(&flashOpts.monitorBaud, "monitor-baud", 115200, "Monitor baud rate")
	flashCmd.Flags().BoolVar(&flashOpts.monitorNoRaw, "monitor-no-raw", false, "Skip raw terminal in monitor (for testing)")
	flashCmd.Flags().IntVar(&flashOpts.monitorDuration, "monitor-duration", 0, "Monitor duration in seconds (0=no limit)")
	flashCmd.Flags().BoolVar(&flashOpts.monitorReset, "monitor-reset", false, "Reset device before monitoring")
	// Hash-based flash optimization
	flashCmd.Flags().BoolVar(&flashOpts.skipHashCheck, "skip-hash-check", false, "Skip hash-based flash detection optimization (enabled by default)")
	// Multi-image mode flags
	flashCmd.Flags().StringVar(&flashOpts.bootloader, "bootloader", "", "Bootloader .bin file (multi-image mode)")
	flashCmd.Flags().StringVar(&flashOpts.partitions, "partitions", "", "Partition table .bin file (multi-image mode)")
	flashCmd.Flags().StringVar(&flashOpts.app, "app", "", "Application .bin file (multi-image mode)")
	flashCmd.Flags().StringVar(&flashOpts.data, "data", "", "Data-partition .bin image; flashed once at the ESP32-S31 data partition offset (0x400000) so firmware iterations skip re-baking auxiliary data")
	// ESP-IDF integration
	flashCmd.Flags().StringVar(&flashOpts.buildDir, "build-dir", "", "ESP-IDF build directory (reads flash_args)")
	// Project detection
	flashCmd.Flags().BoolVar(&flashOpts.noDetect, "no-detect", false, "Disable automatic project detection")
	// Device filtering
	flashCmd.Flags().StringVar(&flashOpts.filterBoardModel, "filter-board", "", "Filter devices by board model (e.g., ESP32-S3-BOX)")
	flashCmd.Flags().StringSliceVar(&flashOpts.filterTags, "filter-tag", []string{}, "Filter devices by tags (can be specified multiple times, all must match)")
	flashCmd.Flags().StringVar(&flashOpts.filterChip, "filter-chip", "", "Filter devices by chip type (e.g., ESP32-S3)")
	flashCmd.Flags().StringVar(&flashOpts.filterAlias, "filter-alias", "", "Filter devices by alias (e.g., production-esp1)")

	rootCmd.AddCommand(flashCmd)
}

var projectRegistry = func() *project.Registry {
	r := project.NewRegistry()
	r.Register(&project.ESPIDFDetector{})
	r.Register(&project.RustESPDetector{})
	r.Register(&project.TinyGoDetector{})
	return r
}()

// detectedExtraFiles holds partition images discovered during autodetection that are
// beyond the standard bootloader/partitions/app trio (e.g. a custom FAT storage
// partition). They are flashed after the standard images in runFlashRemoteMultiImage.
var detectedExtraFiles []project.ExtraFile

// detectedFlashFiles is the authoritative, ordered flash plan discovered from the
// build's flash_args (bootloader/partitions/app + any extra partitions), each with
// its real flash offset. When non-empty it drives runFlashRemoteMultiImage so every
// image lands at its true partition offset rather than a preset one.
var detectedFlashFiles []project.FlashFile

// detectedChip holds the ESP chip discovered during project autodetection. It is
// used to convert the detected ELF into the correct ESP-IDF image format when
// flashing locally (see resolveFlashChip). Zero means "unknown", in which case
// the flasher falls back to its default behavior.
var detectedChip chips.Chip

// detectedProjectType holds the project type discovered during autodetection
// (bare `espbrew flash`) or, for explicit firmware arguments, via a lightweight
// type-only detection of the working directory. The TinyGo flash path branches
// on it: a TinyGo app is a single image flashed at 0x0 (no bootloader, no
// partition table), converted with the TinyGo-aware converter when the
// artifact is an ELF.
var detectedProjectType project.ProjectType

// detectedRustPartAndApp is set during project autodetection when the discovered
// project is a Rust no_std ESP project (esp-hal). Such projects ship a single
// standalone app ELF that runs under the target's *existing* 2nd-stage
// bootloader, but the chip still needs a *correct* partition table (4 MB for
// the S3-BOX-3) to boot. We therefore flash the partition table + app together
// at the partition offset, reusing the target's existing bootloader rather than
// merging a generic esp-download bootloader + partition table (which the target's
// bootloader is not guaranteed to be compatible with). This fixes the
// "partition 2 invalid - size 0xfa0000 exceeds flash chip size 0x400000" boot
// error on the S3-BOX-3 (whose stale 16 MB partition table is re-flashed as a
// correct 4 MB one) while leaving the known-good bootloader untouched.
var detectedRustPartAndApp bool

// detectedDiagram holds the project's Wokwi diagram.json (board + peripherals)
// discovered during project autodetection. When flashing a Wokwi board it is
// sent to the leader so the simulation uses the board-specific diagram instead
// of the device default. Empty means "no diagram.json found" (or a non-Wokwi
// flash), in which case the leader uses the device default.
var detectedDiagram string

func runFlash(cmd *cobra.Command, args []string) error {
	// Capture whether --fs was explicitly set before anything can overwrite
	// flashOpts.flashSize (flash_args parsing fills it from
	// CONFIG_ESPTOOLPY_FLASHSIZE); resolveFlashSizeMB relies on this to tell an
	// explicit user choice from a project-declared one.
	fsFlagExplicit = cmd.Flags().Changed("fs") && flashOpts.flashSize != "keep"

	// --local forces the local path even when ESPBREW_CLUSTER is exported:
	// the env var is folded into the --cluster default at command-construction
	// time, so without this the only escape hatch was the (undocumented)
	// `--cluster ""`.
	if flashOpts.local {
		flashOpts.clusterURL = ""
	}

	// Interrupt-aware context for the whole command: SIGINT/SIGTERM cancels
	// the local flash path at its next cancellation check so deferred cleanup
	// (flasher.Close) releases the serial port instead of leaving it wedged
	// (wiki/espbrew-local-flash-hang.md).
	flashInterruptCtx, stopInterrupts = interruptContext()
	defer stopInterrupts()

	// Announce which mode the command will run in, and where the cluster URL
	// came from, so a bare `espbrew flash` on a machine with ESPBREW_CLUSTER
	// exported does not silently route through a cluster.
	announceFlashMode(cmd)

	// Dry-run: resolve the flash plan and print it, touching no device.
	if flashOpts.dryRun {
		return runFlashDryRun(args)
	}

	// Client mode (flash network devices from espbrew.toml) is checked before
	// --cluster: --cluster may already be populated from the ESPBREW_CLUSTER
	// environment variable, and an explicit --config must take precedence so a
	// user can drive a board over IP even when a cluster is configured.
	if flashOpts.configPath != "" {
		return runFlashFromConfig(args)
	}
	if flashOpts.clusterURL != "" {
		if err := runFlashRemote(args); err != nil {
			return explainClusterError(flashOpts.clusterURL, err)
		}
		return nil
	}
	return runFlashLocal(args)
}

// flashInterruptCtx is the SIGINT/SIGTERM-aware context for the current flash
// command, set by runFlash. Local flash operations use it so an interrupted
// flash aborts cleanly and releases the serial port.
var flashInterruptCtx context.Context

// stopInterrupts tears down the interrupt handler installed by runFlash.
var stopInterrupts func()

// flashCtx returns the interrupt-aware context for local flash operations,
// falling back to context.Background() when runFlash did not set one (e.g.
// direct calls from tests).
func flashCtx() context.Context {
	if flashInterruptCtx != nil {
		return flashInterruptCtx
	}
	return context.Background()
}

// announceFlashMode logs the mode a flash command will run in. Naming the
// *source* of a non-empty cluster URL ("--cluster" vs "ESPBREW_CLUSTER env")
// tells the user which knob to turn.
func announceFlashMode(cmd *cobra.Command) {
	switch {
	case flashOpts.configPath != "":
		log.Info().
			Str("mode", "config").
			Str("config", config.ResolveConfigPath(flashOpts.configPath)).
			Msg("Flash mode: network devices from espbrew.toml")
	case flashOpts.local:
		log.Info().Msg("Flash mode: local (--local; ESPBREW_CLUSTER ignored)")
	case flashOpts.clusterURL != "":
		source := "ESPBREW_CLUSTER env"
		if cmd != nil && cmd.Flags().Changed("cluster") {
			source = "--cluster flag"
		}
		log.Info().
			Str("mode", "cluster").
			Str("url", flashOpts.clusterURL).
			Str("source", source).
			Msg("Flash mode: cluster")
	default:
		log.Info().Msg("Flash mode: local (no --cluster, ESPBREW_CLUSTER unset)")
	}
}

// explainClusterError decorates a failed remote-flash attempt with the reason
// and the way out, when the failure looks like an unreachable cluster. A bare
// "max retries exceeded: ... context deadline exceeded" reads as "espbrew is
// broken"; the user needs to know a cluster was targeted, that the URL may
// come from ESPBREW_CLUSTER, and how to flash locally instead.
func explainClusterError(clusterURL string, err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	var retryErr *cluster.RetryableError
	if !errors.As(err, &urlErr) && !errors.As(err, &retryErr) {
		// Not a connectivity failure (e.g. a flash error reported by the
		// cluster): leave it untouched.
		return err
	}
	hint := fmt.Errorf("cluster %s is not reachable (%w)\n"+
		"  - to flash a board on this machine instead: espbrew flash --local (or --cluster \"\")\n"+
		"  - if the URL came from ESPBREW_CLUSTER, unset it or point it at a running node",
		clusterURL, err)
	return hint
}

// runFlashDryRun resolves the flash plan (running project autodetection) and
// prints it without writing to any device. This is the debugging aid for
// "why did it flash the wrong image": it shows exactly what detection decided.
func runFlashDryRun(args []string) error {
	detectAndPopulate(args)

	fmt.Printf("Target:    %s\n", dryRunTarget())
	if flashOpts.chip != "auto" {
		fmt.Printf("Chip:      %s (from --chip)\n", flashOpts.chip)
	} else if detectedChip != 0 {
		fmt.Printf("Chip:      %s (auto-detected from project)\n", detectedChip.String())
	} else {
		fmt.Printf("Chip:      auto (resolved at flash time)\n")
	}

	fmt.Println("Plan:")
	printed := false
	if len(detectedFlashFiles) > 0 {
		for _, f := range detectedFlashFiles {
			fmt.Printf("  0x%05x  %s\n", f.Offset, f.Path)
			printed = true
		}
	} else {
		if flashOpts.bootloader != "" {
			fmt.Printf("  (preset)  %s\n", flashOpts.bootloader)
			printed = true
		}
		if flashOpts.partitions != "" {
			fmt.Printf("  (preset)  %s\n", flashOpts.partitions)
			printed = true
		}
		if flashOpts.app != "" {
			if detectedProjectType == project.ProjectTypeTinyGo {
				fmt.Printf("  0x00000  %s (TinyGo single image)\n", flashOpts.app)
			} else {
				fmt.Printf("  (preset)  %s\n", flashOpts.app)
			}
			printed = true
		}
		for _, a := range args {
			if detectedProjectType == project.ProjectTypeTinyGo {
				fmt.Printf("  0x00000  %s (TinyGo single image)\n", a)
			} else {
				fmt.Printf("  (preset)  %s\n", a)
			}
			printed = true
		}
	}
	if !printed {
		fmt.Println("  (nothing resolved — no project detected, no build directory, and no firmware given)")
	}
	if detectedRustPartAndApp {
		fmt.Println("Note:      Rust no_std project — partition table + app only, existing bootloader kept")
	}
	if detectedProjectType == project.ProjectTypeTinyGo {
		fmt.Println("Note:      TinyGo project — single image at 0x0, ROM-loaded (no bootloader/partition table)")
	}
	return nil
}

// dryRunTarget describes where a flash would go, for --dry-run output.
func dryRunTarget() string {
	switch {
	case flashOpts.configPath != "":
		return fmt.Sprintf("network devices from %s", config.ResolveConfigPath(flashOpts.configPath))
	case flashOpts.local:
		return "local (--local)"
	case flashOpts.clusterURL != "":
		return fmt.Sprintf("cluster %s", flashOpts.clusterURL)
	default:
		return "local (no board attached)"
	}
}

// runFlashFromConfig is the client mode: it reads espbrew.toml, selects the
// network devices (endpoints) matching the filter, and flashes each one over
// the network. Each network device's endpoint becomes the cluster URL, so the
// shared remote-flash machinery (project autodetect, ELF conversion, device
// selection, progress) runs unchanged against the remote board. This lets a
// client drive a board that is not registered on a leader — you just point
// espbrew.toml at it, e.g.:
//
//	espbrew flash --config espbrew.toml --filter-tag s3-box-3 firmware.bin
func runFlashFromConfig(args []string) error {
	f := networkDeviceFilter{
		boardModel: flashOpts.filterBoardModel,
		chipType:   flashOpts.filterChip,
		alias:      flashOpts.filterAlias,
		tags:       flashOpts.filterTags,
	}

	netDevices, err := resolveNetworkDevices(flashOpts.configPath, f)
	if err != nil {
		return err
	}
	if len(netDevices) == 0 {
		return fmt.Errorf("no network devices in %s match the filter (use --filter-board/--filter-tag/--filter-chip/--filter-alias)",
			config.ResolveConfigPath(flashOpts.configPath))
	}

	// Tags/alias/chip in espbrew.toml select the endpoint (the board on the
	// network). The remote board's own selection is independent, so clear the
	// filters before driving the endpoint: the endpoint is expected to host the
	// target we want, and runFlashRemote then picks its first available device.
	savedTags, savedAlias, savedChip, savedBoard := flashOpts.filterTags, flashOpts.filterAlias, flashOpts.filterChip, flashOpts.filterBoardModel
	flashOpts.filterTags, flashOpts.filterAlias, flashOpts.filterChip, flashOpts.filterBoardModel = nil, "", "", ""
	defer func() {
		flashOpts.filterTags, flashOpts.filterAlias, flashOpts.filterChip, flashOpts.filterBoardModel = savedTags, savedAlias, savedChip, savedBoard
	}()

	var firstErr error
	for i := range netDevices {
		d := netDevices[i]
		endpoint, ok := d.NetworkBaseURL()
		if !ok {
			continue
		}
		log.Info().
			Str("endpoint", endpoint).
			Str("alias", d.Alias).
			Msg("Flashing network device")

		// Per-device flash_size property (espbrew.toml): the board's real SPI
		// flash size, used when generating partition tables / image headers for
		// this endpoint's target so they never exceed the chip. The --fs flag
		// takes precedence (see resolveFlashSizeMB). Reset per device so one
		// device's property does not leak into the next.
		deviceFlashSizeMB = 0
		if d.FlashSize != "" {
			mb, ok := parseFlashSizeMB(d.FlashSize)
			if !ok {
				log.Warn().
					Str("flash_size", d.FlashSize).
					Str("device", d.Alias).
					Msg("Unparseable flash_size in espbrew.toml; ignoring (use 1MB, 2MB, 4MB, 8MB, 16MB, 32MB, 64MB or 128MB)")
			} else {
				deviceFlashSizeMB = mb
			}
		}

		prevCluster := flashOpts.clusterURL
		flashOpts.clusterURL = endpoint
		err := runFlashRemote(args)
		flashOpts.clusterURL = prevCluster

		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// detectAndPopulate runs project autodetection in the current working directory
// and, when a known ESP project is found, populates the flash options with the
// discovered build artifacts (overriding only flags the user did not set
// explicitly). It is shared by both the local and remote flash paths so a bare
// `espbrew flash` behaves identically whether or not --cluster is given.
//
// It is a no-op unless every firmware source is empty (no positional arg, no
// --bootloader/--partitions/--app, no --build-dir) and autodetection has not
// been disabled with --no-detect. The discovered flash plan and extra
// partitions are recorded in the package-level globals so the remote
// multi-image path can flash each image at its real partition offset.
func detectAndPopulate(args []string) {
	if flashOpts.noDetect ||
		flashOpts.buildDir != "" {
		return
	}
	if len(args) > 0 {
		// Explicit firmware path: there are no artifacts to populate, but
		// the project type still matters — a TinyGo artifact is the complete
		// image for flash offset 0x0, not an app image at the preset offset.
		detectProjectTypeForExplicitArgs(args)
		return
	}
	// NOTE: explicit --bootloader/--partitions/--app do NOT disable detection.
	// The multi-image path still needs the detected project type (Rust vs
	// ESP-IDF), the detected chip (bootloader offset, e.g. ESP32-S31 = 0x2000)
	// and the auto-populated app when only some images are given explicitly.
	// Populate* only fills in options that were NOT set explicitly.

	cwd, err := os.Getwd()
	if err != nil {
		return
	}

	projType, detector := projectRegistry.Detect(cwd)
	if projType == project.ProjectTypeNone {
		return
	}
	detectedProjectType = projType
	log.Info().Str("type", string(projType)).Str("dir", cwd).Msg("Auto-detected project")

	// Rust no_std projects are standalone app images (like `espflash flash`
	// treats them): flash them app-only at the app offset, relying on the
	// target's existing bootloader + partition table. ESP-IDF / TinyGo projects
	// ship their own bootloader + partition table, so they keep the full-image
	// (merged) path below.
	detectedRustPartAndApp = (projType == project.ProjectTypeRustESP)
	if detectedRustPartAndApp {
		log.Info().Msg("Rust no_std project: will flash partition table + app (preserve existing bootloader)")
	}

	// Identify the chip so the detected ELF is converted to the correct
	// ESP-IDF image format when flashing locally. This mirrors what the
	// cluster's espflash does when it auto-detects the board. An explicit
	// --chip override takes precedence, so only auto-detect in that case.
	if flashOpts.chip == "auto" {
		if chip := detectChipFromProject(cwd, projType); chip != 0 {
			detectedChip = chip
		} else if projType == project.ProjectTypeESPIDF {
			// ESP-IDF projects declare their target in sdkconfig. Without it
			// ChipType stays ChipAuto and the espflash layer picks the
			// UART-bridge reset strategy, which cannot reliably latch a native
			// USB-JTAG board (ESP32-C3/S3/...) into download mode — the chip
			// then never answers sync and the flash stalls.
			if chip := detectChipFromIDFProject(cwd); chip != 0 {
				detectedChip = chip
			}
		}
		if detectedChip != 0 {
			log.Info().Str("chip", detectedChip.String()).Msg("Auto-detected chip from project")
		}
	}

	buildDir, err := detector.FindBuildDir(cwd)
	if err != nil {
		log.Debug().Err(err).Str("dir", cwd).Msg("Could not locate build directory")
		return
	}
	log.Debug().Str("build_dir", buildDir).Msg("Found build directory")

	artifacts, err := detector.GetArtifacts(buildDir)
	if err != nil {
		log.Debug().Err(err).Str("build_dir", buildDir).Msg("Could not read build artifacts")
		return
	}

	// Populate flashOpts from detected artifacts (only if not explicitly set).
	if flashOpts.app == "" && artifacts.App != "" {
		flashOpts.app = artifacts.App
		log.Info().Str("app", artifacts.App).Msg("Auto-populated app from detected project")
	}

	// TinyGo projects: infer the chip from the build artifact so the
	// TinyGo-aware converter and the chip-aware port selection both know
	// the target. An ELF carries the chip in its machine type and
	// linker-placed section addresses; a .bin in its image-header chip_id.
	if projType == project.ProjectTypeTinyGo && flashOpts.chip == "auto" && detectedChip == 0 {
		if chip := detectChipFromTinyGoArtifact(flashOpts.app); chip != 0 {
			detectedChip = chip
			log.Info().Str("chip", chip.String()).Msg("Auto-detected chip from TinyGo artifact")
		} else {
			log.Warn().Msg("Could not infer chip from TinyGo artifact; pass --chip to disambiguate on a multi-board rig")
		}
	}
	if flashOpts.bootloader == "" && artifacts.Bootloader != "" {
		flashOpts.bootloader = artifacts.Bootloader
	}
	if flashOpts.partitions == "" && artifacts.Partitions != "" {
		flashOpts.partitions = artifacts.Partitions
	}

	// Capture any extra partition images (beyond bootloader/partitions/app)
	// so runFlashRemoteMultiImage can flash them too.
	detectedExtraFiles = append([]project.ExtraFile(nil), artifacts.ExtraFiles...)

	// Capture the authoritative flash plan (all images + offsets) so
	// runFlashRemoteMultiImage flashes each at its real partition offset.
	detectedFlashFiles = append([]project.FlashFile(nil), artifacts.FlashFiles...)

	// Capture the project's Wokwi diagram.json (board + peripherals) so a
	// board-specific diagram is used for the Wokwi simulation instead of the
	// device default. The file lives at the project root; it is optional, so a
	// missing file simply leaves detectedDiagram empty.
	if diagram, err := os.ReadFile(filepath.Join(cwd, "diagram.json")); err == nil {
		detectedDiagram = string(diagram)
		log.Debug().Str("device", "wokwi").Msg("Auto-detected Wokwi diagram.json")
	}

	log.Debug().
		Str("bootloader", flashOpts.bootloader).
		Str("partitions", flashOpts.partitions).
		Str("app", flashOpts.app).
		Int("extra_partitions", len(detectedExtraFiles)).
		Int("flash_files", len(detectedFlashFiles)).
		Msg("Auto-populated flash paths")
}

// detectChipFromProject identifies the ESP chip from a detected project so the
// local flasher can convert the ELF into the correct image format. For Rust ESP
// projects the chip is named explicitly in the esp-hal dependency features in
// Cargo.toml (e.g. "esp32c3"); that is the authoritative signal and avoids
// flashing a C3 binary as an S3 (or vice-versa). It returns 0 when the chip
// cannot be determined, letting the flasher fall back to its default.
// detectProjectTypeForExplicitArgs records the working directory's project
// type when the user passed an explicit firmware path (detectAndPopulate
// returns early in that case, so the full autodetection never runs). Only
// the type is detected — no artifacts are populated. For TinyGo projects the
// chip is also inferred from the explicit artifact itself (ELF machine type /
// .bin header chip_id): without it the flasher runs ChipAuto + ResetAuto,
// whose bridge-reset dance a native USB-JTAG board does not answer, and
// chip-aware port selection cannot pick the right board on a multi-board rig.
func detectProjectTypeForExplicitArgs(args []string) {
	if flashOpts.noDetect || detectedProjectType != project.ProjectTypeNone {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	projType, _ := projectRegistry.Detect(cwd)
	detectedProjectType = projType
	if projType != project.ProjectTypeTinyGo {
		return
	}
	log.Info().Msg("Working directory is a TinyGo project: firmware will be flashed as a single image at 0x0")
	if flashOpts.chip == "auto" && detectedChip == 0 && len(args) > 0 {
		if chip := detectChipFromTinyGoArtifact(args[0]); chip != 0 {
			detectedChip = chip
			log.Info().Str("chip", chip.String()).Msg("Auto-detected chip from TinyGo artifact")
		}
	}
}

// detectChipFromTinyGoArtifact infers the chip from a TinyGo build artifact:
// an ELF via its machine type and linker-placed section addresses, a .bin
// via the chip_id field of its image header. Returns 0 when the chip cannot
// be determined (missing artifact, or not a TinyGo output).
func detectChipFromTinyGoArtifact(path string) chips.Chip {
	if path == "" {
		return 0
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	if flashlib.DetectFileType(data) == flashlib.FileTypeELF {
		if chip, err := flashlib.DetectTinyGoChip(data); err == nil {
			return chip
		}
		return 0
	}
	return flashlib.TinyGoChipFromBin(data)
}

// detectChipFromIDFProject reads CONFIG_IDF_TARGET from an ESP-IDF project's
// sdkconfig (falling back to sdkconfig.defaults) and maps it to a chips.Chip.
// sdkconfig lines look like CONFIG_IDF_TARGET="esp32c3"; the value is quoted
// and may use the lowercase IDF target name, which chips.ParseChip accepts.
// Returns 0 when no usable target is found.
func detectChipFromIDFProject(cwd string) chips.Chip {
	for _, name := range []string{"sdkconfig", "sdkconfig.defaults"} {
		data, err := os.ReadFile(filepath.Join(cwd, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "CONFIG_IDF_TARGET=") {
				continue
			}
			target := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "CONFIG_IDF_TARGET=")), "\"")
			if chip, ok := chips.ParseChip(target); ok {
				return chip
			}
		}
	}
	return 0
}

// deviceFlashSizeMB is the per-device flash-size override from the
// espbrew.toml [[devices]] flash_size property, set by the network-device
// flash path (runFlashFromConfig) before driving each endpoint. 0 means
// "not set".
var deviceFlashSizeMB uint32

// fsFlagExplicit records whether --fs was explicitly set on the command line
// (and to a real value, not "keep"). It is captured at the start of runFlash
// because flash_args parsing later overwrites flashOpts.flashSize from
// CONFIG_ESPTOOLPY_FLASHSIZE, and resolveFlashSizeMB must still know whether
// the size came from the user. It is a plain variable (rather than consulting
// flashCmd.Flags().Changed) to avoid an initialization cycle between the
// command tree and the conversion chain.
var fsFlagExplicit bool

// parseFlashSizeMB parses a flash-size string such as "2MB", "4MB" or "16MB"
// (case-insensitive; a bare number like "2" is accepted as megabytes) and
// returns the size in megabytes. It reports false for anything that is not a
// supported SPI flash size (1, 2, 4, 8, 16, 32, 64, 128 MB).
func parseFlashSizeMB(s string) (uint32, bool) {
	v := strings.TrimSpace(strings.ToLower(s))
	v = strings.TrimSuffix(v, "mb")
	v = strings.TrimSuffix(v, "m")
	mb, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		return 0, false
	}
	switch uint32(mb) {
	case 1, 2, 4, 8, 16, 32, 64, 128:
		return uint32(mb), true
	}
	return 0, false
}

// flashSizeFromSDKConfig reads CONFIG_ESPTOOLPY_FLASHSIZE from an ESP-IDF
// project's sdkconfig (falling back to sdkconfig.defaults) and returns the
// declared flash size in megabytes. Rust no_std projects usually have no
// sdkconfig, but IDF-based ones do, and this is the authoritative declaration
// of the flash size an ESP-IDF build targets. Returns false when no file
// exists or the value is missing/unparseable.
func flashSizeFromSDKConfig(dir string) (uint32, bool) {
	for _, name := range []string{"sdkconfig", "sdkconfig.defaults"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "CONFIG_ESPTOOLPY_FLASHSIZE=") {
				continue
			}
			val := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "CONFIG_ESPTOOLPY_FLASHSIZE=")), "\"")
			if mb, ok := parseFlashSizeMB(val); ok {
				return mb, true
			}
			log.Warn().Str("value", val).Str("file", name).Msg("Unparseable CONFIG_ESPTOOLPY_FLASHSIZE; ignoring")
		}
	}
	return 0, false
}

// resolveFlashSizeMB resolves the target's SPI flash size in megabytes for
// image generation. Resolution order:
//
//  1. the --fs flag (explicit user choice)
//  2. the espbrew.toml [[devices]] flash_size property (network-device mode;
//     the user's explicit statement about the physical board)
//  3. CONFIG_ESPTOOLPY_FLASHSIZE carried in flash_args (ESP-IDF builds)
//  4. CONFIG_ESPTOOLPY_FLASHSIZE from sdkconfig / sdkconfig.defaults
//  5. 0 = chip default (4MB, 16MB on the ESP32-P4), with a warning
//
// The result is passed to the ELF converters, which generate the partition
// table FROM it — so the table can never exceed the declared flash. That is
// the fix for the "partition 2 invalid ... exceeds flash chip size" boot
// abort on sub-4MB targets (e.g. the 2MB ESP32-C3-LCDkit), which the old
// hardcoded 4MB default produced while espbrew reported success.
func resolveFlashSizeMB() (uint32, error) {
	if fsFlagExplicit && flashOpts.flashSize != "keep" {
		mb, ok := parseFlashSizeMB(flashOpts.flashSize)
		if !ok {
			return 0, fmt.Errorf("invalid --fs value %q: use one of 1MB, 2MB, 4MB, 8MB, 16MB, 32MB, 64MB, 128MB", flashOpts.flashSize)
		}
		log.Info().Uint32("flash_size_mb", mb).Str("source", "--fs flag").Msg("Resolved flash size")
		return mb, nil
	}
	if deviceFlashSizeMB != 0 {
		log.Info().Uint32("flash_size_mb", deviceFlashSizeMB).Str("source", "espbrew.toml flash_size").Msg("Resolved flash size")
		return deviceFlashSizeMB, nil
	}
	if flashOpts.flashSize != "keep" {
		mb, ok := parseFlashSizeMB(flashOpts.flashSize)
		if !ok {
			return 0, fmt.Errorf("invalid flash size %q from flash_args: use one of 1MB, 2MB, 4MB, 8MB, 16MB, 32MB, 64MB, 128MB", flashOpts.flashSize)
		}
		log.Info().Uint32("flash_size_mb", mb).Str("source", "flash_args").Msg("Resolved flash size")
		return mb, nil
	}
	if cwd, err := os.Getwd(); err == nil {
		if mb, ok := flashSizeFromSDKConfig(cwd); ok {
			log.Info().Uint32("flash_size_mb", mb).Str("source", "sdkconfig").Msg("Resolved flash size")
			return mb, nil
		}
	}
	log.Warn().Msg("Flash size not specified; assuming the chip default (4MB, 16MB on ESP32-P4). " +
		"If the target's flash differs (e.g. a 2MB ESP32-C3 board), pass --fs 2MB or set flash_size in espbrew.toml")
	return 0, nil
}

func detectChipFromProject(cwd string, projType project.ProjectType) chips.Chip {
	if projType != project.ProjectTypeRustESP {
		return 0
	}

	cargo, err := os.Open(filepath.Join(cwd, "Cargo.toml"))
	if err != nil {
		return 0
	}
	defer cargo.Close()

	scanner := bufio.NewScanner(cargo)
	// Parse the Cargo.toml dependency table. A crate's name is declared on its
	// own line (e.g. `esp-hal = {`) and its `features = [...]` array can appear
	// on the *next* line(s), so matching the crate name and the features on a
	// single line (the old heuristic) misses the common multi-line form:
	//
	//     esp-hal = {
	//         git = "...",
	//         features = ["esp32p4", "unstable"]
	//     }
	//
	// Instead we track the crate currently being declared (the table key on
	// the line that opens a `{` block, or the key of any inline table) and,
	// whenever we see a `features = [...]` line, check its chip names if the
	// open crate is an esp crate.
	var currentCrate string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Update the crate we are currently inside. A line of the form
		// `<key> = {` opens a dependency table; remember `<key>`.
		if key, ok := tableKey(line); ok {
			currentCrate = key
		}

		// A line that closes the table (bare `}`) ends the block.
		if strings.TrimRight(line, " ") == "}" {
			currentCrate = ""
		}

		// If this line carries a features array and the open crate is an esp
		// crate, look for a chip name inside the array.
		if currentCrate != "" && strings.Contains(line, "features") {
			if chip, ok := chipInFeatures(currentCrate, line); ok {
				return chip
			}
		}
	}
	return 0
}

// tableKey returns the left-hand-side key of a TOML table assignment such as
// `esp-hal = {`. It returns ok=false for lines that do not open a table.
func tableKey(line string) (string, bool) {
	// Only lines that assign a table (`key = {`) start a dependency block.
	idx := strings.Index(line, "=")
	if idx <= 0 || idx+1 >= len(line) || line[idx+1] != ' ' {
		return "", false
	}
	// Skip whitespace after `=` to find the `{`.
	rest := line[idx+1:]
	rest = strings.TrimLeft(rest, " \t")
	if len(rest) == 0 || rest[0] != '{' {
		return "", false
	}
	key := strings.TrimSpace(line[:idx])
	// The key must be a bare identifier (no quotes) to be a table name.
	if key == "" || strings.ContainsAny(key, "\"'") {
		return "", false
	}
	return key, true
}

// chipInFeatures reports whether the given features line (inside a dependency
// table for `crate`) names a known ESP chip. It returns ok=false when no chip
// feature is present.
func chipInFeatures(crate, line string) (chips.Chip, bool) {
	// Only esp-family crates carry chip features.
	if !strings.HasPrefix(crate, "esp-") && crate != "esp-hal" {
		return 0, false
	}
	// Extract the first `[...]` array on the line (the features list).
	open := strings.Index(line, "[")
	if open < 0 {
		return 0, false
	}
	close := strings.Index(line[open:], "]")
	if close < 0 {
		return 0, false
	}
	array := line[open : open+close+1]
	for _, name := range []string{
		"esp32c3", "esp32c6", "esp32c2", "esp32c5", "esp32h2",
		"esp32s3", "esp32s2", "esp32", "esp32p4", "esp32s31",
		"esp32h4", "esp32c61",
	} {
		if strings.Contains(array, fmt.Sprintf(`"%s"`, name)) {
			if chip, ok := chips.ParseChip(name); ok {
				return chip, true
			}
		}
	}
	return 0, false
}

// resolveFlashChip picks the chip used to convert a detected ELF into an
// ESP-IDF image. An explicit --chip wins; otherwise the chip discovered during
// project autodetection is used; otherwise it returns 0 and the flasher falls
// back to its default.
func resolveFlashChip() chips.Chip {
	if flashOpts.chip != "" && flashOpts.chip != "auto" {
		if chip, ok := chips.ParseChip(flashOpts.chip); ok {
			return chip
		}
	}
	return detectedChip
}

// resolveFlashRevision returns the target chip revision in IDF's
// major*100+minor form (v3.1 -> 301), used to pick the revision-aware
// ESP32-P4 bootloader variant (rev >= 3.0 -> v3, else v0).
//
// --chip-rev accepts "3.1", "301", "1.3" or "100". When unset, ESP32-P4
// defaults to 300: current P4 boards (Function EV v3.0/v3.1, esp-emu's P4 ROM
// serving v3.0..v3.99) are all rev >= 3.0, and the v0 variant only covers
// rev 1.0-1.99. Other chips ignore the revision entirely.
func resolveFlashRevision(chip chips.Chip) int {
	if flashOpts.chipRev != "" {
		s := flashOpts.chipRev
		var major, minor int
		if _, err := fmt.Sscanf(s, "%d.%d", &major, &minor); err == nil && strings.Contains(s, ".") {
			return major*100 + minor
		}
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
		log.Warn().Str("chip_rev", s).Msg("Unparsable --chip-rev, using default")
	}
	if chip == chips.ChipESP32P4 {
		return 300
	}
	return 0
}

// flashImagePayload is the resolved upload payload for a single flash image. For
// a plain binary it carries the file bytes unchanged; for an ELF it carries the
// compact flash image produced by client-side conversion.
type flashImagePayload struct {
	data      []byte
	name      string
	offset    int
	erase     bool
	converted bool
}

// resolveFlashImage reads an image file and, when it is an ELF, converts it to a
// compact flash image so we upload only the flashable bytes instead of the whole
// ELF (dominated by debug info and symbol tables, and often larger than the
// server's upload-size limit). Conversion runs on the client, not the constrained
// spi-slave S31 server, because the client is the one that knows the project type
// and chip.
func resolveFlashImage(path string) (flashImagePayload, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return flashImagePayload{}, fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	payload := flashImagePayload{data: data, name: filepath.Base(path), offset: 0, erase: true}
	if flashlib.DetectFileType(data) != flashlib.FileTypeELF {
		return payload, nil
	}
	chip := resolveFlashChip()
	// TinyGo projects: the app is a single image flashed at 0x0 and loaded
	// directly by the ROM — no bootloader, no partition table. Convert with
	// the TinyGo-aware converter, which reproduces `tinygo build -o out.bin`
	// byte-for-byte (wiki/tinygo-flash-path.md).
	if detectedProjectType == project.ProjectTypeTinyGo {
		if chip == 0 {
			if detected, err := flashlib.DetectTinyGoChip(data); err == nil {
				chip = detected
			}
		}
		if chip == 0 {
			return flashImagePayload{}, fmt.Errorf("TinyGo project: cannot determine the target chip from %s; pass --chip (esp32c3, esp32s3, ...)", filepath.Base(path))
		}
		converted, err := flashlib.ConvertELFToTinyGoImage(data, chip)
		if err != nil {
			return flashImagePayload{}, fmt.Errorf("convert %s to TinyGo image: %w", filepath.Base(path), err)
		}
		payload.data = converted
		payload.name = strings.TrimSuffix(payload.name, filepath.Ext(payload.name)) + ".bin"
		payload.offset = 0 // single image at 0x0, mirroring `tinygo flash`
		payload.erase = true
		payload.converted = true
		log.Info().
			Int("original_bytes", len(data)).
			Int("converted_bytes", len(converted)).
			Str("chip", chip.String()).
			Msg("Converted TinyGo ELF to boot image")
		return payload, nil
	}
	if chip == 0 {
		// The spi-slave only relays to a C3, so default to C3 when the project
		// could not be auto-detected. Chip revision is irrelevant for C3.
		chip = chips.ChipESP32C3
	}

	var converted []byte
	// Rust no_std projects need a *correct* partition table to boot. On S3/C3
	// targets the partition table + app are flashed together at the partition
	// offset and the target's existing bootloader is reused (the S3-BOX-3 has a
	// custom bootloader that a generic esp-download image may not replace);
	// that fixed the "partition 2 invalid" boot error there.
	//
	// ESP32-P4 is different: the bootloader's OWN header spi_size field drives
	// the partition-table verification (the ROM seeds g_rom_flashchip.chip_size
	// from it — it is NOT the detected chip size). A target whose existing
	// bootloader declares a different flash size than the generated partition
	// table aborts the boot ("partition 2 invalid ... exceeds flash chip size").
	// So on P4 we flash the FULL image — espbrew's own revision-aware
	// bootloader, patched to declare the same flash size as the partition
	// table — instead of trusting whatever bootloader is already on the target.
	// ESP-IDF / TinyGo projects keep the full merged image at offset 0 as well.
	rev := resolveFlashRevision(chip)
	// Resolve the target's flash size so the generated partition table (and the
	// image/bootloader header declarations) match the real chip — a table larger
	// than the flash makes the target abort its boot. See resolveFlashSizeMB.
	flashSizeMB, ferr := resolveFlashSizeMB()
	if ferr != nil {
		return flashImagePayload{}, ferr
	}
	if detectedRustPartAndApp && chip != chips.ChipESP32P4 {
		converted, err = flashlib.ConvertELFToPartitionAndAppImage(data, chip, rev, flashSizeMB)
		if err != nil {
			return flashImagePayload{}, fmt.Errorf("convert %s to flash image: %w", filepath.Base(path), err)
		}
		// NOTE: this is the byte payload that actually gets uploaded/relayed to
		// the flasher. It MUST be the converted partition-table + app image, not
		// the raw ELF. Writing the raw ELF at the partition offset would place
		// the ELF's segments (which live at virtual addresses like 0x4006xxxx /
		// 0x3fcxxx / 0x4200xxxx) at 0x8000, corrupting the image.
		payload.data = converted
		payload.offset = flashlib.PresetOffsetPartitions // partition table + app: flash at partition offset
		payload.erase = true                             // erase partition table + app region, keep bootloader
		payload.converted = true
		log.Info().
			Int("original_bytes", len(data)).
			Int("converted_bytes", len(converted)).
			Int("size_reduction_x", len(data)/len(converted)).
			Str("chip", chip.String()).
			Msg("Converted ELF to partition-table+app flash image (Rust project)")
		return payload, nil
	}

	converted, err = flashlib.ConvertELFToFlashImage(data, chip, rev, flashSizeMB)
	if err != nil {
		return flashImagePayload{}, fmt.Errorf("convert %s to flash image: %w", filepath.Base(path), err)
	}
	payload.data = converted
	payload.name = strings.TrimSuffix(payload.name, filepath.Ext(payload.name)) + ".bin"
	payload.offset = 0   // the flattened image already carries absolute offsets
	payload.erase = true // full image (bootloader+partitions+app): clean slate
	payload.converted = true
	log.Info().
		Int("original_bytes", len(data)).
		Int("converted_bytes", len(converted)).
		Int("size_reduction_x", len(data)/len(converted)).
		Str("chip", chip.String()).
		Msg("Converted ELF to compact flash image")
	return payload, nil
}

func runFlashRemote(args []string) error {
	// Auto-detect project if no paths specified.
	detectAndPopulate(args)

	// Check for multi-image mode
	multiImage := flashOpts.bootloader != "" || flashOpts.partitions != "" || flashOpts.app != "" || flashOpts.data != ""
	singleImage := !multiImage && len(args) > 0

	if multiImage && len(args) > 0 {
		return usageErrf("cannot use both multi-image flags and positional firmware argument")
	}

	if !multiImage && !singleImage {
		return usageErrf("provide firmware.bin or use --bootloader/--partitions/--app flags or --build-dir")
	}

	if multiImage {
		return runFlashRemoteMultiImage()
	}

	// Single image mode
	firmwarePath := args[0]

	// Read the firmware once. If it is an ELF, convert it to a compact flash
	// image so we upload only the flashable bytes instead of the whole ELF,
	// which is dominated by debug info and symbol tables and can exceed the
	// server's upload-size limit. The conversion runs here (on the client)
	// rather than on the constrained server (spi-slave S31), because the client
	// is the one that knows the project type and chip.
	firmwareData, err := os.ReadFile(firmwarePath)
	if err != nil {
		return fmt.Errorf("read firmware: %w", err)
	}
	uploadName := filepath.Base(firmwarePath)
	uploadData := firmwareData
	uploadOffset := flashOpts.offset
	flashErase := flashOpts.erase
	// Pre-flash validation (wiki/validate-image-checksum-before-flash.md):
	// reject corrupt ESP-IDF-format artifacts before upload. ELFs (converted
	// client-side) and other non-0xE9 inputs are skipped by the validator.
	if err := verifyFlashImageData(firmwareData, uploadName, uploadOffset); err != nil {
		return err
	}
	isELF := flashlib.DetectFileType(firmwareData) == flashlib.FileTypeELF
	if detectedProjectType == project.ProjectTypeTinyGo {
		// TinyGo project: the firmware is the complete image for flash offset
		// 0x0 — the ROM loads it directly, no bootloader or partition table —
		// mirroring `tinygo flash` (wiki/tinygo-flash-path.md).
		uploadOffset = 0
		if isELF {
			chip := resolveFlashChip()
			if chip == 0 {
				if detected, derr := flashlib.DetectTinyGoChip(firmwareData); derr == nil {
					chip = detected
				}
			}
			if chip == 0 {
				return fmt.Errorf("TinyGo project: cannot determine the target chip from %s; pass --chip (esp32c3, esp32s3, ...)", uploadName)
			}
			converted, cerr := flashlib.ConvertELFToTinyGoImage(firmwareData, chip)
			if cerr != nil {
				return fmt.Errorf("convert ELF to TinyGo image: %w", cerr)
			}
			uploadData = converted
			uploadName = strings.TrimSuffix(uploadName, filepath.Ext(uploadName)) + ".bin"
			flashErase = true
			log.Info().
				Int("original_bytes", len(firmwareData)).
				Int("converted_bytes", len(converted)).
				Str("chip", chip.String()).
				Msg("Converted TinyGo ELF to boot image")
		}
	} else if isELF {
		chip := resolveFlashChip()
		if chip == 0 {
			// The spi-slave only relays to a C3, so default to C3 when the
			// project could not be auto-detected (e.g. an explicit path was
			// given). Chip revision is irrelevant for C3.
			chip = chips.ChipESP32C3
		}

		var converted []byte
		// Rust no_std projects need a *correct* partition table to boot, so
		// flash the partition table + app together at the partition offset and
		// reuse the target's existing bootloader (the S3-BOX-3 has a custom
		// one). This fixes the "partition 2 invalid" boot error on the S3-BOX-3.
		//
		// ESP32-P4 instead takes the FULL image (bootloader + partition table +
		// app at offset 0): the bootloader's own header spi_size field drives
		// the partition-table verification, so a target bootloader declaring a
		// different flash size than the generated partition table aborts the
		// boot. espbrew's own revision-aware bootloader, patched to declare the
		// same size as the partition table, removes that mismatch.
		rev := resolveFlashRevision(chip)
		// Resolve the target's flash size so the generated partition table (and
		// the image/bootloader header declarations) match the real chip — a table
		// larger than the flash makes the target abort its boot.
		// See resolveFlashSizeMB.
		flashSizeMB, ferr := resolveFlashSizeMB()
		if ferr != nil {
			return ferr
		}
		if detectedRustPartAndApp && chip != chips.ChipESP32P4 {
			converted, err = flashlib.ConvertELFToPartitionAndAppImage(firmwareData, chip, rev, flashSizeMB)
			if err != nil {
				return fmt.Errorf("convert ELF to flash image: %w", err)
			}
			uploadOffset = flashlib.PresetOffsetPartitions // partition table + app: flash at partition offset
			flashErase = true                              // erase partition table + app region, keep bootloader
			log.Info().
				Int("original_bytes", len(firmwareData)).
				Int("converted_bytes", len(converted)).
				Int("size_reduction_x", len(firmwareData)/len(converted)).
				Str("chip", chip.String()).
				Msg("Converted ELF to partition-table+app flash image (Rust project)")
		} else {
			converted, err = flashlib.ConvertELFToFlashImage(firmwareData, chip, rev, flashSizeMB)
			if err != nil {
				return fmt.Errorf("convert ELF to flash image: %w", err)
			}
			uploadOffset = 0  // the flattened image already carries absolute offsets
			flashErase = true // full image (bootloader+partitions+app): start from a clean slate
			log.Info().
				Int("original_bytes", len(firmwareData)).
				Int("converted_bytes", len(converted)).
				Int("size_reduction_x", len(firmwareData)/len(converted)).
				Str("chip", chip.String()).
				Msg("Converted ELF to compact flash image")
		}
		uploadData = converted
		uploadName = strings.TrimSuffix(uploadName, filepath.Ext(uploadName)) + ".bin"
	}

	// Resolve device from inventory if --device specified
	if flashOpts.deviceID != "" {
		port, err := resolveDevice()
		if err != nil {
			return err
		}
		flashOpts.port = port
	}

	client := cluster.NewClient(flashOpts.clusterURL)

	// selector is what the client asks the server to address the board by.
	// The alias is the primary selector (the server is the single source of
	// truth that maps it to a real /dev path); the port is the fallback for
	// backward compatibility.
	selector := flashOpts.filterAlias
	if selector == "" {
		selector = flashOpts.port
	}

	// devicePath is only used for local logging. In auto-detect mode (no
	// alias, no port) the client must pick a board, so the resolved path
	// becomes the selector. When an alias is available the server resolves
	// the real path, so the client never needs to know or send it.
	devicePath := selector
	if selector == "" {
		devices, err := client.ListDevices()
		if err != nil {
			return fmt.Errorf("list devices: %w", err)
		}

		// Filter devices based on criteria
		filtered, err := filterDevices(devices, flashOpts.filterBoardModel, flashOpts.filterChip, flashOpts.filterAlias, flashOpts.filterTags)
		if err != nil {
			return err
		}

		// Find first available device from filtered list
		for _, d := range filtered {
			if d.State == "available" {
				devicePath = d.Path
				break
			}
		}

		if devicePath == "" {
			return fmt.Errorf("no matching devices on cluster (use --filter-board/--filter-tag/--filter-chip/--filter-alias to specify criteria)")
		}

		log.Info().Str("device", devicePath).Msg("Auto-selected available device")
		selector = devicePath
	}

	log.Info().Str("cluster", flashOpts.clusterURL).Str("device", devicePath).Msg("Uploading firmware to cluster")

	// Hash-based flash detection (skip if disabled). This compares the raw
	// firmware bytes against what is already in flash, so it only makes sense
	// for a plain flash image; for a converted ELF the on-flash bytes differ
	// from the source file, so the optimization is skipped.
	if !flashOpts.skipHashCheck && !isELF {
		if err := checkFlashStatusOptimization(client, selector, firmwarePath); err != nil {
			log.Warn().Err(err).Msg("Hash-based optimization failed, proceeding with full flash")
		}
	}

	// Upload firmware, submit the flash job, and stream progress inside a
	// retry loop. A UART-bridge board (CH340/CH9102/CP210x) can cascade into a
	// stuck-SPI state at high baud: one block times out, the chip stops
	// answering, and the in-session reconnect() cannot clear it. Each new
	// attempt runs its own reset cycle (via the server), which clears the hang,
	// so retrying the whole command is what makes flashing reliable.
	// `--single-attempt` overrides this and forces exactly one attempt, which is
	// useful when diagnosing where a flash fails.
	maxAttempts := flashOpts.flashRetries
	if flashOpts.singleAttempt {
		maxAttempts = 1
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	resetProgressThrottle()

	var lastErr error
	// prevJobID tracks the most recently submitted flash job. A retry that
	// re-submits while the previous job is still flashing must wait for it to
	// release the device reservation, otherwise the re-submit fails with
	// "device not available".
	var prevJobID string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			log.Info().Int("attempt", attempt).Int("max", maxAttempts).Msg("Retrying flash after previous failure")
			time.Sleep(2 * time.Second) // let the chip settle after the cascade
		}

		uploadResp, err := client.UploadFirmwareBytes(uploadName, uploadData)
		if err != nil {
			return fmt.Errorf("upload firmware: %w", err)
		}

		log.Info().Str("file_id", uploadResp.FileID).Int64("size", int64(len(uploadData))).Msg("Firmware uploaded")

		// Submit flash job. Address the board by alias when one is available so the
		// server remains the single source of truth for the real /dev path;
		// otherwise fall back to the explicit path/port.
		submitReq := cluster.FlashSubmitRequest{
			// For a converted ELF the image already carries its absolute
			// offsets, so flash at 0; otherwise honour the preset offset.
			Offset:   uploadOffset,
			FileID:   uploadResp.FileID,
			ClientID: "espbrew-cli",
			Erase:    flashErase,
			Diagram:  detectedDiagram,
			// Forward the flash baud so the executor can honor it (see
			// parseFlashBaud). 460800 is a reliable, fast default for CH-bridge
			// boards; the client cap allows up to 921600 via --baud.
			Options: map[string]interface{}{"baud": flashOpts.baud},
		}
		if flashOpts.filterAlias != "" {
			submitReq.DeviceAlias = flashOpts.filterAlias
		} else {
			submitReq.DevicePath = selector
		}

		flashResp, err := client.SubmitFlash(submitReq)
		if err != nil {
			// A still-running previous flash job (for example one whose
			// progress WebSocket failed to connect but which is still flashing
			// on the leader) can still hold the device reservation, so the
			// re-submit in this retry loop fails with "device not available".
			// Wait for that job to reach a terminal state — which releases the
			// reservation on the leader — and retry the submit once instead of
			// failing immediately.
			if isDeviceUnavailable(err) && prevJobID != "" {
				if waitErr := waitForJobReleased(client, prevJobID); waitErr != nil {
					log.Warn().Err(waitErr).Str("job_id", prevJobID).Msg("Waiting for previous flash job to release the device")
				} else {
					log.Info().Str("job_id", prevJobID).Msg("Previous flash job released the device; retrying submit")
					flashResp, err = client.SubmitFlash(submitReq)
				}
			}
			if err != nil {
				return fmt.Errorf("submit flash: %w", err)
			}
		}

		prevJobID = flashResp.JobID

		log.Info().Str("job_id", flashResp.JobID).Msg("Flash job submitted, streaming progress...")
		progressJobSubmitted(uploadName, selector, 1, 1, flashResp.JobID)

		// Connect to progress WebSocket
		progressClient, err := client.ConnectProgress(flashResp.JobID)
		if err != nil {
			log.Warn().Err(err).Msg("Could not connect to progress WebSocket")
			if resolveProgressMode() != ProgressJSON {
				fmt.Printf("Job ID: %s\n", flashResp.JobID)
				fmt.Printf("Status: %s\n", flashResp.Status)
				fmt.Printf("Device: %s\n", flashResp.DevicePath)
			}
			continue
		}

		// Track whether the stream reported completion so a clean websocket
		// close (no explicit complete message) is not mistaken for success.
		var streamErr error
		completed := false
		imageStart := time.Now()

		// Stream progress. All progress rendering goes through the progress
		// emitter (see progress.go) so the output adapts to --progress /
		// TTY / CI: an animated bar on a terminal, clean one-line-per-state
		// output through a pipe or in CI, JSON events for agents, or silence.
		lastProgress := -1
		streamErr = progressClient.Stream(func(msg cluster.ProgressMessage) {
			switch msg.Type {
			case "init":
				if resolveProgressMode() != ProgressJSON {
					fmt.Printf("\nJob ID: %s\n", msg.JobID)
					fmt.Printf("Device: %s\n\n", devicePath)
				}
			case "log":
				// S31 node's own [flash] trace, streamed live over the WS.
				emitNodeLog(msg.Line)
			case "progress":
				if msg.Progress > lastProgress {
					progressImage(uploadName, selector, 1, 1, msg.Progress, msg.Status)
					lastProgress = msg.Progress
				}
			case "complete":
				completed = true
				ok := msg.Status == "completed"
				progressImageDone(uploadName, selector, 1, 1, ok, time.Since(imageStart), msg.Error)
				progressFlashComplete(1, ok)
			}
		})
		progressClient.Close()

		if !completed {
			// No completion event was received; treat as a failure and retry
			// so a fresh reset cycle has a chance to clear the hang.
			if streamErr == nil {
				streamErr = fmt.Errorf("flash did not report completion")
			}
			lastErr = streamErr
			continue
		}

		if streamErr != nil {
			lastErr = streamErr
			continue
		}

		// Success.
		return nil
	}

	return fmt.Errorf("flash failed after %d attempt(s): %w", maxAttempts, lastErr)
}

// How long the flash retry loop waits for a still-running previous job to reach
// a terminal state (and thus release the device reservation on the leader)
// before giving up and reporting the original submit error.
const jobReleaseTimeout = 3 * time.Minute

// Poll interval while waiting for a previous flash job to release the device.
const jobReleasePollInterval = 2 * time.Second

// isDeviceUnavailable reports whether an error from SubmitFlash means the
// device is currently reserved by another job (HTTP 409 with the
// "device not available" message from the leader).
func isDeviceUnavailable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "device not available")
}

// waitForJobReleased polls a previously submitted job until it reaches a
// terminal state, at which point the leader has released the device reservation
// it held (see LeaderNode.handleJobResults). It returns an error if the deadline
// elapses first so the retry loop never blocks forever on a stuck job.
func waitForJobReleased(client *cluster.Client, jobID string) error {
	deadline := time.Now().Add(jobReleaseTimeout)
	for {
		status, err := client.GetJob(jobID)
		if err == nil && isTerminalJobStatus(status.Status) {
			return nil
		}
		if err != nil {
			log.Debug().Err(err).Str("job_id", jobID).Msg("Polling previous flash job status")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for job %s to release the device reservation", jobID)
		}
		time.Sleep(jobReleasePollInterval)
	}
}

// isTerminalJobStatus reports whether a job has reached a state in which the
// leader will no longer hold its device reservation.
func isTerminalJobStatus(status string) bool {
	switch status {
	case string(cluster.JobComplete), string(cluster.JobFailed),
		string(cluster.JobCancelled), string(cluster.JobTimedOut):
		return true
	default:
		return false
	}
}

// emitNodeLog prints a slice of the S31 node's own log output (its `[flash]`
// trace) that is streamed over the progress WebSocket. Each line already carries
// its own level prefix and trailing newline, so it is written verbatim and
// interleaves with the progress bar exactly where it happened on the node. This
// is how the operator sees both the espbrew client and the S31 in one console.
func emitNodeLog(line string) {
	if line == "" {
		return
	}
	fmt.Fprint(os.Stdout, line)
}

// resolveDevice resolves device identifier to port path using inventory
func resolveDevice() (string, error) {
	if flashOpts.deviceID == "" {
		return "", fmt.Errorf("no device identifier specified")
	}

	inv, err := inventory.NewInventory()
	if err != nil {
		return "", fmt.Errorf("load inventory: %w", err)
	}

	dev, err := findDevice(inv, flashOpts.deviceID)
	if err != nil {
		return "", err
	}

	// Get last known path
	if dev.LastPath == "" {
		return "", fmt.Errorf("device %s has no recorded path (probe device first)", dev.DeviceID)
	}

	log.Info().Str("device_id", dev.DeviceID).Str("path", dev.LastPath).Msg("Resolved device from inventory")
	return dev.LastPath, nil
}

func runFlashLocal(args []string) error {
	// Auto-detect project type and locate build artifacts when the user did not
	// specify any firmware path. This mirrors runFlashRemote so a bare
	// `espbrew flash` in an ESP project flashes the detected binary locally.
	detectAndPopulate(args)

	// Resolve device from inventory if --device specified
	if flashOpts.deviceID != "" {
		port, err := resolveDevice()
		if err != nil {
			return err
		}
		flashOpts.port = port
	}

	if flashOpts.port == "" {
		// Chip-aware selection: with several boards attached, pick the port
		// whose chip matches the project (probed), not just the first ESP
		// device. resolveFlashChip() covers both --chip and project
		// auto-detection; 0 (unknown) keeps the old first-device behaviour.
		port, err := findESPDeviceForChip(resolveFlashChip())
		if err != nil {
			return err
		}
		flashOpts.port = port
		log.Info().Str("auto_port", flashOpts.port).Msg("Auto-detected ESP device")
	}

	// ESP-IDF build directory mode
	if flashOpts.buildDir != "" {
		return runBuildDir()
	}

	// Multi-image mode
	multiImage := flashOpts.bootloader != "" || flashOpts.partitions != "" || flashOpts.app != ""
	singleImage := !multiImage && len(args) > 0

	if multiImage && len(args) > 0 {
		return usageErrf("cannot use both multi-image flags and positional firmware argument")
	}

	if !multiImage && !singleImage {
		return usageErrf("provide firmware.bin or use --bootloader/--partitions/--app flags or --build-dir")
	}

	opts := &flashlib.FlasherOptions{
		BaudRate:      115200,
		FlashBaudRate: flashOpts.baud,
		Compress:      !flashOpts.noCompress,
	}

	if multiImage {
		return runMultiImage(opts)
	}

	return runSingleImage(opts, args[0])
}

type imageToFlash struct {
	name   string
	path   string
	offset int
}

func runMultiImage(opts *flashlib.FlasherOptions) error {
	var images []imageToFlash

	// Authoritative path: when the project's build/flash_args was detected,
	// it IS the flash plan — every image at its real partition offset, in the
	// build's own order (mirrors buildMultiImageImages on the remote path).
	// The preset-offset fallback below mis-flashes projects whose app image is
	// not what auto-population guessed: ESP-IDF's GetArtifacts falls back to
	// the largest .bin in build/ for the app slot, which is often
	// merged-binary.bin — writing a merged image at the app offset shifts
	// every byte and the board never boots the app.
	if len(detectedFlashFiles) > 0 {
		for _, f := range detectedFlashFiles {
			images = append(images, imageToFlash{name: f.Name, path: f.Path, offset: int(f.Offset)})
		}
		log.Info().Int("images", len(images)).Msg("Multi-image flash mode (flash_args plan)")
		return flashImagesLocally(opts, images)
	}

	// Collect images to flash
	if flashOpts.bootloader != "" {
		// Default to 0x0 (ESP32-S3 and most newer chips). The chip's real boot
		// address wins when it is known — e.g. ESP32-S31 is 0x2000, not 0x0
		// (espflash Chip::boot_address()). Flashing an S31 bootloader at 0x0
		// bricks the boot ("invalid header" ROM assert loop).
		offset := 0x0
		if chip := resolveFlashChip(); chip != 0 {
			if off, ok := flashlib.BootloaderOffsetChip(chip); ok {
				offset = int(off)
			}
		}
		images = append(images, imageToFlash{name: "bootloader", path: flashOpts.bootloader, offset: offset})
	}

	if flashOpts.partitions != "" {
		images = append(images, imageToFlash{name: "partitions", path: flashOpts.partitions, offset: flashlib.PresetOffsetPartitions})
	}

	if flashOpts.app != "" {
		// TinyGo projects: the app is the complete image for 0x0 — no
		// bootloader or partition table sits above it (wiki/tinygo-flash-path.md).
		appOffset := flashlib.PresetOffsetApp
		if detectedProjectType == project.ProjectTypeTinyGo {
			appOffset = 0
		}
		images = append(images, imageToFlash{name: "app", path: flashOpts.app, offset: appOffset})
	}

	// Data-partition image (ESP32-S31): flashed at the fixed data partition
	// offset. One-shot operation, kept out of the normal iteration flash
	// (mirrors the remote/cluster path in buildMultiImageImages).
	if flashOpts.data != "" {
		images = append(images, imageToFlash{name: "data", path: flashOpts.data, offset: int(flashlib.DataPartitionOffset)})
	}

	log.Info().Int("images", len(images)).Msg("Multi-image flash mode")

	return flashImagesLocally(opts, images)
}

// flashImagesLocally resolves, flashes and (optionally) monitors a list of
// images at their chosen offsets. Shared by runMultiImage's flash_args plan
// and its preset-offset fallback.
func flashImagesLocally(opts *flashlib.FlasherOptions, images []imageToFlash) error {
	// Resolve each image: convert ELF files to compact flash images so we flash
	// only the flashable bytes instead of the whole ELF. The raw ELF is
	// dominated by debug info and symbol tables (and its segments live at
	// virtual addresses, not flash offsets), so writing it verbatim at the
	// partition offset corrupts the image. Raw .bin files pass through
	// unchanged. This mirrors the remote path (runFlashRemote) so a bare
	// `espbrew flash` in an ESP project behaves identically.
	//
	// A Rust no_std project is a standalone app image: convertELFToAppImage
	// yields the app-only image that the target's existing bootloader finds at
	// the app offset. An ESP-IDF / TinyGo project keeps the full merged image
	// (bootloader + partition table + app) which carries its own absolute
	// offsets.
	resolved := make([]flashImagePayload, 0, len(images))
	totalSize := 0
	for _, img := range images {
		// Pre-flash validation (wiki/validate-image-checksum-before-flash.md):
		// reject corrupt ESP-IDF-format artifacts before a flash cycle is spent.
		if err := verifyFlashImageFile(img.path, img.name, img.offset); err != nil {
			return err
		}
		payload, err := resolveFlashImage(img.path)
		if err != nil {
			return fmt.Errorf("read %s: %w", img.name, err)
		}
		// A raw .bin has no absolute offsets of its own, so flash it at the
		// partition offset the caller chose (img.offset); a converted ELF
		// already carries its absolute offsets, so flash it at payload.offset.
		offset := img.offset
		if payload.converted {
			offset = payload.offset
		}
		resolved = append(resolved, flashImagePayload{
			data:      payload.data,
			name:      payload.name,
			offset:    offset,
			erase:     payload.erase,
			converted: payload.converted,
		})
		totalSize += len(payload.data)
	}

	log.Info().Int("total_bytes", totalSize).Msg("Multi-image flash")

	for _, payload := range resolved {
		log.Info().
			Str("image", payload.name).
			Str("path", payload.name).
			Int("offset", payload.offset).
			Int("bytes", len(payload.data)).
			Bool("converted", payload.converted).
			Msg("Flashing")
	}

	// One session for the whole plan: a single connect, one attach/baud
	// sequence, every image, one reset at the end — the esptool write_flash
	// flow. Per-image sessions re-enumerated USB between images, and the
	// races in those windows wedge the USB-Serial-JTAG console or lose the
	// next image's bootloader sync (wiki/usb-wedge-after-successful-flash.md).
	flasher := flashlib.NewFlasher(opts)

	parts := make([]flashlib.FlashPart, 0, len(resolved))
	for _, payload := range resolved {
		parts = append(parts, flashlib.FlashPart{
			Name:   payload.name,
			Data:   payload.data,
			Offset: payload.offset,
		})
	}

	resetProgressThrottle()
	progress := make(chan int, 10)
	go func() {
		for pct := range progress {
			log.Info().Int("progress", pct).Msg("Flashing")
			progressImage("firmware", "", 1, 1, pct, "flashing")
		}
	}()

	result := flasher.FlashParts(flashCtx(), &flashlib.FlashPartsRequest{
		Port:     flashOpts.port,
		Parts:    parts,
		Progress: progress,
		Chip:     resolveFlashChip(),
	})
	close(progress)

	if !result.Success {
		progressFlashComplete(len(parts), false)
		return fmt.Errorf("flash failed: %w", result.Error)
	}

	progressFlashComplete(len(parts), true)
	log.Info().Msg("All images flashed successfully")

	if flashOpts.monitorAfter {
		log.Info().Msg("Starting monitor...")
		monitorOpts.noRaw = flashOpts.monitorNoRaw
		monitorOpts.duration = flashOpts.monitorDuration
		monitorOpts.resetFirst = flashOpts.monitorReset
		return runMonitor(flashOpts.port, flashOpts.monitorBaud)
	}

	return nil
}

func runSingleImage(opts *flashlib.FlasherOptions, firmwarePath string) error {
	data, err := os.ReadFile(firmwarePath)
	if err != nil {
		return fmt.Errorf("read firmware: %w", err)
	}

	// Detect file type
	fileType := flashlib.DetectFileType(data)
	log.Info().Str("type", fileType.String()).Msg("Detected file type")

	// Resolve offset from preset
	offset := flashOpts.offset
	if flashOpts.preset != "" {
		switch flashOpts.preset {
		case "bootloader":
			// Default to 0x0 (ESP32-S3 and most newer chips)
			offset = 0x0
			if flashOpts.chip != "auto" && flashOpts.chip != "" {
				if off, ok := flashlib.BootloaderOffset(flashOpts.chip); ok {
					offset = int(off)
				}
			}
			log.Info().Str("chip", flashOpts.chip).Int("offset", offset).Msg("Using bootloader preset")
		case "partitions":
			offset = flashlib.PresetOffsetPartitions
		case "app":
			offset = flashlib.PresetOffsetApp
		default:
			return usageErrf("unknown preset: %s (use: bootloader, partitions, app)", flashOpts.preset)
		}
		log.Info().Str("preset", flashOpts.preset).Int("offset", offset).Msg("Resolved preset to offset")
	}

	// Pre-flash validation (wiki/validate-image-checksum-before-flash.md):
	// reject corrupt ESP-IDF-format artifacts before a flash cycle is spent.
	// ELFs and other non-0xE9 inputs are skipped by the validator.
	if err := verifyFlashImageData(data, filepath.Base(firmwarePath), offset); err != nil {
		return err
	}

	// TinyGo projects: the firmware is the complete image for flash offset
	// 0x0 — the ROM loads it directly, there is no bootloader or partition
	// table above it — mirroring `tinygo flash`. An ELF artifact is converted
	// with the TinyGo-aware converter; a .bin is already the exact image.
	// The app preset offset (0x10000) is wrong for a single-image TinyGo app.
	if detectedProjectType == project.ProjectTypeTinyGo {
		payload, err := resolveFlashImage(firmwarePath)
		if err != nil {
			return err
		}
		data = payload.data
		offset = 0
		log.Info().Int("bytes", len(data)).Msg("TinyGo project: flashing single image at 0x0")
	}

	log.Info().Str("port", flashOpts.port).Str("chip", flashOpts.chip).Int("offset", offset).Msg("Creating flasher")

	flasher := flashlib.NewFlasher(opts)

	resetProgressThrottle()
	progress := make(chan int, 10)
	go func() {
		for pct := range progress {
			log.Info().Int("progress", pct).Msg("Flashing")
			progressImage("firmware", "", 1, 1, pct, "flashing")
		}
	}()

	req := &flashlib.FlashRequest{
		Port:     flashOpts.port,
		Firmware: data,
		Offset:   offset,
		Progress: progress,
		Chip:     resolveFlashChip(),
	}

	log.Info().Int("bytes", len(data)).Msg("Flashing...")

	start := time.Now()
	result := flasher.Flash(flashCtx(), req)
	close(progress)
	duration := time.Since(start)

	if !result.Success {
		progressFlashComplete(1, false)
		return fmt.Errorf("flash failed: %w", result.Error)
	}

	progressFlashComplete(1, true)
	log.Info().Str("duration", duration.String()).Msg("Flash complete")

	if flashOpts.monitorAfter {
		log.Info().Msg("Starting monitor...")
		monitorOpts.noRaw = flashOpts.monitorNoRaw
		monitorOpts.duration = flashOpts.monitorDuration
		monitorOpts.resetFirst = flashOpts.monitorReset
		return runMonitor(flashOpts.port, flashOpts.monitorBaud)
	}

	return nil
}

func runBuildDir() error {
	log.Info().Str("build_dir", flashOpts.buildDir).Msg("ESP-IDF build directory mode")

	flashArgsPath, err := flashlib.FindFlashArgs(flashOpts.buildDir)
	if err != nil {
		return fmt.Errorf("flash_args not found in %s: %w", flashOpts.buildDir, err)
	}

	log.Info().Str("path", flashArgsPath).Msg("Found flash_args")

	data, err := os.ReadFile(flashArgsPath)
	if err != nil {
		return fmt.Errorf("read flash_args: %w", err)
	}

	parsed, err := flashlib.ParseFlashArgs(data)
	if err != nil {
		return fmt.Errorf("parse flash_args: %w", err)
	}

	log.Info().
		Str("mode", parsed.FlashMode).
		Str("freq", parsed.FlashFreq).
		Str("size", parsed.FlashSize).
		Int("files", len(parsed.Files)).
		Msg("Parsed flash_args")

	if len(parsed.Files) == 0 {
		return fmt.Errorf("no files to flash in flash_args")
	}

	if flashOpts.flashMode == "keep" && parsed.FlashMode != "" {
		flashOpts.flashMode = parsed.FlashMode
	}
	if flashOpts.flashFreq == "keep" && parsed.FlashFreq != "" {
		flashOpts.flashFreq = parsed.FlashFreq
	}
	if flashOpts.flashSize == "keep" && parsed.FlashSize != "" {
		flashOpts.flashSize = parsed.FlashSize
	}

	opts := &flashlib.FlasherOptions{
		BaudRate:      115200,
		FlashBaudRate: flashOpts.baud,
		Compress:      !flashOpts.noCompress,
	}

	flasher := flashlib.NewFlasher(opts)

	for i, file := range parsed.Files {
		resolvedPath := flashlib.ResolveBuildPath(flashOpts.buildDir, file.Path)
		if _, err := os.Stat(resolvedPath); err != nil {
			log.Warn().Str("path", resolvedPath).Msg("File not found, skipping")
			continue
		}

		data, err := os.ReadFile(resolvedPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", resolvedPath, err)
		}

		// Pre-flash validation (wiki/validate-image-checksum-before-flash.md):
		// every image in the flash_args plan is checked before it is flashed.
		if err := verifyFlashImageData(data, file.Path, int(file.Offset)); err != nil {
			return err
		}

		log.Info().
			Str("file", file.Path).
			Str("resolved", resolvedPath).
			Int("index", i+1).
			Int("total", len(parsed.Files)).
			Int("offset", int(file.Offset)).
			Int("bytes", len(data)).
			Msg("Flashing")

		fileStart := time.Now()
		resetProgressThrottle()
		progress := make(chan int, 10)
		go func() {
			for pct := range progress {
				log.Info().Str("file", file.Path).Int("progress", pct).Msg("Flashing")
				progressImage(file.Path, "", i+1, len(parsed.Files), pct, "flashing")
			}
		}()

		req := &flashlib.FlashRequest{
			Port:     flashOpts.port,
			Firmware: data,
			Offset:   int(file.Offset),
			Progress: progress,
			Chip:     resolveFlashChip(),
		}

		result := flasher.Flash(flashCtx(), req)
		close(progress)

		if !result.Success {
			progressImageDone(file.Path, "", i+1, len(parsed.Files), false, time.Since(fileStart), result.Error.Error())
			progressFlashComplete(len(parsed.Files), false)
			return fmt.Errorf("%s flash failed: %w", file.Path, result.Error)
		}

		progressImageDone(file.Path, "", i+1, len(parsed.Files), true, time.Since(fileStart), "")
		log.Info().Str("file", file.Path).Msg("Flashed successfully")
	}

	progressFlashComplete(len(parsed.Files), true)
	log.Info().Msg("All files from flash_args flashed successfully")

	if flashOpts.monitorAfter {
		log.Info().Msg("Starting monitor...")
		monitorOpts.noRaw = flashOpts.monitorNoRaw
		monitorOpts.duration = flashOpts.monitorDuration
		monitorOpts.resetFirst = flashOpts.monitorReset
		return runMonitor(flashOpts.port, flashOpts.monitorBaud)
	}

	return nil
}

// remoteImage is a single binary to flash to an ESP device at a given offset.
type remoteImage struct {
	name   string
	path   string
	offset int
}

// buildMultiImageImages assembles the ordered list of images to flash for the
// multi-image remote path: bootloader, partitions, app, followed by any extra
// partition images discovered during autodetection (from the build's flash_args /
// custom partition table). Keeping this in a helper makes the ordering testable
// without a live cluster.
// buildMultiImageImages assembles the ordered list of images to flash for the
// multi-image remote path.
//
// When flashFiles is non-empty it is the authoritative flash plan (parsed from the
// build's flash_args): each image is flashed at the exact offset ESP-IDF assigned
// to it. This is what makes a custom partition table work — e.g. an app at 0x50000
// and a storage partition at 0x10000 both land in the right place instead of
// colliding at a preset offset.
//
// When flashFiles is empty (explicit --bootloader/--partitions/--app without a
// discoverable flash_args), it falls back to the preset offsets for the standard
// slots and appends any extra partitions discovered during detection.
func buildMultiImageImages(flashFiles []project.FlashFile, extra []project.ExtraFile) []remoteImage {
	images := []remoteImage{}

	// Authoritative path: honor flash_args offsets for every image.
	if len(flashFiles) > 0 {
		for _, f := range flashFiles {
			images = append(images, remoteImage{
				name:   f.Name,
				path:   f.Path,
				offset: int(f.Offset),
			})
		}
		return images
	}

	// Fallback path: preset offsets for the standard slots.

	// Determine bootloader offset based on chip
	// Default to 0x0 (ESP32-S3 and most newer chips)
	// For ESP32/ESP32-S2, user must specify --chip explicitly
	bootloaderOffset := 0x0
	if flashOpts.chip != "auto" && flashOpts.chip != "" {
		if off, ok := flashlib.BootloaderOffset(flashOpts.chip); ok {
			bootloaderOffset = int(off)
		}
	}

	if flashOpts.bootloader != "" {
		// A raw .bin bootloader has no absolute offsets of its own. When the
		// chip is known (explicit --chip or project auto-detection), flash it
		// at the chip's real boot address — e.g. ESP32-S31 is 0x2000, not 0x0
		// (espflash Chip::boot_address()). Flashing it at 0 on an S31 board
		// bricks the boot ("invalid header" ROM assert loop).
		if resolveFlashChip() != 0 {
			if off, ok := flashlib.BootloaderOffsetChip(resolveFlashChip()); ok {
				bootloaderOffset = int(off)
			}
		}
		images = append(images, remoteImage{name: "bootloader", path: flashOpts.bootloader, offset: bootloaderOffset})
	}
	if flashOpts.partitions != "" {
		images = append(images, remoteImage{name: "partitions", path: flashOpts.partitions, offset: flashlib.PresetOffsetPartitions})
	}
	if flashOpts.app != "" {
		// TinyGo projects: the app is the complete image for 0x0 — no
		// bootloader or partition table sits above it (wiki/tinygo-flash-path.md).
		appOffset := flashlib.PresetOffsetApp
		if detectedProjectType == project.ProjectTypeTinyGo {
			appOffset = 0
		}
		images = append(images, remoteImage{name: "app", path: flashOpts.app, offset: appOffset})
	}

	// Extra partitions keep their flash_args order and are flashed last.
	for _, ef := range extra {
		images = append(images, remoteImage{
			name:   ef.Name,
			path:   ef.Path,
			offset: int(ef.Offset),
		})
	}

	// Data-partition image (ESP32-S31): flashed at the fixed data partition
	// offset. This is a one-shot operation (auxiliary data rarely changes),
	// kept out of the normal `cargo run` iteration flash.
	if flashOpts.data != "" {
		images = append(images, remoteImage{
			name:   "data",
			path:   flashOpts.data,
			offset: int(flashlib.DataPartitionOffset),
		})
	}

	return images
}

func runFlashRemoteMultiImage() error {
	client := cluster.NewClient(flashOpts.clusterURL)

	// Address the board by alias (server resolves) or an explicit path.
	// --device resolves to a path via the local inventory.
	selector := flashOpts.filterAlias
	if flashOpts.deviceID != "" {
		port, err := resolveDevice()
		if err != nil {
			return err
		}
		selector = port
	}
	if selector == "" {
		selector = flashOpts.port
	}

	// devicePath is only for local logging; the submit addresses the board by
	// selector (alias preferred).
	var devicePath string
	if selector != "" {
		devicePath = selector
		log.Info().Str("device", devicePath).Msg("Addressing board by selector (server resolves)")
	} else {
		// No selector: auto-detect. List the cluster devices and pick the first
		// available one matching any chip/board/tags filter.
		devices, err := client.ListDevices()
		if err != nil {
			return fmt.Errorf("list devices: %w", err)
		}

		// Filter devices based on criteria
		filtered, err := filterDevices(devices, flashOpts.filterBoardModel, flashOpts.filterChip, flashOpts.filterAlias, flashOpts.filterTags)
		if err != nil {
			return err
		}

		for _, d := range filtered {
			if d.State == "available" {
				devicePath = d.Path
				break
			}
		}

		if devicePath == "" {
			return fmt.Errorf("no available devices on cluster")
		}

		log.Info().Str("device", devicePath).Msg("Auto-selected available device")
	}

	images := buildMultiImageImages(detectedFlashFiles, detectedExtraFiles)

	// The alias (if any) is used as the label in concise CI output.
	flashAlias := flashOpts.filterAlias
	if flashAlias == "" {
		flashAlias = "device"
	}

	log.Info().Int("images", len(images)).Str("device", devicePath).Msg("Multi-image flash via cluster")

	// flashAllImages flashes every image in order and returns on the first
	// failure. It is retried as a whole below so a fresh reset cycle (run by
	// the server) clears a UART-bridge cascade: one image times out, the chip
	// stops answering, and the in-session reconnect() cannot clear it, but a
	// new attempt's reset cycle does.
	flashAllImages := func() error {
		// Flash each image sequentially
		for i, img := range images {
			// Pre-flash validation (wiki/validate-image-checksum-before-flash.md):
			// reject corrupt ESP-IDF-format artifacts before upload.
			if err := verifyFlashImageFile(img.path, img.name, img.offset); err != nil {
				progressFlashError(img.name, flashAlias, err.Error())
				return err
			}
			payload, err := resolveFlashImage(img.path)
			if err != nil {
				progressFlashError(img.name, flashAlias, err.Error())
				return fmt.Errorf("read %s: %w", img.name, err)
			}

			// Address the board by selector. Send the alias only when --filter-alias
			// is explicitly set (the server resolves it); otherwise send the
			// resolved path, which covers --device, --port, and auto-detect
			// (no selector): the client picked a board and must address it by path.
			//
			// Offset: a converted ELF image is a single merged blob that already
			// carries its parts at their absolute flash offsets (bootloader /
			// partitions / app), so it flashes at 0 (or the Rust app offset). A
			// raw .bin image has no absolute offsets of its own, so it must be
			// flashed at the real partition offset from flash_args (img.offset)
			// — using payload.offset here would flash every .bin at 0, colliding
			// bootloader/partitions/app. This is the bug that made auto-detect
			// (multi-image) flashes corrupt the image.
			flashOffset := img.offset
			if payload.converted {
				flashOffset = payload.offset
			}

			// Log the offset that is ACTUALLY flashed (flashOffset), not
			// payload.offset — for a raw .bin image payload.offset is always 0
			// and logging it made a correct S31 bootloader@0x2000 flash look
			// like it went to 0x0 (and vice versa).
			log.Info().Str("image", img.name).Str("path", img.path).Int("offset", flashOffset).
				Int("index", i+1).Int("total", len(images)).Msg("Uploading to cluster")

			imageStart := time.Now()

			uploadResp, err := client.UploadFirmwareBytes(payload.name, payload.data)
			if err != nil {
				progressFlashError(img.name, flashAlias, err.Error())
				return fmt.Errorf("upload %s: %w", img.name, err)
			}

			submitReq := cluster.FlashSubmitRequest{
				FileID:   uploadResp.FileID,
				ClientID: "espbrew-cli",
				Offset:   flashOffset,
				Erase:    payload.erase,
				Diagram:  detectedDiagram,
			}
			if flashOpts.filterAlias != "" {
				submitReq.DeviceAlias = flashOpts.filterAlias
			} else {
				submitReq.DevicePath = devicePath
			}

			flashResp, err := client.SubmitFlash(submitReq)
			if err != nil {
				progressFlashError(img.name, flashAlias, err.Error())
				return fmt.Errorf("submit flash %s: %w", img.name, err)
			}

			log.Info().Str("image", img.name).Str("job_id", flashResp.JobID).Msg("Flash job submitted")
			progressJobSubmitted(img.name, flashAlias, i+1, len(images), flashResp.JobID)

			// Wait for completion
			progressClient, err := client.ConnectProgress(flashResp.JobID)
			if err != nil {
				log.Warn().Err(err).Msg("Could not connect to progress WebSocket")
				progressFlashError(img.name, flashAlias, err.Error())
				return fmt.Errorf("monitoring %s: %w", img.name, err)
			}

			completed := false
			// All progress rendering goes through the progress emitter (see
			// progress.go): an animated bar on a terminal, clean
			// one-line-per-state output through a pipe or in CI, JSON events
			// for agents, or silence with --progress=off.
			err = progressClient.Stream(func(msg cluster.ProgressMessage) {
				switch msg.Type {
				case "init":
					progressImage(img.name, flashAlias, i+1, len(images), 0, "pending")
				case "log":
					// S31 node's own [flash] trace, streamed live over the WS.
					emitNodeLog(msg.Line)
				case "progress":
					state := "running"
					if msg.Progress == 0 && msg.Status == "running" {
						state = "preparing"
					}
					progressImage(img.name, flashAlias, i+1, len(images), msg.Progress, state)
				case "complete":
					completed = true
					ok := msg.Status == "completed"
					progressImageDone(img.name, flashAlias, i+1, len(images), ok, time.Since(imageStart), msg.Error)
				}
			})
			progressClient.Close()

			if err != nil {
				return fmt.Errorf("flash %s: %w", img.name, err)
			}

			if !completed {
				return fmt.Errorf("%s flash did not complete", img.name)
			}
		}

		return nil
	}

	// Retry the whole multi-image flash on failure.
	// `--single-attempt` overrides this and forces exactly one attempt, which is
	// useful when diagnosing where a flash fails.
	maxAttempts := flashOpts.flashRetries
	if flashOpts.singleAttempt {
		maxAttempts = 1
	}
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	resetProgressThrottle()

	var flashErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			log.Info().Int("attempt", attempt).Int("max", maxAttempts).Msg("Retrying multi-image flash after previous failure")
			time.Sleep(2 * time.Second) // let the chip settle after the cascade
		}

		if flashErr = flashAllImages(); flashErr == nil {
			break
		}
	}
	if flashErr != nil {
		progressFlashComplete(len(images), false)
		return flashErr
	}

	progressFlashComplete(len(images), true)
	log.Info().Msg("All images flashed successfully")
	ciNotice(fmt.Sprintf("%s: flashed %d image(s) via cluster", flashAlias, len(images)))

	if flashOpts.monitorAfter {
		log.Info().Msg("Starting monitor...")
		// Set monitor options and call existing monitor logic
		monitorOpts.clusterURL = flashOpts.clusterURL
		monitorOpts.port = devicePath
		monitorOpts.baud = flashOpts.monitorBaud
		monitorOpts.resetFirst = flashOpts.monitorReset
		monitorOpts.duration = flashOpts.monitorDuration
		monitorOpts.noRaw = flashOpts.monitorNoRaw
		return runMonitorCmd(nil, nil)
	}

	return nil
}

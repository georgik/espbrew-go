package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/georgik/espbrew-go/internal/cluster"
	"github.com/georgik/espbrew-go/internal/config"
	"github.com/georgik/espbrew-go/internal/device"
	"github.com/georgik/espbrew-go/internal/inventory"
	"github.com/georgik/espbrew-go/internal/project"
	"github.com/georgik/espbrew-go/internal/snap"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

// maxFlashRetries is the number of flash attempts the snap command makes before
// giving up. A flash can cascade: a block lost to RX-FIFO overflow strands the
// bootloader so it leaves download mode, and a plain re-send cannot recover.
// Re-submitting the job re-triggers the leader's power-cycle (wakeDeviceForFlash),
// which re-enters bootloader reliably, so retrying the whole job recovers.
// With a per-attempt failure rate p, N attempts fail with probability p^N.
const maxFlashRetries = 4

var snapCmd = &cobra.Command{
	Use:   "snap [flags]",
	Short: "Capture snapshot from camera-enabled ESP device",
	RunE:  runSnapCmd,
}

var snapOpts struct {
	clusterURL    string
	configPath    string // espbrew.toml path; client mode: snap network devices from it
	deviceID      string
	port          string
	firmware      string
	duration      int
	baud          int
	camera        string
	output        string
	forceFlash    bool
	skipFlash     bool
	noCapture     bool
	noMonitor     bool
	saveDir       string
	zip           string
	leader        string
	jobID         string
	displayPreset bool
	noFramebuffer bool
	// Device filtering (shared with flash/monitor via device_filter.go so all
	// device-facing commands select identically by alias/chip/board/tags).
	filterBoardModel string   // Filter by board model (e.g. "ESP32-S3-BOX")
	filterTags       []string // Filter by tags (all must match)
	filterChip       string   // Filter by chip type (e.g. "ESP32-S3")
	filterAlias      string   // Filter by alias (e.g. production-esp1)
}

func init() {
	snapCmd.Flags().StringVar(&snapOpts.clusterURL, "cluster", os.Getenv("ESPBREW_CLUSTER"), "Cluster URL for remote capture")
	snapCmd.Flags().StringVar(&snapOpts.configPath, "config", "", "espbrew.toml path; when set, run snap against the network devices (http(s) endpoint) matching --filter-*, instead of a local device")
	snapCmd.Flags().StringVar(&snapOpts.deviceID, "device", "", "Device selection by ID, alias, or MAC (from inventory)")
	snapCmd.Flags().StringVarP(&snapOpts.port, "port", "p", "", "Serial port (auto-detect if empty)")
	snapCmd.Flags().StringVarP(&snapOpts.firmware, "firmware", "f", "", "Firmware .bin file to flash before capture")
	snapCmd.Flags().IntVar(&snapOpts.duration, "duration", 10, "Capture duration in seconds")
	snapCmd.Flags().IntVar(&snapOpts.baud, "baud-rate", 115200, "Serial baud rate")
	snapCmd.Flags().StringVar(&snapOpts.camera, "camera", "", "Camera ID (empty for auto-select first available)")
	snapCmd.Flags().StringVarP(&snapOpts.output, "output", "o", "", "Output file path for captured image")
	snapCmd.Flags().BoolVar(&snapOpts.forceFlash, "force-flash", false, "Force flash even if firmware hash matches")
	snapCmd.Flags().BoolVar(&snapOpts.skipFlash, "skip-flash", false, "Skip flashing step")
	snapCmd.Flags().BoolVar(&snapOpts.noCapture, "no-capture", false, "Skip the camera capture; serial monitoring and framebuffer extraction still run")
	snapCmd.Flags().BoolVar(&snapOpts.noMonitor, "no-monitor", false, "Skip serial monitor after flash")
	snapCmd.Flags().StringVar(&snapOpts.saveDir, "save-dir", "", "Directory to save snap results (default: ./snap/TIMESTAMP)")
	snapCmd.Flags().StringVar(&snapOpts.zip, "zip", "", "Create a zip archive of the snap output directory at the given path (portable alternative to shell 'zip')")
	snapCmd.Flags().StringVar(&snapOpts.leader, "leader", os.Getenv("ESPBREW_LEADER"), "Leader address for cluster mode")
	snapCmd.Flags().StringVar(&snapOpts.jobID, "job-id", "", "Job ID for resuming operations")
	snapCmd.Flags().BoolVar(&snapOpts.displayPreset, "display-preset", false, "Apply display photography preset (Linux only)")
	snapCmd.Flags().BoolVar(&snapOpts.noFramebuffer, "no-framebuffer", false, "Disable watching the serial log for an esp_lcd_screenshot framebuffer dump (enabled by default: the dump is extracted into a PNG and monitoring stops once it completes)")
	// Device filtering (select the board by alias/chip/board/tags when
	// auto-detecting; shared with flash/monitor).
	snapCmd.Flags().StringVar(&snapOpts.filterBoardModel, "filter-board", "", "Filter devices by board model (e.g. ESP32-S3-BOX)")
	snapCmd.Flags().StringSliceVar(&snapOpts.filterTags, "filter-tag", []string{}, "Filter devices by tags (can be specified multiple times, all must match)")
	snapCmd.Flags().StringVar(&snapOpts.filterChip, "filter-chip", "", "Filter devices by chip type (e.g. ESP32-S3)")
	snapCmd.Flags().StringVar(&snapOpts.filterAlias, "filter-alias", "", "Filter devices by alias (e.g. production-esp1)")

	rootCmd.AddCommand(snapCmd)
}

func runSnapCmd(cmd *cobra.Command, args []string) error {
	// Client mode (run snap against network devices from espbrew.toml) is
	// checked before --cluster: --cluster may already be populated from the
	// ESPBREW_CLUSTER environment variable, and an explicit --config must take
	// precedence so a client can snap a board over IP even when a cluster is
	// configured.
	if snapOpts.configPath != "" {
		return runConfigSnap()
	}
	if snapOpts.clusterURL != "" {
		return runClusterSnap()
	}
	return runLocalSnap()
}

// runConfigSnap is the client mode for snap: it reads espbrew.toml, selects the
// network devices (endpoints) matching the filter, and drives each one over the
// network. Each network device's endpoint becomes the cluster URL, so the shared
// cluster-snap machinery (device selection, flash, monitor+capture) runs
// unchanged against the remote board. This lets a client run snap against a board
// that is not registered on a leader — you just point espbrew.toml at it, e.g.:
//
//	espbrew snap --config espbrew.toml --filter-tag s3-box-3
func runConfigSnap() error {
	f := networkDeviceFilter{
		boardModel: snapOpts.filterBoardModel,
		chipType:   snapOpts.filterChip,
		alias:      snapOpts.filterAlias,
		tags:       snapOpts.filterTags,
	}

	netDevices, err := resolveNetworkDevices(snapOpts.configPath, f)
	if err != nil {
		return err
	}
	if len(netDevices) == 0 {
		return fmt.Errorf("no network devices in %s match the filter (use --filter-board/--filter-tag/--filter-chip/--filter-alias)",
			config.ResolveConfigPath(snapOpts.configPath))
	}

	// The tags/alias/chip in espbrew.toml select the endpoint (the board on the
	// network). The remote board's own target is independent, so clear the
	// filters before driving the endpoint: the endpoint is expected to host the
	// target we want, and runClusterSnap then picks its first available device.
	savedAlias, savedTags, savedChip, savedBoard := snapOpts.filterAlias, snapOpts.filterTags, snapOpts.filterChip, snapOpts.filterBoardModel
	snapOpts.filterAlias, snapOpts.filterTags, snapOpts.filterChip, snapOpts.filterBoardModel = "", nil, "", ""
	defer func() {
		snapOpts.filterAlias, snapOpts.filterTags, snapOpts.filterChip, snapOpts.filterBoardModel = savedAlias, savedTags, savedChip, savedBoard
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
			Str("chip", d.ChipType).
			Strs("tags", d.Tags).
			Msg("Snap target network device")

		prevCluster := snapOpts.clusterURL
		snapOpts.clusterURL = endpoint
		err := runClusterSnap()
		snapOpts.clusterURL = prevCluster

		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func runLocalSnap() error {
	// Resolve device from inventory if --device specified
	if snapOpts.deviceID != "" {
		port, err := resolveSnapDevice()
		if err != nil {
			return err
		}
		snapOpts.port = port
	}

	if snapOpts.port == "" {
		scanner := device.NewScanner()
		espPorts, err := scanner.ScanESP()
		if err != nil || len(espPorts) == 0 {
			return fmt.Errorf("--port required or no ESP devices found")
		}
		snapOpts.port = espPorts[0].Path
		log.Info().Str("auto_port", snapOpts.port).Msg("Auto-detected ESP device")
	}

	// Detect firmware if not specified
	if snapOpts.firmware == "" && !snapOpts.skipFlash {
		fw, err := detectFirmware()
		if err != nil {
			log.Warn().Err(err).Msg("Could not auto-detect firmware")
			return fmt.Errorf("please specify --firmware or --skip-flash")
		}
		snapOpts.firmware = fw
		log.Info().Str("firmware", snapOpts.firmware).Msg("Auto-detected firmware")
	}

	// Create snap executor with resolved parameters
	duration := time.Duration(snapOpts.duration) * time.Second
	executor := snap.NewExecutor(snapOpts.port, duration)

	// Configure executor with flag options
	executor.SetBaudRate(snapOpts.baud)
	executor.SetCameraID(snapOpts.camera)
	executor.SetNoCapture(snapOpts.noCapture)
	executor.SetNoMonitor(snapOpts.noMonitor)
	executor.SetDisplayPreset(snapOpts.displayPreset)
	executor.SetFramebuffer(!snapOpts.noFramebuffer)

	// Run the snapshot workflow
	result, err := executor.Run(context.Background())
	if err != nil {
		return fmt.Errorf("snapshot failed: %w", err)
	}

	// Handle nil result case (error during execution)
	if result == nil {
		log.Error().Msg("Snapshot returned nil result")
		return fmt.Errorf("internal error: nil result from executor")
	}

	// Get snap directory (create default if not specified)
	snapDir, err := getSnapDir()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to create snap directory")
	}

	// Save logs to file
	if snapDir != "" && len(result.Logs) > 0 {
		if err := saveSnapLogs(result.Metadata.SnapID, result.Logs, snapDir); err != nil {
			log.Warn().Err(err).Msg("Failed to save logs")
		}
	}

	// Save the framebuffer extracted from the serial log, if any.
	if snapDir != "" && result.Framebuffer != nil && len(result.Framebuffer.PNGData) > 0 {
		fbPath := filepath.Join(snapDir, fmt.Sprintf("framebuffer-%s.png", result.Metadata.SnapID))
		if err := os.WriteFile(fbPath, result.Framebuffer.PNGData, 0644); err != nil {
			log.Warn().Err(err).Msg("Failed to save framebuffer")
		} else {
			fmt.Printf("Saved framebuffer: %s (%dx%d %s)\n", fbPath, result.Framebuffer.Width, result.Framebuffer.Height, result.Framebuffer.Fourcc)
		}
	}

	// Create output handler with snap directory
	if snapDir != "" {
		handler := snap.NewHandler(snap.OutputFormatText, os.Stdout, snapDir)
		if writeErr := handler.Write(result); writeErr != nil {
			log.Warn().Err(writeErr).Msg("Failed to write output")
		}

		// Print saved file paths
		imagePath := fmt.Sprintf("%s/snap-%s.jpg", snapDir, result.Metadata.SnapID)
		metaPath := fmt.Sprintf("%s/snap-%s.json", snapDir, result.Metadata.SnapID)
		logsPath := fmt.Sprintf("%s/snap-%s.log", snapDir, result.Metadata.SnapID)

		if len(result.ImageData) > 0 {
			fmt.Printf("Saved image:    %s\n", imagePath)
		}
		fmt.Printf("Saved metadata: %s\n", metaPath)
		if len(result.Logs) > 0 {
			fmt.Printf("Saved logs:     %s\n", logsPath)
		}
		fmt.Printf("Snap directory: %s\n", snapDir)
	} else {
		// Create output handler based on --output flag
		handler, outputErr := createSnapOutputHandler()
		if outputErr != nil {
			return fmt.Errorf("failed to create output handler: %w", outputErr)
		}

		// Write result using handler
		if writeErr := handler.Write(result); writeErr != nil {
			log.Warn().Err(writeErr).Msg("Failed to write output")
		}
	}

	// Create a zip archive of the snap output directory if requested. This gives
	// callers a portable, dependency-free way to package artifacts without
	// relying on an external `zip` binary that may be absent from a minimal CI
	// image.
	if snapOpts.zip != "" {
		if snapDir == "" {
			log.Warn().Msg("--zip requested but no snap output directory was produced; skipping archive")
		} else if n, zipErr := snap.ZipDirectory(snapOpts.zip, snapDir); zipErr != nil {
			log.Warn().Err(zipErr).Msg("Failed to create snap archive")
		} else {
			log.Info().Str("archive", snapOpts.zip).Int("files", n).Msg("Snap archive created")
			fmt.Printf("Saved archive:  %s (%d files)\n", snapOpts.zip, n)
		}
	}

	// Log result summary
	log.Info().
		Str("snap_id", result.Metadata.SnapID).
		Str("status", string(result.Metadata.Status)).
		Int64("duration_ms", result.Metadata.Duration).
		Int("log_count", len(result.Logs)).
		Int("image_size", len(result.ImageData)).
		Msg("Snapshot completed")

	// Return appropriate exit code based on result status
	if result.Metadata.Status == snap.SnapStatusFailed {
		return fmt.Errorf("snapshot failed: %s", result.Metadata.Error)
	}

	return nil
}

func runClusterSnap() error {
	client := cluster.NewClient(snapOpts.clusterURL)

	// Set longer timeout for snap operations (duration + capture + overhead)
	snapTimeout := time.Duration(snapOpts.duration)*time.Second + 30*time.Second
	client.SetTimeout(snapTimeout)

	// Resolve the target device against the CLUSTER, not the client's local
	// inventory: the server is the single source of truth. Selection mirrors
	// monitor — --filter-alias/--chip/--board/--tag are the shared filters and
	// --port/--device are explicit selectors. Resolving on the cluster is what
	// makes `snap --cluster --device/--filter-alias <alias>` work for a board
	// that lives on a remote node.
	var (
		devicePath       string
		resolvedDeviceID string
	)
	if snapOpts.port != "" {
		// Explicit path: use it directly (the server resolves it by path).
		devicePath = snapOpts.port
		resolvedDeviceID = snapOpts.port
	} else {
		devices, err := client.ListDevices()
		if err != nil {
			return fmt.Errorf("list devices: %w", err)
		}

		d, err := selectClusterDevice(devices, snapOpts.filterBoardModel, snapOpts.filterChip, snapOpts.filterAlias, snapOpts.filterTags, snapOpts.deviceID)
		if err != nil {
			return err
		}
		devicePath = d.Path
		resolvedDeviceID = d.DeviceID
		if resolvedDeviceID == "" {
			resolvedDeviceID = devicePath
		}
		log.Info().
			Str("device", devicePath).
			Str("device_id", resolvedDeviceID).
			Msg("Selected device from cluster")
	}

	// Detect build artifacts if not specified
	var artifacts *project.BuildArtifacts
	if snapOpts.firmware == "" && !snapOpts.skipFlash {
		var err error
		artifacts, err = detectBuildArtifacts()
		if err != nil {
			log.Warn().Err(err).Msg("Could not auto-detect build artifacts")
			return fmt.Errorf("please specify --firmware or --skip-flash")
		}
		// Use app as firmware for hash check compatibility
		snapOpts.firmware = artifacts.App
		log.Info().
			Str("bootloader", artifacts.Bootloader).
			Str("partitions", artifacts.Partitions).
			Str("app", artifacts.App).
			Msg("Auto-detected build artifacts")
	}

	// Step 1: Check flash hash if firmware is specified and not skipping flash
	flashNeeded := false
	if !snapOpts.skipFlash && snapOpts.firmware != "" {
		log.Info().
			Str("device_id", resolvedDeviceID).
			Str("firmware", snapOpts.firmware).
			Msg("Checking flash hash")

		hashCheckReq := cluster.FlashHashCheckRequest{
			Firmware: snapOpts.firmware,
			Chip:     "esp32s3", // Default chip type
		}
		hashResp, err := client.CheckFlashHash(resolvedDeviceID, hashCheckReq)
		if err != nil {
			log.Warn().Err(err).Msg("Hash check failed, will flash")
			flashNeeded = true
		} else {
			if hashResp.Match && !snapOpts.forceFlash {
				log.Info().
					Str("device_hash", hashResp.DeviceHash).
					Str("firmware_hash", hashResp.FirmwareHash).
					Msg("Firmware hash matches, skipping flash")
				flashNeeded = false
			} else {
				log.Info().
					Bool("match", hashResp.Match).
					Bool("force_flash", snapOpts.forceFlash).
					Msg("Flash needed")
				flashNeeded = true
			}
		}
	}

	// Step 2: Multi-image flash if needed
	if !snapOpts.skipFlash && (flashNeeded || snapOpts.forceFlash) {
		// Determine which images to flash
		type imageToFlash struct {
			name   string
			path   string
			offset int
		}
		var images []imageToFlash

		// If artifacts detected, use multi-image mode
		if artifacts != nil {
			if artifacts.Bootloader != "" {
				images = append(images, imageToFlash{name: "bootloader", path: artifacts.Bootloader, offset: 0x0})
			}
			if artifacts.Partitions != "" {
				images = append(images, imageToFlash{name: "partitions", path: artifacts.Partitions, offset: 0x8000})
			}
			if artifacts.App != "" {
				images = append(images, imageToFlash{name: "app", path: artifacts.App, offset: 0x10000})
			}
		} else if snapOpts.firmware != "" {
			// Single firmware mode
			images = append(images, imageToFlash{name: "firmware", path: snapOpts.firmware, offset: 0x10000})
		}

		if len(images) == 0 {
			return fmt.Errorf("no images to flash")
		}

		log.Info().Int("images", len(images)).Str("device", devicePath).Msg("Multi-image flash via cluster")

		// Flash each image sequentially. A failed attempt is retried: a flash can
		// cascade when a block is lost to RX-FIFO overflow, stranding the bootloader
		// so it leaves download mode and a plain re-send cannot recover. Re-submitting
		// the job re-triggers the leader's power-cycle (wakeDeviceForFlash), which
		// re-enters bootloader reliably, so retrying the whole job is what recovers.
		for i, img := range images {
			log.Info().
				Str("image", img.name).
				Str("path", img.path).
				Int("offset", img.offset).
				Int("index", i+1).
				Int("total", len(images)).
				Msg("Uploading to cluster")

			// Upload the firmware once; the returned FileID is reused on retries so
			// we do not re-upload on every power-cycle-coordinated retry.
			uploadResp, err := client.UploadFirmware(img.path)
			if err != nil {
				return fmt.Errorf("upload %s: %w", img.name, err)
			}
			fileID := uploadResp.FileID

			var flashErr error
			for attempt := 0; attempt < maxFlashRetries; attempt++ {
				if attempt > 0 {
					log.Info().
						Int("attempt", attempt+1).
						Int("max", maxFlashRetries).
						Str("image", img.name).
						Msg("Retrying flash after power-cycle reset")
				}

				submitReq := cluster.FlashSubmitRequest{
					DevicePath: devicePath,
					FileID:     fileID,
					ClientID:   "espbrew-snap",
					Offset:     img.offset,
				}

				flashResp, submitErr := client.SubmitFlash(submitReq)
				if submitErr != nil {
					flashErr = fmt.Errorf("submit flash %s: %w", img.name, submitErr)
					log.Error().Err(flashErr).Str("image", img.name).Msg("Flash submit failed")
					continue
				}

				// Wait for completion.
				progressClient, perr := client.ConnectProgress(flashResp.JobID)
				if perr != nil {
					flashErr = fmt.Errorf("connect progress: %w", perr)
					log.Error().Err(flashErr).Str("image", img.name).Msg("Flash progress stream failed")
					continue
				}

				var completeErr error
				completed := false
				streamErr := progressClient.Stream(func(msg cluster.ProgressMessage) {
					switch msg.Type {
					case "progress":
						displaySnapProgressBar(msg.Progress, msg.Status)
					case "complete":
						completed = true
						if msg.Status != "completed" {
							completeErr = fmt.Errorf("%s", msg.Error)
						}
					}
				})
				progressClient.Close()

				if streamErr != nil {
					flashErr = streamErr
					continue
				}
				if !completed {
					flashErr = fmt.Errorf("flash job did not complete successfully")
					continue
				}
				if completeErr != nil {
					flashErr = completeErr
					continue
				}

				log.Info().Str("image", img.name).Msg("Flash completed successfully")
				break
			}

			if flashErr != nil {
				return flashErr
			}
		}

		log.Info().Msg("All images flashed successfully")
	}

	// Step 3: Snap (monitor+capture only) - uses resolvedDeviceID from earlier.
	// --no-capture tells the SERVER to skip the camera while serial monitoring
	// (and framebuffer extraction) still runs — mirroring local-mode semantics
	// where --no-capture only disables the camera.
	snapReq := cluster.SnapRequest{
		DeviceID:    resolvedDeviceID,
		Duration:    snapOpts.duration,
		CameraID:    snapOpts.camera,
		SkipFlash:   true, // Snap only does monitor+capture, flash is done separately
		Framebuffer: !snapOpts.noFramebuffer,
		SkipCapture: snapOpts.noCapture,
		SkipMonitor: snapOpts.noMonitor,
	}

	log.Info().
		Str("device_id", resolvedDeviceID).
		Int("duration", snapReq.Duration).
		Str("camera_id", snapReq.CameraID).
		Msg("Executing snap (monitor+capture) via cluster API")

	// Execute snap request
	snapResp, err := client.ExecuteSnap(snapReq)
	if err != nil {
		return fmt.Errorf("execute snap: %w", err)
	}

	// Handle snap response
	fmt.Printf("Snap ID:  %s\n", snapResp.SnapID)
	fmt.Printf("Status:   %s\n", snapResp.Status)

	if snapResp.Error != "" {
		log.Error().Str("error", snapResp.Error).Msg("Snap completed with errors")
		return fmt.Errorf("snap failed: %s", snapResp.Error)
	}

	// Get snap directory (create default if not specified)
	snapDir, err := getSnapDir()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to create snap directory")
	}

	// Save image if available
	if snapDir != "" && snapResp.ImageData != nil && len(snapResp.ImageData) > 0 {
		imagePath := filepath.Join(snapDir, fmt.Sprintf("snap-%s.jpg", snapResp.SnapID))
		if err := os.WriteFile(imagePath, snapResp.ImageData, 0644); err != nil {
			log.Warn().Err(err).Msg("Failed to save image")
		} else {
			fmt.Printf("Saved image:    %s\n", imagePath)
		}
	}

	// Save the framebuffer extracted from the serial log, if any.
	if snapDir != "" && len(snapResp.FramebufferData) > 0 {
		fbPath := filepath.Join(snapDir, fmt.Sprintf("framebuffer-%s.png", snapResp.SnapID))
		if err := os.WriteFile(fbPath, snapResp.FramebufferData, 0644); err != nil {
			log.Warn().Err(err).Msg("Failed to save framebuffer")
		} else {
			meta := snapResp.Metadata
			if meta != nil && meta.FramebufferWidth > 0 {
				fmt.Printf("Saved framebuffer: %s (%dx%d %s)\n", fbPath, meta.FramebufferWidth, meta.FramebufferHeight, meta.FramebufferFourcc)
			} else {
				fmt.Printf("Saved framebuffer: %s\n", fbPath)
			}
		}
	}

	// Save logs if available
	if snapDir != "" && snapResp.Logs != nil && len(snapResp.Logs) > 0 {
		// Convert cluster logs to snap logs format
		snapLogs := convertClusterLogsToSnapLogs(snapResp.Logs)
		if err := saveSnapLogs(snapResp.SnapID, snapLogs, snapDir); err != nil {
			log.Warn().Err(err).Msg("Failed to save logs")
		} else {
			logPath := filepath.Join(snapDir, fmt.Sprintf("snap-%s.log", snapResp.SnapID))
			fmt.Printf("Saved logs:     %s (%d entries)\n", logPath, len(snapResp.Logs))
		}
	}

	// Save metadata if available
	if snapDir != "" && snapResp.Metadata != nil {
		metaPath := filepath.Join(snapDir, fmt.Sprintf("snap-%s.json", snapResp.SnapID))
		metaData, err := json.MarshalIndent(snapResp.Metadata, "", "  ")
		if err != nil {
			log.Warn().Err(err).Msg("Failed to marshal metadata")
		} else {
			if err := os.WriteFile(metaPath, metaData, 0644); err != nil {
				log.Warn().Err(err).Msg("Failed to save metadata")
			} else {
				fmt.Printf("Saved metadata: %s\n", metaPath)
			}
		}

		fmt.Printf("Snap directory: %s\n", snapDir)
	} else if snapResp.Metadata != nil && snapResp.Metadata.LogEntryCount > 0 {
		fmt.Printf("Log entries: %d\n", snapResp.Metadata.LogEntryCount)
	}

	// Create a zip archive of the snap output directory if requested. See
	// runLocalSnap for the rationale (portable, dependency-free artifact
	// packaging without an external `zip`).
	if snapOpts.zip != "" {
		if snapDir == "" {
			log.Warn().Msg("--zip requested but no snap output directory was produced; skipping archive")
		} else if n, zipErr := snap.ZipDirectory(snapOpts.zip, snapDir); zipErr != nil {
			log.Warn().Err(zipErr).Msg("Failed to create snap archive")
		} else {
			log.Info().Str("archive", snapOpts.zip).Int("files", n).Msg("Snap archive created")
			fmt.Printf("Saved archive:  %s (%d files)\n", snapOpts.zip, n)
		}
	}

	log.Info().
		Str("snap_id", snapResp.SnapID).
		Str("status", snapResp.Status).
		Msg("Cluster snap completed")

	return nil
}

// detectFirmware auto-detects firmware path from current project
func detectFirmware() (string, error) {
	artifacts, err := detectBuildArtifacts()
	if err != nil {
		return "", err
	}
	if artifacts.App == "" {
		return "", fmt.Errorf("no application binary found")
	}
	return artifacts.App, nil
}

// detectBuildArtifacts auto-detects all build artifacts from current project
func detectBuildArtifacts() (*project.BuildArtifacts, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get working directory: %w", err)
	}

	projType, detector := projectRegistry.Detect(cwd)
	if projType == project.ProjectTypeNone {
		return nil, fmt.Errorf("no supported project detected")
	}

	log.Info().Str("type", string(projType)).Str("dir", cwd).Msg("Detected project")

	buildDir, err := detector.FindBuildDir(cwd)
	if err != nil {
		return nil, fmt.Errorf("find build directory: %w", err)
	}

	artifacts, err := detector.GetArtifacts(buildDir)
	if err != nil {
		return nil, fmt.Errorf("get artifacts: %w", err)
	}

	return artifacts, nil
}

// resolveSnapDevice resolves device identifier to port path using inventory for snap command
func resolveSnapDevice() (string, error) {
	if snapOpts.deviceID == "" {
		return "", fmt.Errorf("no device identifier specified")
	}

	inv, err := inventory.NewInventory()
	if err != nil {
		return "", fmt.Errorf("load inventory: %w", err)
	}

	dev, err := findDevice(inv, snapOpts.deviceID)
	if err != nil {
		return "", err
	}

	if dev.LastPath == "" {
		return "", fmt.Errorf("device %s has no recorded path (probe device first)", dev.DeviceID)
	}

	log.Info().Str("device_id", dev.DeviceID).Str("path", dev.LastPath).Msg("Resolved device from inventory")
	return dev.LastPath, nil
}

func displaySnapProgressBar(progress int, status string) {
	const barWidth = 40
	filled := int(float64(progress) / 100.0 * float64(barWidth))
	bar := ""
	for i := 0; i < barWidth; i++ {
		if i < filled {
			bar += "="
		} else {
			bar += " "
		}
	}
	fmt.Printf("\r[%s] %d%% %s", bar, progress, status)
}

// createSnapOutputHandler creates an output handler based on --output flag.
// It parses the format from the flag and determines the output destination.
func createSnapOutputHandler() (*snap.Handler, error) {
	// Parse format from --output flag
	format := parseSnapOutputFormat()

	// Determine output writer (stdout or file)
	var output io.Writer = os.Stdout

	// If --output specifies a file (not just a format), open it for writing
	if snapOpts.output != "" && !isFormatOnly(snapOpts.output) {
		f, err := os.Create(snapOpts.output)
		if err != nil {
			return nil, fmt.Errorf("create output file: %w", err)
		}
		output = f
	}

	// Create handler with format, output, and save-dir
	return snap.NewHandler(format, output, snapOpts.saveDir), nil
}

// parseSnapOutputFormat parses the output format from the --output flag.
// Rules:
// - If --output ends with .json, use JSON format
// - If --output is "json", use JSON format
// - If --output is "text", use text format
// - If --output is "compact", use compact format
// - Default: text format to stdout
func parseSnapOutputFormat() snap.OutputFormat {
	output := snapOpts.output

	// If output is empty, default to text
	if output == "" {
		return snap.OutputFormatText
	}

	// If output ends with .json, use JSON format
	if strings.HasSuffix(output, ".json") {
		return snap.OutputFormatJSON
	}

	// Check for explicit format names
	switch strings.ToLower(output) {
	case "json":
		return snap.OutputFormatJSON
	case "text":
		return snap.OutputFormatText
	case "compact":
		return snap.OutputFormatCompact
	default:
		// Default to text format for unrecognized values
		return snap.OutputFormatText
	}
}

// isFormatOnly returns true if the output string is just a format specifier
// (like "json", "text", "compact") rather than a file path.
func isFormatOnly(output string) bool {
	switch strings.ToLower(output) {
	case "json", "text", "compact":
		return true
	default:
		return false
	}
}

// getSnapDir returns the snap directory, creating default if not specified.
// If --save-dir is specified, uses that directly.
// Otherwise, creates timestamped directory under ./snap/.
func getSnapDir() (string, error) {
	if snapOpts.saveDir != "" {
		// User specified directory. Create it so the WriteFile/os.Create calls
		// below (image, logs, metadata) do not fail with "no such file or
		// directory" when the caller passes a fresh --save-dir that does not
		// exist yet.
		if err := os.MkdirAll(snapOpts.saveDir, 0755); err != nil {
			return "", fmt.Errorf("create save directory: %w", err)
		}
		return snapOpts.saveDir, nil
	}

	// Create default snap directory structure in working directory
	baseDir := "snap"
	if err := os.MkdirAll(baseDir, 0755); err != nil {
		return "", fmt.Errorf("create snap base directory: %w", err)
	}

	// Create timestamped subdirectory
	timestamp := time.Now().Format("2006-01-02_15-04-05")
	snapDir := filepath.Join(baseDir, timestamp)

	if err := os.MkdirAll(snapDir, 0755); err != nil {
		return "", fmt.Errorf("create snap directory: %w", err)
	}

	return snapDir, nil
}

// saveSnapLogs saves serial log entries to a text file.
func saveSnapLogs(snapID string, logs []snap.SerialLogEntry, snapDir string) error {
	if len(logs) == 0 {
		return nil
	}

	logPath := filepath.Join(snapDir, fmt.Sprintf("snap-%s.log", snapID))
	file, err := os.Create(logPath)
	if err != nil {
		return fmt.Errorf("create log file: %w", err)
	}
	defer file.Close()

	// Write logs with timestamps
	for _, entry := range logs {
		timestamp := entry.Timestamp.Format("15:04:05.000")
		line := fmt.Sprintf("[%s] ", timestamp)
		if entry.Level != "" {
			line += fmt.Sprintf("[%s] ", entry.Level)
		}
		line += entry.Message + "\n"

		if _, err := file.WriteString(line); err != nil {
			return fmt.Errorf("write log entry: %w", err)
		}
	}

	return nil
}

// convertClusterLogsToSnapLogs converts cluster SerialLogEntry to snap SerialLogEntry.
func convertClusterLogsToSnapLogs(clusterLogs []cluster.SerialLogEntry) []snap.SerialLogEntry {
	if clusterLogs == nil {
		return nil
	}

	snapLogs := make([]snap.SerialLogEntry, len(clusterLogs))
	for i, log := range clusterLogs {
		snapLogs[i] = snap.SerialLogEntry{
			Timestamp: log.Timestamp,
			Message:   log.Message,
			Level:     log.Level,
			Source:    log.Source,
		}
	}
	return snapLogs
}

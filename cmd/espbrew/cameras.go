package main

import (
	"fmt"

	"github.com/georgik/espbrew-go/internal/boardcam"
	"github.com/georgik/espbrew-go/internal/camera"
	"github.com/spf13/cobra"
)

var camerasCmd = &cobra.Command{
	Use:   "cameras",
	Short: "List available cameras",
	Long: `List all available video cameras connected to the system.

Shows camera name, ID, backend, and device path for each discovered camera.

With --board, list the cameras reported by a board that speaks the espbrew
camera API over HTTP (e.g. an ESP32-S3 board) instead of the local system:

  espbrew cameras --board http://<board-ip>`,
	RunE: runCameras,
}

var camerasOpts struct {
	board string
}

func init() {
	camerasCmd.Flags().StringVar(&camerasOpts.board, "board", "", "Board espbrew camera API base URL (e.g. http://<board-ip>)")
	rootCmd.AddCommand(camerasCmd)
}

func runCameras(cmd *cobra.Command, args []string) error {
	if camerasOpts.board != "" {
		return runBoardCameras(camerasOpts.board)
	}

	discoverer := camera.NewDiscoverer()
	cameras, err := discoverer.Discover()
	if err != nil {
		return fmt.Errorf("discover cameras: %w", err)
	}

	if len(cameras) == 0 {
		fmt.Println("No cameras found")
		return nil
	}

	fmt.Printf("Found %d camera(s):\n\n", len(cameras))
	for i, cam := range cameras {
		fmt.Printf("%d. %s\n", i+1, cam.Name)
		fmt.Printf("   ID:     %s\n", cam.ID)
		fmt.Printf("   Backend: %s\n", cam.Backend)
		if cam.Path != "" {
			fmt.Printf("   Path:   %s\n", cam.Path)
		}
		fmt.Println()
	}

	return nil
}

// runBoardCameras lists the cameras a board reports via the espbrew camera API.
// A board with the espbrew camera API exposes exactly one camera, so there is
// nothing to select — it is simply reported here.
func runBoardCameras(boardURL string) error {
	client := boardcam.NewClient(boardURL)
	cameras, err := client.List()
	if err != nil {
		return fmt.Errorf("board cameras: %w", err)
	}

	if len(cameras) == 0 {
		fmt.Println("No cameras found on board")
		return nil
	}

	fmt.Printf("Found %d camera(s) on board %s:\n\n", len(cameras), boardURL)
	for i, cam := range cameras {
		fmt.Printf("%d. %s\n", i+1, cam.Name)
		fmt.Printf("   ID:        %s\n", cam.ID)
		fmt.Printf("   Backend:   %s\n", cam.Backend)
		fmt.Printf("   Status:    %s\n", cam.Status)
		if cam.DevicePath != "" {
			fmt.Printf("   Path:      %s\n", cam.DevicePath)
		}
		if cam.Description != "" {
			fmt.Printf("   Details:   %s\n", cam.Description)
		}
		fmt.Println()
	}

	return nil
}

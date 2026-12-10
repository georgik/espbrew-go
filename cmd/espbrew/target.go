package main

import (
	"fmt"
	"os"

	"github.com/georgik/espbrew-go/internal/cluster"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

// targetCmd groups operations that act on the espbrew-target — the ESP32 board
// attached to an espbrew-node's USB host port.  (The espbrew-node is the
// network-attached flasher itself; the espbrew-target is the board it flashes /
// monitors / resets.)
var targetCmd = &cobra.Command{
	Use:   "target",
	Short: "Manage the espbrew-target attached to an espbrew-node",
	Long: `Operations on the espbrew-target — the ESP32 board plugged into an
espbrew-node's USB host port.

An espbrew-node is the network-attached flasher (it serves the espbrew API over
Ethernet/Wi-Fi).  An espbrew-target is any ESP32 board connected to that node's
USB host port, which the node can flash, monitor, and reset.`,
}

var targetResetOpts struct {
	clusterURL string
}

var targetResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Restart (hardware-reset) the espbrew-target attached to an espbrew-node",
	Long: `Hardware-reset (restart) the espbrew-target board attached to an espbrew-node.

The node toggles the target's reset line over its USB host port and returns
synchronously once the target has been reset.  This is the same reset the node
performs at the end of a flash session, exposed as an explicit action.

The node must be reachable at --cluster (its own endpoint, e.g.
http://192.168.88.250), not the orchestrion cluster URL.

Examples:
  # restart the target attached to the node at 192.168.88.250
  espbrew target reset --cluster http://192.168.88.250`,
	RunE: runTargetReset,
}

func init() {
	targetResetCmd.Flags().StringVar(&targetResetOpts.clusterURL, "cluster", os.Getenv("ESPBREW_CLUSTER"),
		"espbrew-node endpoint URL (e.g. http://192.168.88.250)")
	targetCmd.AddCommand(targetResetCmd)
	rootCmd.AddCommand(targetCmd)
}

func runTargetReset(cmd *cobra.Command, args []string) error {
	if targetResetOpts.clusterURL == "" {
		return usageErrf("espbrew target reset requires --cluster <espbrew-node-url> (or ESPBREW_CLUSTER)")
	}

	client := cluster.NewClient(targetResetOpts.clusterURL)
	log.Info().Str("node", targetResetOpts.clusterURL).Msg("Requesting espbrew-target reset")

	resp, err := client.ResetTarget()
	if err != nil {
		return fmt.Errorf("target reset failed: %w", err)
	}

	log.Info().Str("status", resp.Status).Str("message", resp.Message).Msg("espbrew-target reset complete")
	fmt.Fprintln(cmd.OutOrStdout(), "espbrew-target reset:", resp.Message)
	return nil
}

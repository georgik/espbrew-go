package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/georgik/espbrew-go/internal/cluster"
	"github.com/georgik/espbrew-go/internal/config"
	"github.com/georgik/espbrew-go/internal/device"
	"github.com/spf13/cobra"
)

var devicesCmd = &cobra.Command{
	Use:   "devices",
	Short: "List connected serial devices",
	RunE:  runDevices,
}

var devicesOpts struct {
	clusterURL  string
	configPath  string
	json        bool
	espOnly     bool
	filterAlias string
	filterTags  []string
}

func init() {
	devicesCmd.Flags().StringVar(&devicesOpts.clusterURL, "cluster", os.Getenv("ESPBREW_CLUSTER"), "Cluster URL for remote devices")
	devicesCmd.Flags().StringVar(&devicesOpts.configPath, "config", "", "espbrew.toml path; list the network devices (http(s) endpoint) matching --filter-*, instead of scanning local ports")
	devicesCmd.Flags().BoolVar(&devicesOpts.json, "json", false, "Output as JSON")
	devicesCmd.Flags().BoolVar(&devicesOpts.espOnly, "esp", false, "Show only ESP devices")
	devicesCmd.Flags().StringVar(&devicesOpts.filterAlias, "filter-alias", "", "Filter network devices by alias")
	devicesCmd.Flags().StringSliceVar(&devicesOpts.filterTags, "filter-tag", []string{}, "Filter network devices by tags (all must match)")

	rootCmd.AddCommand(devicesCmd)
}

func runDevices(cmd *cobra.Command, args []string) error {
	if devicesOpts.configPath != "" {
		return runDevicesFromConfig()
	}
	if devicesOpts.clusterURL != "" {
		return runDevicesRemote()
	}
	return runDevicesLocal()
}

// runDevicesFromConfig lists the network devices declared in espbrew.toml that
// match the filter, so a client can see which boards on the network it can
// drive before flashing. It is the read-only counterpart of runFlashFromConfig.
func runDevicesFromConfig() error {
	f := networkDeviceFilter{
		alias: devicesOpts.filterAlias,
		tags:  devicesOpts.filterTags,
	}
	netDevices, err := resolveNetworkDevices(devicesOpts.configPath, f)
	if err != nil {
		return err
	}
	if len(netDevices) == 0 {
		fmt.Println("No network devices match")
		return nil
	}

	if devicesOpts.json {
		type netDev struct {
			Endpoint string   `json:"endpoint"`
			ID       string   `json:"id"`
			Alias    string   `json:"alias"`
			Chip     string   `json:"chip"`
			Tags     []string `json:"tags"`
		}
		out := make([]netDev, 0, len(netDevices))
		for _, d := range netDevices {
			endpoint, _ := d.NetworkBaseURL()
			out = append(out, netDev{Endpoint: endpoint, ID: d.ID, Alias: d.Alias, Chip: d.ChipType, Tags: d.Tags})
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}

	fmt.Printf("Network devices from %s:\n", config.ResolveConfigPath(devicesOpts.configPath))
	for i, d := range netDevices {
		endpoint, _ := d.NetworkBaseURL()
		fmt.Printf("[%d] %s\n", i, endpoint)
		fmt.Printf("    Alias: %s\n", d.Alias)
		if d.ChipType != "" {
			fmt.Printf("    Chip:  %s\n", d.ChipType)
		}
		fmt.Printf("    Tags:  %s\n", strings.Join(d.Tags, ", "))
	}
	return nil
}

func runDevicesLocal() error {
	scanner := device.NewScanner()

	var ports []interface{}

	if devicesOpts.espOnly {
		espPorts, err := scanner.ScanESP()
		if err != nil {
			return fmt.Errorf("scan ESP devices: %w", err)
		}
		for _, p := range espPorts {
			portInfo := map[string]interface{}{
				"path":   p.Path,
				"vid":    fmt.Sprintf("0x%04x", p.VID),
				"pid":    fmt.Sprintf("0x%04x", p.PID),
				"type":   "ESP",
				"serial": p.SerialNumber,
			}
			if p.Product != "" {
				portInfo["product"] = p.Product
			}
			if p.Manufacturer != "" {
				portInfo["manufacturer"] = p.Manufacturer
			}
			ports = append(ports, portInfo)
		}
	} else {
		allPorts, err := scanner.ScanDetailed()
		if err != nil {
			return fmt.Errorf("scan ports: %w", err)
		}
		for _, p := range allPorts {
			portInfo := map[string]interface{}{
				"path": p.Path,
			}
			if p.VID != 0 {
				portInfo["vid"] = fmt.Sprintf("0x%04x", p.VID)
			}
			if p.PID != 0 {
				portInfo["pid"] = fmt.Sprintf("0x%04x", p.PID)
			}
			if p.SerialNumber != "" {
				portInfo["serial"] = p.SerialNumber
			}
			if p.Product != "" {
				portInfo["product"] = p.Product
			}
			if p.Manufacturer != "" {
				portInfo["manufacturer"] = p.Manufacturer
			}
			ports = append(ports, portInfo)
		}
	}

	if devicesOpts.json {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(ports)
	}

	if len(ports) == 0 {
		fmt.Println("No devices found")
		return nil
	}

	for i, p := range ports {
		fmt.Printf("[%d] %v\n", i, p)
	}

	return nil
}

func runDevicesRemote() error {
	client := cluster.NewClient(devicesOpts.clusterURL)
	devices, err := client.ListDevices()
	if err != nil {
		return fmt.Errorf("list remote devices: %w", err)
	}

	if devicesOpts.json {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(devices)
	}

	if len(devices) == 0 {
		fmt.Println("No devices found")
		return nil
	}

	fmt.Printf("Devices from cluster %s:\n", devicesOpts.clusterURL)
	for i, d := range devices {
		fmt.Printf("[%d] %s\n", i, d.Path)
		fmt.Printf("    Device ID: %s\n", d.DeviceID)
		alias := strings.Join(d.Aliases, ", ")
		if alias == "" {
			alias = d.DeviceID
		}
		fmt.Printf("    Alias: %s\n", alias)
		if d.VID != "" {
			fmt.Printf("    VID: %s, PID: %s\n", d.VID, d.PID)
		}
		if d.NodeID != "" {
			fmt.Printf("    Node: %s\n", d.NodeID)
		}
		fmt.Printf("    State: %s\n", d.State)
	}

	return nil
}

package main

import (
	"fmt"

	"github.com/georgik/espbrew-go/internal/chips"
	"github.com/georgik/espbrew-go/internal/config"
	"github.com/rs/zerolog/log"
)

// networkDeviceFilter holds the tag/alias/chip/board selection criteria shared
// by the local (cluster API) and config-file device filters. It lets a client
// select a network device from espbrew.toml the same way it selects a remote
// device from a leader's API.
type networkDeviceFilter struct {
	boardModel string
	chipType   string
	alias      string
	tags       []string
}

// empty reports whether no criterion is set; callers may then fall back to
// first-available selection.
func (f networkDeviceFilter) empty() bool {
	return f.boardModel == "" && f.chipType == "" && f.alias == "" && len(f.tags) == 0
}

// matchesConfig reports whether a config-file device satisfies the filter. It
// mirrors deviceMatchesFilters for cluster.DeviceInfo but reads attributes from
// espbrew.toml (Alias, ChipType, Tags), so a network device can be selected the
// same way a remote-leader device is.
func (f networkDeviceFilter) matchesConfig(d config.DeviceConfig) bool {
	if f.boardModel != "" && d.BoardModel != f.boardModel {
		return false
	}
	// Chip comparison is spelling-insensitive: espbrew.toml may say "ESP32-S3"
	// while the CLI filter says "esp32s3". Normalize both sides.
	if f.chipType != "" && chips.NormalizeChipName(d.ChipType) != chips.NormalizeChipName(f.chipType) {
		return false
	}
	if f.alias != "" && d.Alias != f.alias {
		return false
	}
	for _, tag := range f.tags {
		found := false
		for _, dt := range d.Tags {
			if dt == tag {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// resolveNetworkDevices loads espbrew.toml at cfgPath and returns the network
// devices (those with an http(s) endpoint) whose attributes match the filter.
// It is the config-file counterpart of selectClusterDevice: instead of asking a
// remote leader for its devices, it reads them from the local espbrew.toml so a
// client can drive a board over IP without the board being registered on a
// leader. An empty filter matches every network device.
func resolveNetworkDevices(cfgPath string, f networkDeviceFilter) ([]config.DeviceConfig, error) {
	path := config.ResolveConfigPath(cfgPath)
	cfg, err := config.Load(path)
	if err != nil {
		return nil, fmt.Errorf("load config %q: %w", path, err)
	}

	var out []config.DeviceConfig
	for i := range cfg.Devices {
		d := cfg.Devices[i]
		if !d.IsNetworkDevice() {
			continue
		}
		if !f.matchesConfig(d) {
			continue
		}
		endpoint, _ := d.NetworkBaseURL()
		log.Info().
			Str("endpoint", endpoint).
			Str("alias", d.Alias).
			Str("chip", d.ChipType).
			Strs("tags", d.Tags).
			Msg("Network device from config")
		out = append(out, d)
	}
	return out, nil
}

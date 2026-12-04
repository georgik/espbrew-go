package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/georgik/espbrew-go/internal/config"
)

func TestNetworkDeviceFilterMatchesConfig(t *testing.T) {
	dev := config.DeviceConfig{
		ID:       "board-1",
		Alias:    "korvo-board",
		ChipType: "ESP32-S3",
		Tags:     []string{"s3-box-3", "network"},
	}

	cases := []struct {
		name string
		f    networkDeviceFilter
		want bool
	}{
		{"matches all tags", networkDeviceFilter{tags: []string{"s3-box-3", "network"}}, true},
		{"matches subset of tags", networkDeviceFilter{tags: []string{"s3-box-3"}}, true},
		{"missing tag", networkDeviceFilter{tags: []string{"usb"}}, false},
		{"matches alias", networkDeviceFilter{alias: "korvo-board"}, true},
		{"wrong alias", networkDeviceFilter{alias: "other"}, false},
		{"matches chip case-insensitively", networkDeviceFilter{chipType: "esp32s3"}, true},
		{"wrong chip", networkDeviceFilter{chipType: "ESP32-C3"}, false},
		{"empty filter matches", networkDeviceFilter{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.f.matchesConfig(dev); got != tc.want {
				t.Errorf("matchesConfig() = %v, want %v", got, tc.want)
			}
		})
	}
}

func writeConfig(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "espbrew.toml")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestResolveNetworkDevices(t *testing.T) {
	path := writeConfig(t, `
[[devices]]
endpoint = "http://<board-ip>"
chip = "ESP32-S3"
alias = "korvo-board"
tags = ["s3-box-3"]

[[devices]]
path = "/dev/ttyACM0"
chip = "ESP32-C3"
alias = "local-c3"
tags = ["usb"]
`)

	// Only the network device should be returned; the local /dev device is
	// skipped even though its tag matches.
	got, err := resolveNetworkDevices(path, networkDeviceFilter{tags: []string{"s3-box-3"}})
	if err != nil {
		t.Fatalf("resolveNetworkDevices: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 network device, got %d", len(got))
	}
	if got[0].Endpoint != "http://<board-ip>" {
		t.Errorf("endpoint = %q, want http://<board-ip>", got[0].Endpoint)
	}
}

func TestResolveNetworkDevicesNoMatch(t *testing.T) {
	path := writeConfig(t, `
[[devices]]
endpoint = "http://<board-ip>"
chip = "ESP32-S3"
alias = "korvo-board"
tags = ["s3-box-3"]
`)
	got, err := resolveNetworkDevices(path, networkDeviceFilter{tags: []string{"does-not-exist"}})
	if err != nil {
		t.Fatalf("resolveNetworkDevices: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 network devices, got %d", len(got))
	}
}

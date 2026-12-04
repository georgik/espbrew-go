package config

import (
	"os"
	"testing"
)

func TestIsNetworkDevice(t *testing.T) {
	cases := []struct {
		name string
		cfg  DeviceConfig
		want bool
	}{
		{"endpoint set", DeviceConfig{Endpoint: "http://192.168.1.10"}, true},
		{"https endpoint", DeviceConfig{Endpoint: "https://board.local"}, true},
		{"path is http url", DeviceConfig{Path: "http://<board-ip>"}, true},
		{"local dev path", DeviceConfig{Path: "/dev/ttyACM0"}, false},
		{"by-id path", DeviceConfig{Path: "/dev/serial/by-id/usb-…"}, false},
		{"empty", DeviceConfig{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.IsNetworkDevice(); got != tc.want {
				t.Errorf("IsNetworkDevice() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNetworkBaseURL(t *testing.T) {
	cases := []struct {
		name    string
		cfg     DeviceConfig
		wantURL string
		wantOK  bool
	}{
		{"endpoint wins over path", DeviceConfig{Endpoint: "http://10.0.0.1", Path: "http://192.168.1.1"}, "http://10.0.0.1", true},
		{"trailing slash stripped", DeviceConfig{Endpoint: "http://<board-ip>/"}, "http://<board-ip>", true},
		{"path fallback", DeviceConfig{Path: "http://<board-ip>"}, "http://<board-ip>", true},
		{"not a network device", DeviceConfig{Path: "/dev/ttyACM0"}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, gotOK := tc.cfg.NetworkBaseURL()
			if gotURL != tc.wantURL || gotOK != tc.wantOK {
				t.Errorf("NetworkBaseURL() = (%q, %v), want (%q, %v)", gotURL, gotOK, tc.wantURL, tc.wantOK)
			}
		})
	}
}

func TestDeviceConfigTagsAndBoardModel(t *testing.T) {
	// Tags and board_model must round-trip through TOML so the client can
	// select a network device by tag and the schema can describe the board.
	const src = `
[[devices]]
endpoint = "http://<board-ip>"
chip = "ESP32-S3"
board_model = "ESP32-S3-BOX-3"
alias = "korvo-board"
tags = ["s3-box-3", "network"]
`
	tmp := t.TempDir() + "/espbrew.toml"
	if err := os.WriteFile(tmp, []byte(src), 0o644); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	cfg, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Devices) != 1 {
		t.Fatalf("expected 1 device, got %d", len(cfg.Devices))
	}
	d := cfg.Devices[0]
	if d.BoardModel != "ESP32-S3-BOX-3" {
		t.Errorf("BoardModel = %q, want ESP32-S3-BOX-3", d.BoardModel)
	}
	if len(d.Tags) != 2 || d.Tags[0] != "s3-box-3" || d.Tags[1] != "network" {
		t.Errorf("Tags = %v, want [s3-box-3 network]", d.Tags)
	}
}

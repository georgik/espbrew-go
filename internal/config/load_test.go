package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
)

// A misspelled [[device]] section must be detectable: v.Unmarshal is
// non-strict, so without UnknownConfigKeys the mistake is silently dropped
// and the user sees "no devices configured" with a config that looks fine.
func TestUnknownConfigKeysMisspelledSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "espbrew.toml")
	content := "" +
		"[[device]]\n" + // misspelled: espbrew reads [[devices]]
		"path = \"/dev/ttyACM0\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Devices) != 0 {
		t.Errorf("misspelled [[device]] should not populate devices, got %d", len(cfg.Devices))
	}

	v := viper.New()
	v.SetConfigType("toml")
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	got := UnknownConfigKeys(v)
	if len(got) != 1 || got[0] != "device" {
		t.Errorf("UnknownConfigKeys() = %v, want [device]", got)
	}
}

func TestUnknownConfigKeysKnownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "espbrew.toml")
	content := "" +
		"role = \"standalone\"\n" +
		"http_port = 8080\n" +
		"[[devices]]\n" +
		"path = \"/dev/ttyACM0\"\n" +
		"[[static_peers]]\n" +
		"id = \"p1\"\n" +
		"address = \"10.0.0.2\"\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	v := viper.New()
	v.SetConfigType("toml")
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	if got := UnknownConfigKeys(v); len(got) != 0 {
		t.Errorf("UnknownConfigKeys() = %v, want none", got)
	}
}

// The shipped example config must stay in sync with knownConfigKeys: every
// top-level key it uses has to be recognized, otherwise every user who copies
// it gets spurious "unknown key" warnings.
func TestExampleConfigHasNoUnknownKeys(t *testing.T) {
	path := filepath.Join("..", "..", "espbrew-example.toml")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("espbrew-example.toml not found: %v", err)
	}
	v := viper.New()
	v.SetConfigType("toml")
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		t.Fatal(err)
	}
	if got := UnknownConfigKeys(v); len(got) != 0 {
		t.Errorf("espbrew-example.toml uses unknown top-level keys %v — update knownConfigKeys", got)
	}
}

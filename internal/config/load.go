package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/viper"
)

// ResolveConfigPath returns the explicit path, or espbrew.toml in the current
// working directory. The leader loads and writes the mapping at this path.
func ResolveConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Join(wd, "espbrew.toml")
	}
	return "espbrew.toml"
}

func Load(cfgPath string) (*ClusterConfig, error) {
	v := viper.New()
	v.SetConfigType("toml")
	cfg := Default()

	// Resolve the config file path. An explicit path wins; otherwise fall
	// back to espbrew.toml in the current working directory so the tool picks
	// up the nearest explicit device mapping.
	path := cfgPath
	if path == "" {
		if wd, err := os.Getwd(); err == nil {
			path = filepath.Join(wd, "espbrew.toml")
		}
	}
	fileRead := false
	if path != "" {
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read config %q: %w", path, err)
			}
		} else {
			fileRead = true
		}
	}

	// Warn about keys espbrew does not know. v.Unmarshal is non-strict, so a
	// misspelled section (e.g. [[device]] instead of [[devices]]) is silently
	// dropped and the user sees "no devices configured" with a config file
	// that looks perfect. Computed before AutomaticEnv so ESPBREW_* env vars
	// do not show up as unknown keys.
	if fileRead {
		for _, key := range UnknownConfigKeys(v) {
			log.Warn().
				Str("key", key).
				Str("file", path).
				Msg("Unknown key in config file — it will be ignored. Check the spelling (e.g. the section is [[devices]], not [[device]]); see espbrew-example.toml for the full schema")
		}
	}

	v.SetEnvPrefix("ESPBREW")
	v.AutomaticEnv()

	if err := v.Unmarshal(cfg); err != nil {
		return nil, err
	}

	return cfg, nil
}

// knownConfigKeys is the set of top-level espbrew.toml keys espbrew reads.
var knownConfigKeys = map[string]bool{
	"cluster_name":       true,
	"role":               true,
	"bind_address":       true,
	"http_port":          true,
	"leader_address":     true,
	"heartbeat_interval": true,
	"node_timeout":       true,
	"log_level":          true,
	"static_peers":       true,
	"peer_discovery":     true,
	"leader_candidates":  true,
	"devices":            true,
}

// UnknownConfigKeys returns the top-level keys present in the loaded config
// file that espbrew does not recognize. Nested keys ("static_peers.id") are
// reduced to their top-level segment, and duplicates are removed.
func UnknownConfigKeys(v *viper.Viper) []string {
	seen := map[string]bool{}
	var out []string
	for _, key := range v.AllKeys() {
		top := key
		if i := strings.Index(key, "."); i >= 0 {
			top = key[:i]
		}
		if knownConfigKeys[top] || seen[top] {
			continue
		}
		seen[top] = true
		out = append(out, top)
	}
	return out
}

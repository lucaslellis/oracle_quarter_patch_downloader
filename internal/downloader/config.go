package downloader

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Config mirrors config.json. Presence of keys is validated separately
// (LoadConfig) to reproduce the Python fail-fast messages.
type Config struct {
	Username                string
	Password                string
	Platforms               []string
	TargetDir               string
	IgnoredReleases         []string
	IgnoredDescriptionWords []string
}

// LoadConfig reads and validates the JSON config at path, mirroring the
// checks in main(). patchListMode corresponds to -f being passed: the
// ignored_* lists are only required (and only validated) in
// recommended-patches mode.
func LoadConfig(path string, patchListMode bool) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Invalid config file '%s' - %s", path, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("Invalid config file '%s' - %s", path, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("Invalid config file")
	}

	for _, key := range []string{"username", "password", "platforms", "target_dir"} {
		if _, ok := raw[key]; !ok {
			return nil, fmt.Errorf("Invalid config file - missing key: %s", key)
		}
	}

	var cfg Config
	// The Python side does not type-check username/password beyond
	// presence; a non-string here would only fail later at request
	// time, so reject it early with an explicit message.
	if err := json.Unmarshal(raw["username"], &cfg.Username); err != nil {
		return nil, fmt.Errorf("Invalid config file - 'username' must be a string")
	}
	if err := json.Unmarshal(raw["password"], &cfg.Password); err != nil {
		return nil, fmt.Errorf("Invalid config file - 'password' must be a string")
	}

	var platforms []string
	if err := json.Unmarshal(raw["platforms"], &platforms); err != nil ||
		(platforms == nil && strings.TrimSpace(string(raw["platforms"])) == "null") {
		return nil, fmt.Errorf("Invalid config file - 'platforms' must be a list of strings")
	}
	if platforms == nil {
		platforms = []string{}
	}
	cfg.Platforms = platforms

	if err := json.Unmarshal(raw["target_dir"], &cfg.TargetDir); err != nil ||
		strings.TrimSpace(cfg.TargetDir) == "" {
		return nil, fmt.Errorf("Invalid config file - 'target_dir' must be a non-empty string")
	}

	if !patchListMode {
		for _, key := range []string{"ignored_releases", "ignored_description_words"} {
			rawVal, ok := raw[key]
			if !ok {
				return nil, fmt.Errorf("Invalid config file - '%s' must be a list of regex strings", key)
			}
			var patterns []string
			if err := json.Unmarshal(rawVal, &patterns); err != nil ||
				(patterns == nil && strings.TrimSpace(string(rawVal)) == "null") {
				return nil, fmt.Errorf("Invalid config file - '%s' must be a list of regex strings", key)
			}
			if patterns == nil {
				patterns = []string{}
			}
			for _, pattern := range patterns {
				if _, err := regexp.Compile(pattern); err != nil {
					return nil, fmt.Errorf("Invalid config file - bad regex in '%s': %s (%s)", key, pattern, err)
				}
			}
			if key == "ignored_releases" {
				cfg.IgnoredReleases = patterns
			} else {
				cfg.IgnoredDescriptionWords = patterns
			}
		}
	}

	return &cfg, nil
}

// ResolveUsername mirrors get_ora_user: CLI flag wins, else JSON config.
func ResolveUsername(argUser, jsonUser string) string {
	if argUser != "" {
		return argUser
	}
	return jsonUser
}

// ResolvePassword mirrors get_ora_pass: CLI flag wins ("*" prompts via
// promptFn, which reads without echo in production), else JSON config.
func ResolvePassword(argPass, jsonPass string, promptFn func() (string, error)) (string, error) {
	if argPass != "" {
		if argPass == "*" {
			return promptFn()
		}
		return argPass, nil
	}
	return jsonPass, nil
}

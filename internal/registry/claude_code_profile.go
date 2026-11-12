package registry

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sync"

	log "github.com/sirupsen/logrus"
)

//go:embed models/claude_code_profile.json
var embeddedClaudeCodeProfileJSON []byte

// Claude profiles have their own source and refresh lifetime. They reuse the
// generic reader but do not depend on the Codex model catalog or its contents.
var claudeProfileUpdater = &catalogUpdater{
	fetchWithSource: catalogFetcherWithSource(embeddedClaudeCodeProfileJSON, nil, validateClaudeCodeProfile),
	publish:         publishClaudeCodeProfile,
}

// ClaudeCodeProfile is a coherent software and platform identity. A value copy
// prevents a caller from changing the profile used by other requests.
type ClaudeCodeProfile struct {
	SchemaVersion  int    `json:"schema_version"`
	UserAgent      string `json:"user_agent"`
	PackageVersion string `json:"package_version"`
	RuntimeVersion string `json:"runtime_version"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
}

var claudeCodeProfileStore struct {
	sync.RWMutex
	profile ClaudeCodeProfile
}

var (
	claudeProfileUAPattern      = regexp.MustCompile(`^claude-cli/[0-9]+\.[0-9]+\.[0-9]+ \(external, cli\)$`)
	claudeProfilePackagePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	claudeProfileRuntimePattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
)

func init() {
	// The bundled profile is checked in and tested alongside its consumers.
	if _, err := publishClaudeCodeProfile(embeddedClaudeCodeProfileJSON); err != nil {
		log.Errorf("invalid embedded Claude Code profile: %v", err)
	}
}

// GetClaudeCodeProfile returns the last validated profile, including offline defaults.
func GetClaudeCodeProfile() ClaudeCodeProfile {
	claudeCodeProfileStore.RLock()
	defer claudeCodeProfileStore.RUnlock()
	return claudeCodeProfileStore.profile
}

func parseClaudeCodeProfile(data []byte) (ClaudeCodeProfile, error) {
	var profile ClaudeCodeProfile
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return profile, fmt.Errorf("decode Claude Code profile: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return profile, fmt.Errorf("Claude Code profile must contain exactly one JSON object")
	}
	if profile.SchemaVersion != 1 {
		return profile, fmt.Errorf("unsupported Claude Code profile schema_version %d", profile.SchemaVersion)
	}
	if !claudeProfileUAPattern.MatchString(profile.UserAgent) ||
		!claudeProfilePackagePattern.MatchString(profile.PackageVersion) ||
		!claudeProfileRuntimePattern.MatchString(profile.RuntimeVersion) {
		return profile, fmt.Errorf("Claude Code profile requires a CLI user_agent and valid package/runtime versions")
	}
	switch profile.OS {
	case "MacOS", "Linux", "Windows", "FreeBSD", "Other::":
	default:
		return profile, fmt.Errorf("unsupported Claude Code profile OS %q", profile.OS)
	}
	switch profile.Arch {
	case "arm64", "x64", "x86", "arm", "Other::":
	default:
		return profile, fmt.Errorf("unsupported Claude Code profile arch %q", profile.Arch)
	}
	return profile, nil
}

func validateClaudeCodeProfile(data []byte) error {
	_, err := parseClaudeCodeProfile(data)
	return err
}

func publishClaudeCodeProfile(data []byte) ([]string, error) {
	profile, err := parseClaudeCodeProfile(data)
	if err != nil {
		return nil, err
	}
	claudeCodeProfileStore.Lock()
	claudeCodeProfileStore.profile = profile
	claudeCodeProfileStore.Unlock()
	return nil, nil
}

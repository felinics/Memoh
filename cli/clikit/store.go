package clikit

import (
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	// DefaultProfile is the profile name used when none is selected.
	DefaultProfile = "default"
	configFileName = "config.json"
	configFileMode = 0o600
	configDirMode  = 0o700
)

// Profile is one named set of connection settings and credentials.
type Profile struct {
	// Server is the server origin.
	Server string `json:"server,omitempty"`
	// Token is the stored bearer credential.
	Token string `json:"token,omitempty"`
	// TokenID identifies the stored credential server-side, when known.
	TokenID string `json:"token_id,omitempty"`
	// TenantID is the selected tenant identifier, when the server is multi-tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// Subject is a display label for the signed-in principal.
	Subject string `json:"subject,omitempty"`
	// ExpiresAt is the credential expiry, when known.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Extra holds application-specific settings.
	Extra map[string]string `json:"extra,omitempty"`
}

// Config is the on-disk multi-profile document.
type Config struct {
	// CurrentProfile is the profile used when none is selected explicitly.
	CurrentProfile string `json:"current_profile,omitempty"`
	// Profiles maps profile names to settings.
	Profiles map[string]*Profile `json:"profiles,omitempty"`
}

// Store persists Config as JSON under an XDG configuration directory.
type Store struct {
	// Path is the absolute configuration file path.
	Path string
}

// NewStore returns a Store for $XDG_CONFIG_HOME/<dir>/config.json, falling back to
// $HOME/.config/<dir>/config.json.
func NewStore(dir string, getenv func(string) string) (*Store, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	base := getenv("XDG_CONFIG_HOME")
	if base == "" {
		home := getenv("HOME")
		if home == "" {
			var err error
			if home, err = os.UserHomeDir(); err != nil {
				return nil, Configf("cannot locate configuration directory: %v", err)
			}
		}
		base = filepath.Join(home, ".config")
	}
	return &Store{Path: filepath.Join(base, dir, configFileName)}, nil
}

// Profile returns the named profile, creating it when absent. An empty name selects
// CurrentProfile, then DefaultProfile.
func (c *Config) Profile(name string) *Profile {
	name = c.ResolveName(name)
	if c.Profiles == nil {
		c.Profiles = map[string]*Profile{}
	}
	p, ok := c.Profiles[name]
	if !ok {
		p = &Profile{}
		c.Profiles[name] = p
	}
	return p
}

// LookupProfile returns the named profile without mutating c. An empty name resolves via ResolveName.
func (c *Config) LookupProfile(name string) (*Profile, bool) {
	if c == nil || c.Profiles == nil {
		return nil, false
	}
	p, ok := c.Profiles[c.ResolveName(name)]
	if !ok || p == nil {
		return nil, false
	}
	return p, true
}

// DeleteProfile removes the named profile from c, clearing CurrentProfile if it matched.
func (c *Config) DeleteProfile(name string) bool {
	if c == nil || c.Profiles == nil {
		return false
	}
	resolved := c.ResolveName(name)
	if _, ok := c.Profiles[resolved]; !ok {
		return false
	}
	delete(c.Profiles, resolved)
	if c.CurrentProfile == resolved {
		c.CurrentProfile = ""
	}
	return true
}

// ProfileNames returns all stored profile names in sorted order.
func (c *Config) ProfileNames() []string {
	if c == nil || len(c.Profiles) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(c.Profiles))
}

// ResolveName returns name, or CurrentProfile, or DefaultProfile.
func (c *Config) ResolveName(name string) string {
	switch {
	case name != "":
		return name
	case c != nil && c.CurrentProfile != "":
		return c.CurrentProfile
	default:
		return DefaultProfile
	}
}

// Load reads the configuration; a missing file yields an empty Config.
func (s *Store) Load() (*Config, error) {
	raw, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return &Config{}, nil
	}
	if err != nil {
		return nil, Configf("read %s: %v", s.Path, err)
	}
	cfg := &Config{}
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, Configf("parse %s: %v", s.Path, err)
	}
	return cfg, nil
}

// Save atomically writes cfg with 0600 permissions inside a 0700 directory.
func (s *Store) Save(cfg *Config) error {
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return Configf("create %s: %v", dir, err)
	}
	raw, err := json.Marshal(cfg, json.Deterministic(true))
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(s.Path, raw, configFileMode); err != nil {
		return Configf("%v", err)
	}
	return nil
}

// Update loads the configuration, applies fn, and saves the result.
func (s *Store) Update(fn func(cfg *Config) error) error {
	cfg, err := s.Load()
	if err != nil {
		return err
	}
	if err := fn(cfg); err != nil {
		return err
	}
	return s.Save(cfg)
}

// String returns the configuration file path.
func (s *Store) String() string { return s.Path }

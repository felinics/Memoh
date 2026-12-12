package clikit

import (
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
	// Team is the selected team identifier, when the server is multi-tenant.
	Team string `json:"team,omitempty"`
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

// ResolveName returns name, or CurrentProfile, or DefaultProfile.
func (c *Config) ResolveName(name string) string {
	switch {
	case name != "":
		return name
	case c.CurrentProfile != "":
		return c.CurrentProfile
	default:
		return DefaultProfile
	}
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
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return Configf("write %s: %v", s.Path, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := writeAndSync(tmp, raw); err != nil {
		return Configf("write %s: %v", s.Path, err)
	}
	if err := os.Rename(tmpName, s.Path); err != nil {
		return Configf("replace %s: %v", s.Path, err)
	}
	return os.Chmod(s.Path, configFileMode)
}

func writeAndSync(f *os.File, raw []byte) error {
	if err := f.Chmod(configFileMode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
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

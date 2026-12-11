// Package template provides the Golden Path reference domain module for Memoh 2.0.
package template

import "errors"

const defaultMaxItemsPerTeam = 100

// Config defines startup-validated configuration for the template domain.
type Config struct {
	MaxItemsPerTeam int `json:"max_items_per_team" doc:"Maximum number of items a single team may own"`
}

// DefaultConfig returns safe defaults for local development and tests.
func DefaultConfig() Config {
	return Config{
		MaxItemsPerTeam: defaultMaxItemsPerTeam,
	}
}

// Validate enforces domain configuration invariants at startup.
func (c Config) Validate() error {
	if c.MaxItemsPerTeam <= 0 {
		return errors.New("template: max_items_per_team must be positive")
	}
	return nil
}

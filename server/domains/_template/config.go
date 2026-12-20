// Package template provides the Golden Path reference domain module for Memoh 2.0.
package template

import "errors"

const defaultMaxItemsPerTenant = 100

// Config defines startup-validated configuration for the template domain.
type Config struct {
	MaxItemsPerTenant int `json:"max_items_per_tenant" doc:"Maximum number of items a single tenant may own"`
}

// DefaultConfig returns safe defaults for local development and tests.
func DefaultConfig() Config {
	return Config{
		MaxItemsPerTenant: defaultMaxItemsPerTenant,
	}
}

// Validate enforces domain configuration invariants at startup.
func (c Config) Validate() error {
	if c.MaxItemsPerTenant <= 0 {
		return errors.New("template: max_items_per_tenant must be positive")
	}
	return nil
}

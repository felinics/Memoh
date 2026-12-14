package events

import (
	"errors"
	"time"
)

// Config configures domain event worker delivery behavior.
type Config struct {
	// DeliverTimeout bounds each domain event subscriber delivery attempt when positive.
	DeliverTimeout time.Duration `json:"deliver_timeout,omitzero" doc:"Per-attempt timeout for domain event subscriber delivery jobs (defaults to 30s)"`
}

// DefaultConfig returns production defaults for domain event delivery.
func DefaultConfig() Config {
	return Config{
		DeliverTimeout: DefaultDeliverTimeout,
	}
}

// Validate checks that configured domain event worker timeouts are non-negative.
func (c Config) Validate() error {
	if c.DeliverTimeout < 0 {
		return errors.New("events: deliver_timeout must not be negative")
	}
	return nil
}

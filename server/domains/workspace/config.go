package workspace

// Config defines workspace domain configuration.
type Config struct {
	MinimumClientRelease uint64 `json:"minimum_client_release,omitzero" doc:"Minimum release for user machine clients; zero disables upgrade requests"`
}

// DefaultConfig returns workspace defaults.
func DefaultConfig() Config { return Config{} }

// Validate checks workspace configuration before startup.
func (c Config) Validate() error {
	return nil
}

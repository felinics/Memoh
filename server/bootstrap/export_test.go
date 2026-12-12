package bootstrap

// BuildOfflineRoutersAndWorkers constructs routers, ConnectRPC registrars, and worker registry with zero database or network I/O.
func BuildOfflineRoutersAndWorkers(cfg APIConfig) (*Assembly, error) {
	return Assemble(cfg, InfraDeps{})
}

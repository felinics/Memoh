package main

import (
	"context"
	"io"

	"github.com/felinics/memoh/v2/server/bootstrap"
)

const drainAgentEventsSubcommand = bootstrap.DrainAgentEventsSubcommand

func defaultOSSAgentEventsDrainConfig() bootstrap.AgentEventsDrainConfig {
	cfg := bootstrap.DefaultAgentEventsDrainConfig()
	cfg.Env = defaultProductionEnv
	cfg.Security.TransportMode = bootstrap.TransportModePrivateNetwork
	return cfg
}

func ossDrainAgentEventsOptions() bootstrap.DrainAgentEventsCommandOptions {
	return bootstrap.DrainAgentEventsCommandOptions{
		Defaults:        defaultOSSAgentEventsDrainConfig(),
		EnvPrefix:       envPrefix,
		ConfigFlagUsage: "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)",
	}
}

func runDrainAgentEventsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return bootstrap.RunDrainAgentEventsCommand(ctx, args, stdout, stderr, ossDrainAgentEventsOptions())
}

package main

import (
	"context"
	"io"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/procboot"
)

const drainAgentEventsSubcommand = procboot.DrainAgentEventsSubcommand

func defaultOSSAgentEventsDrainConfig() bootstrap.AgentEventsDrainConfig {
	cfg := bootstrap.DefaultAgentEventsDrainConfig()
	cfg.Env = defaultProductionEnv
	cfg.Security.TransportMode = bootstrap.TransportModePrivateNetwork
	return cfg
}

func ossDrainAgentEventsOptions() procboot.DrainAgentEventsCommandOptions {
	return procboot.DrainAgentEventsCommandOptions{
		Defaults:        defaultOSSAgentEventsDrainConfig(),
		EnvPrefix:       envPrefix,
		ConfigFlagUsage: "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)",
	}
}

func runDrainAgentEventsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return procboot.RunDrainAgentEventsCommand(ctx, args, stdout, stderr, ossDrainAgentEventsOptions())
}

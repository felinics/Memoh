package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"

	"github.com/felinics/memoh/v2/server/bootstrap"
)

const migrateAgentEventsSubcommand = "migrate-agent-events"

type agentEventsMigrateFunc func(ctx context.Context, cfg bootstrap.AgentEventsMigrateConfig) error

func defaultOSSAgentEventsMigrateConfig() bootstrap.AgentEventsMigrateConfig {
	cfg := bootstrap.DefaultAgentEventsMigrateConfig()
	cfg.Env = defaultProductionEnv
	cfg.Security.TransportMode = bootstrap.TransportModePrivateNetwork
	return cfg
}

func loadOSSAgentEventsMigrateConfig(cfgPath string) (bootstrap.AgentEventsMigrateConfig, error) {
	var paths []string
	if trimmed := strings.TrimSpace(cfgPath); trimmed != "" {
		paths = []string{trimmed}
	}
	return bootstrap.LoadAgentEventsMigrateConfig(defaultOSSAgentEventsMigrateConfig(), paths, envPrefix)
}

func runMigrateAgentEventsCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runMigrateAgentEventsWithRunner(ctx, args, stdout, stderr, func(c context.Context, cfg bootstrap.AgentEventsMigrateConfig) error { return cfg.Migrate(c) })
}

func runMigrateAgentEventsWithRunner(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	migrateFn agentEventsMigrateFunc,
) int {
	fs := flag.NewFlagSet(migrateAgentEventsSubcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "optional path to Memoh OSS YAML configuration file (omit to load purely from MEMOH_* environment variables)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "migrate-agent-events: unexpected positional arguments")
		return 2
	}

	cfg, err := loadOSSAgentEventsMigrateConfig(*cfgPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "migrate-agent-events: load config: %v\n", err)
		return 1
	}

	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := migrateFn(sigCtx, cfg); err != nil {
		_, _ = fmt.Fprintf(stderr, "migrate-agent-events: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "Agent events database migrations completed successfully")
	return 0
}

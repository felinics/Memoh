package main

import (
	"flag"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/tools/bench/benchlib"
)

func TestOSSBenchCLIFlagsAndScenarios(t *testing.T) {
	t.Parallel()

	var opts benchlib.CLIOptions
	fs := flag.NewFlagSet("oss-bench", flag.ContinueOnError)
	benchlib.RegisterFlags(fs, &opts)
	if err := fs.Parse([]string{"-embedded=true", "-scenario=all", "-tenants=60", "-rate=30", "-duration=3s"}); err != nil {
		t.Fatalf("parse OSS bench flags: %v", err)
	}
	if err := opts.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	got, err := opts.ResolveScenarios(ossSupportedScenarios)
	if err != nil {
		t.Fatalf("ResolveScenarios: %v", err)
	}
	if !slices.Equal(got, []string{"S1", "S4", "S5"}) {
		t.Fatalf("OSS all scenarios = %v, want [S1 S4 S5]", got)
	}
	if _, err := (benchlib.CLIOptions{Scenario: "S2"}).ResolveScenarios(ossSupportedScenarios); err == nil {
		t.Fatal("expected OSS ResolveScenarios to reject non-OSS scenario S2")
	}
}

func TestBuildEmbeddedOSSAPIConfig(t *testing.T) {
	t.Parallel()

	infra := &benchlib.DurableInfra{
		RedisConfig: redis.DefaultConfig(),
	}
	cfg := buildEmbeddedOSSAPIConfig(infra)
	if cfg.Env != "test" || !cfg.Edge.AllowLocalPlainHTTP {
		t.Fatalf("unexpected embedded OSS config env/edge: env=%q plain=%t", cfg.Env, cfg.Edge.AllowLocalPlainHTTP)
	}
	if cfg.Notifications.AppName != "Memoh" || cfg.Notifications.DefaultPageSize <= 0 {
		t.Fatalf("unexpected embedded OSS notifications config: %+v", cfg.Notifications)
	}
}

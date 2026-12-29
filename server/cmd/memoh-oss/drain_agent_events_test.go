package main

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/procboot"
)

func TestDrainRequiresTwoIsolatedWorkerTargets(t *testing.T) {
	clearMemohEnv(t)
	t.Setenv("MEMOH_AGENT_WORKER_DB__DSN", testPrimaryDSN)
	for _, tc := range []struct {
		events string
		err    error
		exit   int
	}{
		{"", nil, 1},
		{testPrimaryDSN, nil, 1},
		{testEventsDSN, nil, 0},
		{testEventsDSN, errors.New("pending listeners"), 1},
	} {
		t.Setenv("MEMOH_AGENT_EVENTS__DB__DSN", tc.events)
		opts := ossDrainAgentEventsOptions()
		opts.Drain = func(_ context.Context, cfg bootstrap.AgentEventsDrainConfig) (agentsession.DrainAgentEventsReport, error) {
			_, primary := cfg.EffectivePrimaryPool()
			if primary.DSN.ExposeSecret() != testPrimaryDSN || cfg.AgentEvents.DB.DSN.ExposeSecret() != testEventsDSN {
				t.Error("unsafe drain targets")
			}
			return agentsession.DrainAgentEventsReport{
				RelayCounted: true, IntentsCounted: true, ListenersCounted: true,
			}, tc.err
		}
		var out, diag bytes.Buffer
		code := procboot.RunDrainAgentEventsCommand(t.Context(), nil, &out, &diag, opts)
		requireMaintenanceResult(t, code, tc.exit, &out, &diag)
	}
}

package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type eventPreflight struct {
	ctx          context.Context
	logger       *slog.Logger
	start, since time.Time
	stage        string
}

// PreflightEvents returns a verified events pool or the single-DSN timer mode.
// No worker resources are handed off until the whole startup check succeeds.
func (c AgentWorkerConfig) PreflightEvents(
	parent context.Context, primary *db.Pool, singleDSN bool, logger *slog.Logger,
	open func(context.Context, db.PoolConfig) (*db.Pool, error),
) (*db.Pool, bool, error) {
	ctx, cancel := context.WithTimeout(parent, c.AgentWorker.EventPreflightTimeout)
	defer cancel()
	start := time.Now()
	p := eventPreflight{ctx: ctx, logger: logger, start: start, since: start, stage: "start"}
	err := ctx.Err()
	if err != nil {
		return nil, false, p.finish(err)
	}
	if c.AgentEvents.Enabled && open == nil {
		return nil, false, p.finish(errors.New("agent events pool opener is required"))
	}
	var pool *db.Pool
	var owner bool
	if c.AgentEvents.Enabled {
		p.begin("open_events")
		pool, err = open(ctx, ApplyAgentEventsPoolHardening(c.AgentEvents.DB, c.Env))
		if err == nil && ctx.Err() == nil {
			p.begin("store_contract")
			err = preflightAgentEventsDB(ctx, primary, pool, p.begin)
		}
	} else {
		m := agentsession.NewAgentEventsMaintenance(primary, nil)
		m.OnPreflightStage = p.begin
		if singleDSN {
			owner, err = m.VerifySingleDSN(ctx)
		} else {
			err = preflightAgentEventsDisabled(ctx, m)
		}
	}
	if err = p.finish(err); err != nil {
		if pool != nil {
			pool.Close()
		}
		return nil, false, err
	}
	return pool, owner, nil
}

func (p *eventPreflight) begin(stage string) {
	if p.stage != "start" {
		// A stage change can also mean a single-DSN fallback, not success.
		p.log("elapsed")
	}
	p.stage, p.since = stage, time.Now()
}

func (p *eventPreflight) log(result string) {
	if p.logger != nil {
		p.logger.InfoContext(p.ctx, "agent_events_preflight", slog.String("stage", p.stage),
			slog.String("result", result), slog.Duration("stage_elapsed", time.Since(p.since)),
			slog.Duration("total_elapsed", time.Since(p.start)))
	}
}

func (p *eventPreflight) finish(err error) error {
	// A synchronous log sink can consume the last of the startup budget,
	// including when a driver has already returned an ordinary error.
	if p.ctx.Err() == nil {
		switch {
		case err == nil:
			p.log("elapsed")
		case !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled):
			p.log("failed")
		}
	}
	// Drivers may report a transport error, or even success, when cancellation races the last read.
	if cause := p.ctx.Err(); cause != nil {
		err = cause
	} else if deadline, ok := p.ctx.Deadline(); ok && !time.Now().Before(deadline) {
		err = context.DeadlineExceeded
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		p.log("timeout")
		err = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		p.log("canceled")
		err = context.Canceled
	default:
		return err
	}
	return fmt.Errorf("agent events startup preflight at %s after %s: %w", p.stage, time.Since(p.start), err)
}

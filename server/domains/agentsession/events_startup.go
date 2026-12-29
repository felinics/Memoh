package agentsession

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// StartupEventPreflightOptions configures bounded startup verification of the agent events store.
type StartupEventPreflightOptions struct {
	Timeout    time.Duration
	Enabled    bool
	SingleDSN  bool
	Logger     *slog.Logger
	OpenEvents func(context.Context) (AgentEventsMaintenance, error)
}

type eventPreflight struct {
	ctx          context.Context
	logger       *slog.Logger
	start, since time.Time
	stage        string
}

// RunStartupPreflight verifies the configured events store (or disabled/single-DSN state)
// within opts.Timeout, returning whether single-DSN owner timer scanning is enabled.
// No worker resources should be handed off until this check succeeds.
func (m AgentEventsMaintenance) RunStartupPreflight(
	parent context.Context,
	opts StartupEventPreflightOptions,
) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, opts.Timeout)
	defer cancel()
	start := time.Now()
	p := eventPreflight{ctx: ctx, logger: opts.Logger, start: start, since: start, stage: "start"}
	err := ctx.Err()
	if err != nil {
		return false, p.finish(err)
	}
	if opts.Enabled && opts.OpenEvents == nil {
		return false, p.finish(errors.New("agent events pool opener is required"))
	}
	var owner bool
	if opts.Enabled {
		p.begin("open_events")
		var opened AgentEventsMaintenance
		opened, err = opts.OpenEvents(ctx)
		if err == nil && ctx.Err() == nil {
			p.begin("store_contract")
			opened.OnPreflightStage = p.begin
			err = opened.PreflightDB(ctx)
		}
	} else {
		m.OnPreflightStage = p.begin
		if opts.SingleDSN {
			owner, err = m.VerifySingleDSN(ctx)
		} else {
			err = m.PreflightDisabled(ctx)
		}
	}
	if err = p.finish(err); err != nil {
		return false, err
	}
	return owner, nil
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

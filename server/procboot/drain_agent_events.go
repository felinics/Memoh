package procboot

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
)

const (
	// DrainAgentEventsSubcommand is the shared CLI subcommand name for zero-producer event draining.
	DrainAgentEventsSubcommand = "drain-agent-events"
	// DefaultDrainAgentEventsTimeout bounds wall-clock execution of the drain-agent-events subcommand.
	DefaultDrainAgentEventsTimeout = 60 * time.Second
)

const (
	drainStageLoad int32 = iota
	drainStageValidate
	drainStageDrain
)

var (
	errEmptyDrainConfigPath = errors.New("config path must not be empty")
	drainStageLabels        = [...]string{
		drainStageLoad:     "load config",
		drainStageValidate: "validate config",
		drainStageDrain:    "drain",
	}
)

// DrainAgentEventsCommandOptions configures the shared drain-agent-events CLI pipeline.
type DrainAgentEventsCommandOptions struct {
	Defaults         bootstrap.AgentEventsDrainConfig
	EnvPrefix        string
	ConfigFlagUsage  string
	RepeatableConfig bool
	Load             func(paths []string) (bootstrap.AgentEventsDrainConfig, error)
	Validate         func(cfg bootstrap.AgentEventsDrainConfig) error
	Drain            func(ctx context.Context, cfg bootstrap.AgentEventsDrainConfig) (agentsession.DrainAgentEventsReport, error)
}

type drainPipelineOutcome struct {
	stage  int32
	report agentsession.DrainAgentEventsReport
	err    error
}

// RunDrainAgentEventsCommand executes the shared drain-agent-events CLI pipeline under SIGINT/SIGTERM
// and a hard wall-clock deadline, reporting failures with their exact failing stage.
func RunDrainAgentEventsCommand(
	ctx context.Context,
	args []string,
	stdout, stderr io.Writer,
	opts DrainAgentEventsCommandOptions,
) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	paths, timeout, ok := parseDrainAgentEventsArgs(args, stderr, opts)
	if !ok {
		return 2
	}

	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	runCtx, cancel := context.WithTimeout(sigCtx, timeout)
	defer cancel()

	return writeDrainAgentEventsOutcome(stdout, stderr, runDrainPipelineWithHardTimeout(runCtx, paths, opts))
}

func parseDrainAgentEventsArgs(
	args []string,
	stderr io.Writer,
	opts DrainAgentEventsCommandOptions,
) ([]string, time.Duration, bool) {
	fs := flag.NewFlagSet(DrainAgentEventsSubcommand, flag.ContinueOnError)
	fs.SetOutput(stderr)

	usage := strings.TrimSpace(opts.ConfigFlagUsage)
	if usage == "" {
		usage = "optional path to YAML configuration file"
	}
	var paths []string
	fs.Func("config", usage, func(value string) error {
		path := strings.TrimSpace(value)
		if !opts.RepeatableConfig {
			paths = nil
			if path == "" {
				return nil
			}
		}
		if path == "" {
			return errEmptyDrainConfigPath
		}
		paths = append(paths, path)
		return nil
	})
	timeout := fs.Duration("timeout", DefaultDrainAgentEventsTimeout, "maximum wall-clock duration for draining completion intents and verifying disable safety")

	if err := fs.Parse(args); err != nil {
		return nil, 0, false
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "drain-agent-events: unexpected positional arguments")
		return nil, 0, false
	}
	if *timeout <= 0 {
		_, _ = fmt.Fprintln(stderr, "drain-agent-events: -timeout must be positive")
		return nil, 0, false
	}
	return paths, *timeout, true
}

func runDrainPipelineWithHardTimeout(
	ctx context.Context,
	paths []string,
	opts DrainAgentEventsCommandOptions,
) drainPipelineOutcome {
	var stage atomic.Int32
	if err := ctx.Err(); err != nil {
		return drainPipelineOutcome{stage: drainStageLoad, err: err}
	}
	done := make(chan drainPipelineOutcome, 1)
	go func() { done <- executeDrainPipeline(ctx, paths, opts, &stage) }()

	var result drainPipelineOutcome
	select {
	case result = <-done:
	case <-ctx.Done():
		select {
		case result = <-done:
		default:
			return drainPipelineOutcome{stage: stage.Load(), err: ctx.Err()}
		}
	}
	// Receiving a report preserves its observations, not permission to
	// certify a drain after cancellation or expiry.
	if err := ctx.Err(); err != nil {
		result.err = errors.Join(err, result.err)
	} else if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		result.err = errors.Join(context.DeadlineExceeded, result.err)
	}
	return result
}

func executeDrainPipeline(
	ctx context.Context,
	paths []string,
	opts DrainAgentEventsCommandOptions,
	stage *atomic.Int32,
) drainPipelineOutcome {
	cfg, err := loadDrainConfig(paths, opts)
	if err != nil {
		return drainPipelineOutcome{stage: drainStageLoad, err: err}
	}
	if err = ctx.Err(); err != nil {
		return drainPipelineOutcome{stage: drainStageLoad, err: err}
	}

	stage.Store(drainStageValidate)
	if err = validateDrainConfig(cfg, opts); err != nil {
		return drainPipelineOutcome{stage: drainStageValidate, err: err}
	}
	if err = ctx.Err(); err != nil {
		return drainPipelineOutcome{stage: drainStageValidate, err: err}
	}

	stage.Store(drainStageDrain)
	var report agentsession.DrainAgentEventsReport
	if opts.Drain != nil {
		report, err = opts.Drain(ctx, cfg)
	} else {
		report, err = bootstrap.DrainAgentEvents(ctx, cfg)
	}
	return drainPipelineOutcome{stage: drainStageDrain, report: report, err: err}
}

func loadDrainConfig(paths []string, opts DrainAgentEventsCommandOptions) (bootstrap.AgentEventsDrainConfig, error) {
	if opts.Load != nil {
		return opts.Load(paths)
	}
	return bootstrap.LoadAgentEventsDrainConfig(opts.Defaults, paths, opts.EnvPrefix)
}

func validateDrainConfig(cfg bootstrap.AgentEventsDrainConfig, opts DrainAgentEventsCommandOptions) error {
	if opts.Validate != nil {
		return opts.Validate(cfg)
	}
	return cfg.Validate()
}

func drainCount(n int64, counted bool) string {
	if !counted {
		return "unknown"
	}
	return strconv.FormatInt(n, 10)
}

func writeDrainAgentEventsOutcome(stdout, stderr io.Writer, outcome drainPipelineOutcome) int {
	r := outcome.report
	if outcome.err == nil && (!r.RelayCounted || !r.IntentsCounted || !r.ListenersCounted || r.RemainingIntents != 0 || r.RemainingListeners != 0) {
		outcome.err = errors.New("drain not verified")
	}
	if outcome.err != nil {
		if outcome.stage != drainStageDrain {
			_, _ = fmt.Fprintf(stderr, "drain-agent-events: %s: %v\n", drainStageLabels[outcome.stage], outcome.err)
			return 1
		}
		_, _ = fmt.Fprintf(stderr, "drain-agent-events: drain: applied=%s acked=%s remaining_intents=%s remaining_listeners=%s: %v\n",
			drainCount(int64(r.IntentsApplied), r.RelayCounted), drainCount(int64(r.IntentsAcked), r.RelayCounted),
			drainCount(r.RemainingIntents, r.IntentsCounted), drainCount(r.RemainingListeners, r.ListenersCounted), outcome.err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Agent events drain complete (applied=%d, acked=%d, remaining_intents=%d, remaining_listeners=%d); safe to disable agent_events\n",
		r.IntentsApplied, r.IntentsAcked, r.RemainingIntents, r.RemainingListeners)
	return 0
}

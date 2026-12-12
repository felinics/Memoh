// Command devsim runs on-demand OSS workspace and security verification scenarios
// and opt-in bounded continuous load against local development services.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/tools/devsim/simlib"
)

const (
	scenarioAuthOnboarding = "auth-onboarding"
	scenarioSecurity       = "security"
	scenarioAll            = "all"

	seedJSONEnvVar = "DEVSIM_SEED_JSON"

	defaultBaseURL      = "http://127.0.0.1:18080"
	defaultInternalURL  = "http://127.0.0.1:19090"
	defaultMailpitURL   = "http://127.0.0.1:18025"
	defaultSMTPAddr     = "127.0.0.1:11025"
	defaultLoadRPS      = 2.0
	defaultLoadDuration = 30 * time.Second
	defaultOSSConfig    = "deploy/configs/oss.yaml"
)

var (
	errRemoteTargetRefused = simlib.ErrRemoteTargetRefused
	errInvalidScenario     = errors.New("devsim: unsupported scenario (want auth-onboarding, security, or all)")
)

type (
	stepTrace            = simlib.StepTrace
	authOnboardingReport = simlib.AuthOnboardingReport
	galleryAuditReport   = simlib.GalleryAuditReport
	loadReport           = simlib.LoadReport
)

type simOptions struct {
	scenario    string
	baseURL     string
	internalURL string
	mailpitURL  string
	smtpAddr    string
	allowRemote bool
	jsonOut     bool
	continuous  bool
	rps         float64
	duration    time.Duration
	cfgPath     string
	seedJSON    string
	stdout      io.Writer
	stderr      io.Writer
}

type simReport struct {
	Scenario       string                `json:"scenario"`
	Continuous     bool                  `json:"continuous,omitzero"`
	AuthOnboarding *authOnboardingReport `json:"auth_onboarding,omitempty"`
	Security       *securityReport       `json:"security,omitempty"`
	Load           *loadReport           `json:"load,omitempty"`
}

func main() {
	opts := parseFlags()
	logger := telemetry.NewLogger(os.Stderr, slog.LevelInfo)
	if err := runSim(context.Background(), opts, logger); err != nil {
		logger.ErrorContext(context.Background(), "devsim_failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func parseFlags() simOptions {
	var opts simOptions
	flag.StringVar(&opts.scenario, "scenario", scenarioAll, "scenario to execute: auth-onboarding, security, or all")
	flag.StringVar(&opts.baseURL, "base-url", defaultBaseURL, "public customer API base URL")
	flag.StringVar(&opts.internalURL, "internal-url", defaultInternalURL, "internal RPC base URL")
	flag.StringVar(&opts.mailpitURL, "mailpit-url", defaultMailpitURL, "optional local Mailpit HTTP API base URL (validated against remote targets)")
	flag.StringVar(&opts.smtpAddr, "smtp-addr", defaultSMTPAddr, "optional local SMTP host:port (validated against remote targets)")
	flag.BoolVar(&opts.allowRemote, "allow-remote", false, "explicitly allow targeting non-loopback hosts")
	flag.BoolVar(&opts.jsonOut, "json", false, "emit structured JSON report to stdout")
	flag.BoolVar(&opts.continuous, "continuous", false, "run opt-in bounded load against dedicated sim-load tenant")
	flag.Float64Var(&opts.rps, "rps", defaultLoadRPS, "target requests per second in -continuous mode")
	flag.DurationVar(&opts.duration, "duration", defaultLoadDuration, "maximum run duration in -continuous mode")
	flag.StringVar(&opts.cfgPath, "config", defaultOSSConfig, "path to OSS YAML configuration file")
	flag.StringVar(&opts.seedJSON, "seed-json", "", "optional path or inline JSON from server/cmd/seed -json (or env DEVSIM_SEED_JSON)")
	flag.Parse()
	opts.stdout = os.Stdout
	opts.stderr = os.Stderr
	return opts
}

func runSim(parent context.Context, opts simOptions, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := validateTargetSafety(opts); err != nil {
		return err
	}
	report, runErr := executeSimMode(ctx, opts, logger)

	if opts.stdout == nil {
		opts.stdout = os.Stdout
	}
	if opts.jsonOut {
		if writeErr := simlib.WriteJSON(opts.stdout, report); writeErr != nil && runErr == nil {
			return writeErr
		}
	} else if runErr == nil {
		if writeErr := writeSimSummary(opts.stdout, report); writeErr != nil {
			return writeErr
		}
	}
	return runErr
}

func executeSimMode(
	ctx context.Context,
	opts simOptions,
	logger *slog.Logger,
) (simReport, error) {
	if opts.continuous {
		creds, err := resolveSeedCreds(opts)
		if err != nil {
			return simReport{}, err
		}
		logger.InfoContext(ctx, "devsim_continuous_starting",
			slog.Float64("rps", opts.rps),
			slog.Duration("duration", opts.duration),
		)
		res, err := simlib.RunContinuousLoadWithSession(
			ctx,
			opts.baseURL,
			creds.customerSessionToken,
			opts.rps,
			opts.duration,
			simlib.AuthOnboardingOptions{
				ExtraQuotaErrorCodes: []string{public.CodeSingleTenantMode},
			},
			simlib.DefaultOSSLoadOp,
		)
		return simReport{Scenario: "continuous", Continuous: true, Load: &res}, err
	}

	scenario := strings.ToLower(strings.TrimSpace(opts.scenario))
	switch scenario {
	case scenarioAuthOnboarding, scenarioSecurity, scenarioAll:
	default:
		return simReport{}, fmt.Errorf("%w: %q", errInvalidScenario, opts.scenario)
	}

	report := simReport{Scenario: scenario}
	var errs []error
	if scenario == scenarioAuthOnboarding || scenario == scenarioAll {
		logger.InfoContext(ctx, "devsim_scenario_starting", slog.String("scenario", scenarioAuthOnboarding))
		authRes, err := runOSSWorkspaceScenario(ctx, opts)
		report.AuthOnboarding = &authRes
		if err != nil {
			errs = append(errs, err)
		}
	}
	if scenario == scenarioSecurity || scenario == scenarioAll {
		logger.InfoContext(ctx, "devsim_scenario_starting", slog.String("scenario", scenarioSecurity))
		secRes, err := runSecurityScenario(ctx, opts)
		report.Security = &secRes
		if err != nil {
			errs = append(errs, err)
		}
	}
	return report, errors.Join(errs...)
}

func validateTargetSafety(opts simOptions) error {
	return simlib.ValidateTargetSafety(opts.allowRemote, map[string]string{
		"base-url":     opts.baseURL,
		"internal-url": opts.internalURL,
		"mailpit-url":  opts.mailpitURL,
	}, opts.smtpAddr)
}

func writeSimSummary(w io.Writer, report simReport) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "=== Memoh OSS devsim (%s) ===\n", report.Scenario)
	if report.AuthOnboarding != nil {
		fmt.Fprintf(&sb, "Onboarding: email=%s user=%s team=%s invite=%s inbox=%d\n",
			report.AuthOnboarding.Email,
			report.AuthOnboarding.UserID,
			report.AuthOnboarding.TeamID,
			report.AuthOnboarding.InvitationID,
			report.AuthOnboarding.InboxCount,
		)
		simlib.WriteStepTraces(&sb, report.AuthOnboarding.Steps, 22)
	}
	if report.Security != nil {
		fmt.Fprintf(&sb, "Security: email=%s user=%s team=%s checks=%d\n",
			report.Security.Email,
			report.Security.UserID,
			report.Security.TeamID,
			len(report.Security.Steps),
		)
		simlib.WriteStepTraces(&sb, report.Security.Steps, 26)
	}
	if report.Load != nil {
		fmt.Fprintf(&sb, "Load (%s): total=%d ok=%d expected_4xx=%d err=%d rps=%.2f p50=%.1fms p95=%.1fms p99=%.1fms\n",
			report.Load.TenantSlug,
			report.Load.TotalRequests,
			report.Load.Succeeded,
			report.Load.Expected4xx,
			report.Load.UnexpectedErrors,
			report.Load.AchievedRPS,
			report.Load.P50LatencyMS,
			report.Load.P95LatencyMS,
			report.Load.P99LatencyMS,
		)
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

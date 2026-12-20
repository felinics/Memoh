// Command seed runs OSS database migrations, populates deterministic idempotent IAM and Notifications
// development fixtures, and optionally renders synchronized local Dex Mock OIDC configuration.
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

	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/cmd/seed/seedlib"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	envPrefix      = seedlib.EnvPrefix
	profileMinimal = seedlib.ProfileMinimal
	profileRich    = seedlib.ProfileRich
	profileScale   = seedlib.ProfileScale
	founderEmail   = seedlib.FounderEmail
	devTenantSlug  = seedlib.DevTenantSlug
)

var (
	errSeedNonDevRefused = seedlib.ErrNonDevRefused
	errInvalidProfile    = seedlib.ErrInvalidProfile
)

type (
	seedProfile = seedlib.Profile
	seedConns   = seedlib.Conns
)

type seedOptions struct {
	cfgPath        string
	envPrefix      string
	profile        seedProfile
	specPath       string
	specOverrides  []seedlib.CoreSpecOverride
	oidcOutPath    string
	renderOIDCOnly bool
	totpOnly       bool
	totpSecret     string
	jsonOut        bool
	stdout         io.Writer
	stderr         io.Writer
}

type rawCLIFlags struct {
	cfgPath        string
	rawProfile     string
	specPath       string
	seedStr        string
	atStr          string
	scale          int
	owners         int
	admins         int
	members        int
	extraUsers     int
	usersAlias     int
	extraTenants   int
	tenantsAlias   int
	securityEvents int
	inboxItems     int
	oidcOut        string
	renderOIDCOnly bool
	totpOnly       bool
	totpSecret     string
	jsonOut        bool
}

func main() {
	bootLogger := telemetry.NewLogger(os.Stderr, slog.LevelInfo)
	opts, err := parseCLIFlags(flag.CommandLine, os.Args[1:])
	if err != nil {
		bootLogger.ErrorContext(context.Background(), "seed_invalid_args", slog.String("error", err.Error()))
		os.Exit(1)
	}
	opts.envPrefix = envPrefix
	opts.stdout = os.Stdout
	opts.stderr = os.Stderr

	if err := runWithOptions(context.Background(), opts); err != nil {
		bootLogger.ErrorContext(context.Background(), "seed_failed", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func parseCLIFlags(fs *flag.FlagSet, args []string) (seedOptions, error) {
	var f rawCLIFlags
	registerCLIFlags(fs, &f)
	if err := fs.Parse(args); err != nil {
		return seedOptions{}, err
	}
	visited := make(map[string]bool)
	fs.Visit(func(fl *flag.Flag) { visited[fl.Name] = true })

	overrides, profile, err := buildSpecOverrides(f, visited)
	if err != nil {
		return seedOptions{}, err
	}
	return seedOptions{
		cfgPath:        f.cfgPath,
		profile:        profile,
		specPath:       f.specPath,
		specOverrides:  overrides,
		oidcOutPath:    strings.TrimSpace(f.oidcOut),
		renderOIDCOnly: f.renderOIDCOnly,
		totpOnly:       f.totpOnly,
		totpSecret:     strings.TrimSpace(f.totpSecret),
		jsonOut:        f.jsonOut,
	}, nil
}

func registerCLIFlags(fs *flag.FlagSet, f *rawCLIFlags) {
	fs.StringVar(&f.cfgPath, "config", "deploy/configs/oss.yaml", "path to OSS YAML configuration file")
	fs.StringVar(&f.rawProfile, "profile", string(profileMinimal), "seed fixture profile (minimal, rich, or scale)")
	fs.StringVar(&f.specPath, "spec", "", "optional path to YAML seed specification file")
	fs.StringVar(&f.seedStr, "seed", seedlib.DefaultSeed, "deterministic derivation seed string")
	fs.StringVar(&f.atStr, "at", "", "optional RFC3339 reference timestamp for deterministic fixture dates")
	fs.IntVar(&f.scale, "scale", 1, "multiplier >= 1 applied to parametric bulk volumes")
	fs.IntVar(&f.owners, "owners", 0, "number of named owner accounts (1..N)")
	fs.IntVar(&f.admins, "admins", 0, "number of named tenant-admin accounts (0..N)")
	fs.IntVar(&f.members, "members", 0, "number of named tenant-member accounts (0..N)")
	fs.IntVar(&f.extraUsers, "extra-users", 0, "number of additional generated pool users")
	fs.IntVar(&f.usersAlias, "users", 0, "alias for -extra-users")
	fs.IntVar(&f.extraTenants, "extra-tenants", 0, "number of additional generated tenants")
	fs.IntVar(&f.tenantsAlias, "tenants", 0, "alias for -extra-tenants")
	fs.IntVar(&f.securityEvents, "security-events", 0, "number of IAM auth security events")
	fs.IntVar(&f.inboxItems, "inbox-items", 0, "number of personal inbox notification items")
	fs.StringVar(&f.oidcOut, "oidc-out", "", "optional path to render synchronized Dex Mock OIDC YAML")
	fs.BoolVar(&f.renderOIDCOnly, "render-oidc-only", false, "render Dex Mock OIDC YAML without connecting to PostgreSQL")
	fs.BoolVar(&f.totpOnly, "totp", false, "compute a live 6-digit TOTP code without connecting to PostgreSQL")
	fs.StringVar(&f.totpSecret, "totp-secret", "", "optional Base32 secret or otpauth:// URI for -totp (defaults to rich-profile seeded admin-2)")
	fs.BoolVar(&f.jsonOut, "json", false, "output machine-readable JSON credentials and URLs to stdout")
}

func buildSpecOverrides(f rawCLIFlags, visited map[string]bool) ([]seedlib.CoreSpecOverride, seedProfile, error) {
	profile, err := parseProfile(f.rawProfile)
	if err != nil {
		return nil, "", err
	}
	overrides := appendScalarFlagOverrides(f, profile, visited)
	overrides, err = appendAliasFlagOverrides(overrides, f, visited)
	if err != nil {
		return nil, "", err
	}
	return overrides, profile, nil
}

func appendScalarFlagOverrides(f rawCLIFlags, profile seedProfile, visited map[string]bool) []seedlib.CoreSpecOverride {
	var overrides []seedlib.CoreSpecOverride
	add := func(name string, ov seedlib.CoreSpecOverride) {
		if visited[name] {
			overrides = append(overrides, ov)
		}
	}
	add("profile", seedlib.WithProfile(profile))
	add("seed", seedlib.WithSeed(f.seedStr))
	add("at", seedlib.WithAt(f.atStr))
	add("scale", seedlib.WithScale(f.scale))
	add("owners", seedlib.WithOwners(f.owners))
	add("admins", seedlib.WithAdmins(f.admins))
	add("members", seedlib.WithMembers(f.members))
	add("security-events", seedlib.WithSecurityEvents(f.securityEvents))
	add("inbox-items", seedlib.WithInboxItems(f.inboxItems))
	return overrides
}

func appendAliasFlagOverrides(overrides []seedlib.CoreSpecOverride, f rawCLIFlags, visited map[string]bool) ([]seedlib.CoreSpecOverride, error) {
	if visited["extra-users"] && visited["users"] && f.extraUsers != f.usersAlias {
		return nil, errors.New("seed: conflicting -extra-users and -users flags")
	}
	switch {
	case visited["extra-users"]:
		overrides = append(overrides, seedlib.WithExtraUsers(f.extraUsers))
	case visited["users"]:
		overrides = append(overrides, seedlib.WithExtraUsers(f.usersAlias))
	}
	if visited["extra-tenants"] && visited["tenants"] && f.extraTenants != f.tenantsAlias {
		return nil, errors.New("seed: conflicting -extra-tenants and -tenants flags")
	}
	switch {
	case visited["extra-tenants"]:
		overrides = append(overrides, seedlib.WithExtraTenants(f.extraTenants))
	case visited["tenants"]:
		overrides = append(overrides, seedlib.WithExtraTenants(f.tenantsAlias))
	}
	return overrides, nil
}

func parseProfile(raw string) (seedProfile, error) {
	return seedlib.ParseProfile(raw)
}

func resolveSpec(opts seedOptions) (seedlib.CoreSpec, error) {
	yamlBytes, err := seedlib.ReadSpecYAML(opts.specPath)
	if err != nil {
		return seedlib.CoreSpec{}, err
	}
	return seedlib.ResolveCoreSpec(opts.profile, yamlBytes, opts.specOverrides...)
}

func renderOSSOIDCConfig(spec seedlib.CoreSpec) ([]byte, error) {
	customers := seedlib.PlanNamedCustomers(spec)
	var extra []seedlib.DexStaticUser
	if spec.Actors.IncludeSuspendedUser {
		extra = append(extra, seedlib.SuspendedCustomerDexUser(spec.Seed))
	}
	return seedlib.RenderDexConfig(seedlib.DexConfigSpec{
		StaticUsers:   seedlib.BuildCustomerDexUsers(customers, spec.Actors.IncludeJITCustomer, extra...),
		StaticClients: []seedlib.DexStaticClient{seedlib.DefaultCustomerDexClient()},
	})
}

func runWithOptions(parent context.Context, opts seedOptions) error {
	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	spec, err := resolveSpec(opts)
	if err != nil {
		return err
	}
	if opts.totpOnly {
		return runTOTPOnly(opts, spec)
	}
	if opts.renderOIDCOnly {
		return runRenderOIDCOnly(opts, spec)
	}
	cfg, err := loadDevSeedConfig(opts)
	if err != nil {
		return err
	}
	logger := seedlib.BuildLogger(opts.stderr, cfg.Telemetry, cfg.Env, cfg.CellID)
	logger.InfoContext(ctx, "oss_seed_starting",
		slog.String("profile", string(spec.Profile)),
		slog.String("seed", spec.Seed),
		slog.Int("scale", spec.Scale),
	)
	report, err := migrateAndSeed(ctx, cfg, spec, opts.oidcOutPath)
	if err != nil {
		return err
	}
	return emitSeedOutput(ctx, logger, opts, report)
}

func loadDevSeedConfig(opts seedOptions) (bootstrap.AllInOneConfig, error) {
	cfg, err := config.Load(bootstrap.DefaultAllInOneConfig(), []string{opts.cfgPath}, opts.envPrefix)
	if err != nil {
		return bootstrap.AllInOneConfig{}, err
	}
	if !cfg.IsDevEnv() {
		return bootstrap.AllInOneConfig{}, errSeedNonDevRefused
	}
	if strings.TrimSpace(cfg.Telemetry.Environment) == "" {
		cfg.Telemetry.Environment = cfg.Env
	}
	return cfg, nil
}

func migrateAndSeed(ctx context.Context, cfg bootstrap.AllInOneConfig, spec seedlib.CoreSpec, oidcOutPath string) (seedReport, error) {
	if migErr := bootstrap.RunMigrations(ctx, cfg.EffectiveMigratorConfig()); migErr != nil {
		return seedReport{}, migErr
	}
	conns, err := openSeedConns(ctx, cfg)
	if err != nil {
		return seedReport{}, err
	}
	defer conns.Close(ctx)

	report, err := seedFixtures(ctx, conns, cfg, spec, time.Now().UTC())
	if err != nil {
		return seedReport{}, err
	}
	if oidcOutPath != "" {
		changed, writeErr := writeOSSOIDCConfig(oidcOutPath, spec)
		if writeErr != nil {
			return seedReport{}, writeErr
		}
		report.OIDCConfigPath = oidcOutPath
		report.OIDCConfigChanged = changed
	}
	return report, nil
}

func runTOTPOnly(opts seedOptions, spec seedlib.CoreSpec) error {
	secret := seedlib.DeterministicMFATOTPSecret(spec.Seed)
	account := seedlib.DefaultMFAAccountEmail
	if opts.totpSecret != "" {
		parsedSecret, label, err := seedlib.ParseTOTPSecretInput(opts.totpSecret)
		if err != nil {
			return err
		}
		secret = parsedSecret
		account = label
	}
	code, remainingSec, err := seedlib.GenerateTOTPCodeWithTTL(secret, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("generate totp code: %w", err)
	}
	out := opts.stdout
	if out == nil {
		out = os.Stdout
	}
	if opts.jsonOut {
		return seedlib.WriteJSONReport(out, struct {
			Account          string `json:"account"`
			Secret           string `json:"secret"`
			Code             string `json:"code"`
			RemainingSeconds int    `json:"remaining_seconds"`
		}{
			Account:          account,
			Secret:           secret,
			Code:             code,
			RemainingSeconds: remainingSec,
		})
	}
	_, err = fmt.Fprintf(out, "TOTP: %s (valid %ds · %s)\n", code, remainingSec, account)
	return err
}

func runRenderOIDCOnly(opts seedOptions, spec seedlib.CoreSpec) error {
	rendered, err := renderOSSOIDCConfig(spec)
	if err != nil {
		return err
	}
	if opts.oidcOutPath != "" {
		_, err = seedlib.WriteFileAtomicIfChanged(opts.oidcOutPath, rendered)
		return err
	}
	out := opts.stdout
	if out == nil {
		out = os.Stdout
	}
	_, err = out.Write(rendered)
	return err
}

func writeOSSOIDCConfig(path string, spec seedlib.CoreSpec) (bool, error) {
	rendered, err := renderOSSOIDCConfig(spec)
	if err != nil {
		return false, err
	}
	changed, err := seedlib.WriteFileAtomicIfChanged(path, rendered)
	if err != nil {
		return false, fmt.Errorf("write mock oidc config: %w", err)
	}
	return changed, nil
}

func openSeedConns(ctx context.Context, cfg bootstrap.AllInOneConfig) (seedConns, error) {
	fallback := cfg.EffectiveMigratorConfig().DSN.ExposeSecret()
	return seedlib.OpenOptionalConns(
		ctx,
		cfg.DB.DSN.ExposeSecret(),
		"",
		cfg.WorkerDB.DSN.ExposeSecret(),
		fallback,
	)
}

func seedFixtures(
	ctx context.Context,
	conns seedConns,
	cfg bootstrap.AllInOneConfig,
	spec seedlib.CoreSpec,
	now time.Time,
) (seedReport, error) {
	resolvedCfg, err := cfg.ResolveSecurityDefaults()
	if err != nil {
		return seedReport{}, err
	}
	credEnv := seedlib.ResolveCredentialEnv(resolvedCfg.IAM.CredentialEnvironment)
	iamRes, err := seedlib.SeedIAMFixtures(ctx, conns, spec, credEnv, now, seedlib.IAMOptions{
		SingleTenant:       resolvedCfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
		SeedLocalPasswords: resolvedCfg.IAM.LocalPassword.Enabled,
		TOTPEncryptionKey:  resolvedCfg.IAM.TOTPEncryptionKey.ExposeSecret(),
		TOTPKeyID:          resolvedCfg.IAM.TOTPKeyID,
		OTPPepper:          resolvedCfg.IAM.OTPPepper.ExposeSecret(),
		TOTPIssuer:         resolvedCfg.IAM.TOTPIssuer,
	})
	if err != nil {
		return seedReport{}, err
	}

	notifRes, err := seedlib.SeedNotificationFixtures(ctx, conns, spec, iamRes, now, seedlib.NotificationsOptions{})
	if err != nil {
		return seedReport{}, err
	}
	return buildSeedReport(resolvedCfg, spec, credEnv, iamRes, notifRes), nil
}

func buildSeedReport(
	cfg bootstrap.AllInOneConfig,
	spec seedlib.CoreSpec,
	credEnv string,
	iamRes seedlib.IAMSummary,
	notifRes seedlib.NotificationsSummary,
) seedReport {
	userTypeID, tenantTypeID := seedlib.FormatSeedIDs(iamRes.FounderID, iamRes.DevTenantID)
	jitEmail := ""
	if spec.Actors.IncludeJITCustomer {
		jitEmail = seedlib.JITCustomerEmail
	}
	urls := buildSeedURLs(cfg)
	pendingInv := resolvePendingInvitation(urls.WebPortal, cfg.IAM.Routes.TenantInvitePathPrefix, iamRes.PendingInvitation)
	return seedReport{
		Spec:              spec,
		Profile:           string(spec.Profile),
		Env:               cfg.Env,
		FounderUserID:     userTypeID,
		FounderUserUUID:   iamRes.FounderID,
		FounderEmail:      founderEmail,
		DevTenantID:       tenantTypeID,
		DevTenantUUID:     iamRes.DevTenantID,
		DevTenantSlug:     devTenantSlug,
		CredentialEnv:     credEnv,
		Customers:         iamRes.Customers,
		SuspendedEmail:    iamRes.SuspendedEmail,
		JITCustomerEmail:  jitEmail,
		MFAAccount:        iamRes.MFAAccount,
		PendingInvitation: pendingInv,
		URLs:              urls,
		Credentials: seedCredentials{
			LocalPassword:         iamRes.LocalPassword,
			CustomerSessionCookie: iampub.LocalSessionCookieName + "=" + iamRes.CustomerSessionToken,
			CustomerSessionToken:  iamRes.CustomerSessionToken,
			PersonalAccessToken:   iamRes.PATToken,
			TenantAPIKey:          iamRes.TenantAPIKeyToken,
		},
		Counts: seedlib.NewCoreCounts(iamRes, notifRes),
	}
}

func resolvePendingInvitation(webPortalURL, invitePathPrefix string, inv *seedlib.SeededInvitation) *seedlib.SeededInvitation {
	if inv == nil {
		return nil
	}
	cp := *inv
	prefix := strings.TrimSpace(invitePathPrefix)
	if prefix == "" {
		prefix = "/teams/invites/"
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	cp.URL = strings.TrimRight(webPortalURL, "/") + prefix + cp.Token
	return &cp
}

func buildSeedURLs(cfg bootstrap.AllInOneConfig) seedURLs {
	urls := seedURLs{
		PublicAPI: seedlib.FormatListenURL(cfg.PublicHTTP.Addr, "http://127.0.0.1:18080"),
		WebPortal: seedlib.ResolveWebPortalURL(cfg.IAM.FrontendBaseURL),
		Mailpit:   seedlib.ResolveDevPortURL("DEV_MAILPIT_HTTP_PORT", "", seedlib.DefaultMailpitURL),
		S3Console: seedlib.ResolveDevPortURL("DEV_S3_CONSOLE_PORT", "", seedlib.DefaultS3ConsoleURL),
		MockOIDC:  seedlib.ResolveDevPortURL("DEV_MOCK_OIDC_PORT", "/default", seedlib.DefaultMockOIDCURL),
		Grafana:   seedlib.ResolveDevPortURL("DEV_GRAFANA_PORT", "", seedlib.DefaultGrafanaURL),
	}
	if cfg.InternalRPC.Enabled {
		urls.InternalRPC = seedlib.FormatListenURL(cfg.InternalRPC.HTTP.Addr, "http://127.0.0.1:19090")
	}
	if cfg.Diagnostics.PprofEnabled {
		urls.Pprof = seedlib.FormatListenURL(cfg.Diagnostics.PprofAddr, "http://127.0.0.1:6060") + "/debug/pprof/"
	}
	return urls
}

func emitSeedOutput(ctx context.Context, logger *slog.Logger, opts seedOptions, report seedReport) error {
	out := opts.stdout
	if out == nil {
		out = os.Stdout
	}
	if opts.jsonOut {
		return seedlib.WriteJSONReport(out, report)
	}
	logger.InfoContext(ctx, "oss_seed_completed",
		slog.String("profile", report.Profile),
		slog.String("seed", report.Spec.Seed),
		slog.String("founder_user_id", report.FounderUserID),
		slog.String("founder_email", report.FounderEmail),
		slog.String("dev_tenant_id", report.DevTenantID),
		slog.String("dev_tenant_slug", report.DevTenantSlug),
		slog.Int("users", report.Counts.Users),
		slog.Int("tenants", report.Counts.Tenants),
		slog.Int("inbox_items", report.Counts.InboxItems),
		slog.Bool("oidc_config_changed", report.OIDCConfigChanged),
	)
	return writeCheatSheet(out, report)
}

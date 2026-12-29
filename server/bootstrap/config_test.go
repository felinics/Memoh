package bootstrap

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	sessionop "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	sessionspi "github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type lifecycleTestModule struct {
	name  string
	order *[]string
}

type sessionUsageRecorder []sessionspi.UsageEvent

type sessionTargetResolver struct {
	target sessionspi.ResolvedTarget
}

func (m lifecycleTestModule) Close() error {
	*m.order = append(*m.order, m.name)
	return nil
}

func (r *sessionUsageRecorder) RecordUsage(_ context.Context, ev sessionspi.UsageEvent) {
	*r = append(*r, ev)
}

func (r *sessionTargetResolver) ResolveTarget(context.Context, uuid.UUID, llm.ProviderID) (sessionspi.ResolvedTarget, bool, error) {
	return r.target, true, nil
}

func loadHardenedNonDevAllInOneConfig(t *testing.T) AllInOneConfig {
	t.Helper()

	cfg := DefaultAllInOneConfig()
	cfg.Env = "production"
	cfg.Security.TransportMode = TransportModeStrictTLS
	cfg.Security.PaginationCursor.EncryptionKey = config.NewSecret("nondev-pagination-cursor-key-32-chars")
	cfg.InternalRPC.Enabled = true
	cfg.InternalRPC.SharedSecret = config.NewSecret("rotated-internal-workload-secret-2026")
	cfg.DB.DSN = config.NewSecret("postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=verify-full")
	cfg.WorkerDB.DSN = config.NewSecret("postgres://role_worker:prod-worker-secret@db.memoh.example:5432/memoh?sslmode=verify-full")
	cfg.Migrator.DSN = config.NewSecret("postgres://role_migrator:prod-migrator-secret@db.memoh.example:5432/memoh?sslmode=verify-full")
	cfg.Redis.Addrs = []string{"redis.memoh.example:6379"}
	cfg.Redis.TLSEnabled = true
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	cfg.IAM.Admission = iam.AdmissionConfig{OpenSignup: true, AllowTenantInviteSignup: true}
	cfg.IAM.PublicBaseURL = "https://api.memoh.example"
	cfg.IAM.FrontendBaseURL = "https://app.memoh.example"
	cfg.IAM.WebAuthn.RPID = "app.memoh.example"
	cfg.IAM.WebAuthn.RPDisplayName = "Memoh"
	cfg.IAM.WebAuthn.RPOrigins = []string{"https://app.memoh.example"}
	cfg.IAM.OTPPepper = config.NewSecret("nondev-otp-pepper-minimum-16-chars")
	cfg.IAM.TOTPEncryptionKey = config.NewSecret("nondev-totp-key-minimum-32-chars")
	return cfg
}

func TestAPIConfigValidateRequiresInternalRPCSharedSecretWhenEnabledAndRejectsDevDefaultInNonDev(t *testing.T) {
	t.Parallel()

	// DefaultAPIConfig must fail closed on empty Env, keep internal_rpc disabled, and omit Redis addrs.
	defaultCfg := DefaultAPIConfig()
	if defaultCfg.Env != "" || defaultCfg.IsDevEnv() {
		t.Fatalf("expected DefaultAPIConfig to default to empty non-dev Env, got %q", defaultCfg.Env)
	}
	if defaultCfg.InternalRPC.Enabled {
		t.Fatal("expected internal_rpc disabled by default")
	}
	if defaultCfg.Redis.Enabled() {
		t.Fatalf("expected DefaultAPIConfig.Redis to default to zero-Redis (empty addrs), got %v", defaultCfg.Redis.Addrs)
	}
	if defaultCfg.Security.EffectiveTransportMode() != TransportModeStrictTLS {
		t.Fatalf("expected DefaultAPIConfig transport_mode=strict_tls, got %q", defaultCfg.Security.EffectiveTransportMode())
	}
	if !defaultCfg.InternalRPC.SharedSecret.IsEmpty() {
		t.Fatal("expected DefaultAPIConfig to default to an empty fail-closed InternalRPC.SharedSecret")
	}
	if defaultCfg.CellID != "" {
		t.Fatalf("expected DefaultAPIConfig.CellID to default to empty (optional for standalone OSS), got %q", defaultCfg.CellID)
	}
	if err := defaultCfg.Validate(); err == nil {
		t.Fatal("expected DefaultAPIConfig with omitted Env to fail validation")
	}

	// When internal_rpc.enabled=false, omitted shared_secret is allowed.
	disabledRPC := loadHardenedNonDevAllInOneConfig(t).ToAPIConfig()
	disabledRPC.InternalRPC.Enabled = false
	disabledRPC.InternalRPC.SharedSecret = config.Secret{}
	if err := disabledRPC.Validate(); err != nil {
		t.Fatalf("expected disabled internal_rpc without shared_secret to pass Validate(), got %v", err)
	}

	// Empty SharedSecret MUST fail validation when internal_rpc.enabled=true in every environment.
	emptyCfg := loadHardenedNonDevAllInOneConfig(t).ToAPIConfig()
	emptyCfg.Env = "local"
	emptyCfg.InternalRPC.Enabled = true
	emptyCfg.InternalRPC.SharedSecret = config.Secret{}
	if err := emptyCfg.Validate(); !errors.Is(err, errInternalRPCSecretRequired) {
		t.Fatalf("expected empty InternalRPC.SharedSecret to fail validation when enabled, got %v", err)
	}

	// Dev default SharedSecret MUST be rejected across all non-dev lowercase env names when internal_rpc.enabled=true.
	for _, env := range []string{"staging", "prod", "production", "uat", "qa", "canary", "sandbox", "ci"} {
		nonDev := loadHardenedNonDevAllInOneConfig(t).ToAPIConfig()
		nonDev.Env = env
		nonDev.InternalRPC.SharedSecret = config.NewSecret(DevInternalRPCSharedSecret)
		if rejection, ok := errors.AsType[defaultInternalRPCSecretError](nonDev.Validate()); !ok || rejection.env != env {
			t.Fatalf("expected a dev-secret rejection for env=%q, got %+v (classified=%v)", env, rejection, ok)
		}
		nonDev.InternalRPC.SharedSecret = config.NewSecret("rotated-internal-workload-secret-2026")
		if err := nonDev.Validate(); err != nil {
			t.Fatalf("expected env=%s with non-default SharedSecret to pass Validate(), got %v", env, err)
		}
	}
}

func TestIsDevEnvWhitelistAndOpenEnvRegex(t *testing.T) {
	t.Parallel()

	for _, env := range []string{"dev", "development", "local", "test", " LOCAL "} {
		if !IsDevEnv(env) {
			t.Errorf("expected IsDevEnv(%q) = true", env)
		}
	}
	for _, env := range []string{"", "prod", "production", "staging", "uat", "qa", "canary", "sandbox", "ci", "dev-2"} {
		if IsDevEnv(env) {
			t.Errorf("expected IsDevEnv(%q) = false", env)
		}
	}
	for _, invalid := range []string{"", "PROD", "a", "1prod", "prod env", "prod.us"} {
		if err := validateEnvAndCell(invalid, ""); err == nil {
			t.Errorf("expected invalid env %q to fail validateEnvAndCell", invalid)
		}
	}
	if err := validateEnvAndCell("production", ""); err != nil {
		t.Fatalf("expected empty CellID to be allowed, got %v", err)
	}
	if err := validateEnvAndCell("production", "bad cell"); err == nil {
		t.Fatal("expected whitespace CellID to fail validateEnvAndCell")
	}
}

func TestSecurityConfigHKDFDerivationPrecedenceAndTransportMode(t *testing.T) {
	t.Parallel()

	const master = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

	// 1. Minimal novice production self-hosting config: private_network + single master key + single DB DSN + zero Redis.
	novice := DefaultAllInOneConfig()
	novice.Env = "production"
	novice.Security.SecretKey = config.NewSecret(master)
	novice.Security.TransportMode = TransportModePrivateNetwork
	novice.DB.DSN = config.NewSecret("postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")
	novice.IAM.PublicBaseURL = "http://192.168.1.50:18080"
	novice.IAM.FrontendBaseURL = "http://192.168.1.50:3000"
	if err := novice.Validate(); err != nil {
		t.Fatalf("expected minimal novice private_network production config to pass Validate(), got: %v", err)
	}
	if novice.EffectiveMigratorConfig().DSN.ExposeSecret() != novice.DB.DSN.ExposeSecret() {
		t.Fatal("expected omitted migrator.dsn to fall back to db.dsn")
	}

	// Verify HKDF derivation produces distinct domain-separated keys and never reuses master bytes.
	resolved, err := novice.ResolveSecurityDefaults()
	if err != nil {
		t.Fatalf("ResolveSecurityDefaults: %v", err)
	}
	totpKey := resolved.IAM.TOTPEncryptionKey.ExposeSecret()
	otpPepper := resolved.IAM.OTPPepper.ExposeSecret()
	cursorKey := resolved.Security.PaginationCursor.EncryptionKey.ExposeSecret()
	forwardingKey := resolved.Security.WorkspaceForwarding.EncryptionKey.ExposeSecret()
	if len(totpKey) < 32 || len(otpPepper) < 32 || len(cursorKey) < 32 || len(forwardingKey) < 32 {
		t.Fatalf("expected >=32 char derived sub-keys, got totp=%d otp=%d cursor=%d ws=%d", len(totpKey), len(otpPepper), len(cursorKey), len(forwardingKey))
	}
	if totpKey == otpPepper || totpKey == cursorKey || otpPepper == cursorKey || forwardingKey == cursorKey || forwardingKey == totpKey || forwardingKey == otpPepper ||
		totpKey == master || otpPepper == master || cursorKey == master || forwardingKey == master {
		t.Fatal("derived sub-keys must be domain-separated and distinct from master secret")
	}

	// Surrounding whitespace/newlines on security.secret_key (e.g. from mounted secret files) must derive identical sub-keys.
	padded := novice
	padded.Security.SecretKey = config.NewSecret("  " + master + "\n")
	resolvedPadded, err := padded.ResolveSecurityDefaults()
	if err != nil {
		t.Fatalf("ResolveSecurityDefaults(padded): %v", err)
	}
	if resolvedPadded.IAM.TOTPEncryptionKey.ExposeSecret() != totpKey ||
		resolvedPadded.IAM.OTPPepper.ExposeSecret() != otpPepper ||
		resolvedPadded.Security.PaginationCursor.EncryptionKey.ExposeSecret() != cursorKey ||
		resolvedPadded.Security.WorkspaceForwarding.EncryptionKey.ExposeSecret() != forwardingKey {
		t.Fatal("expected trimmed security.secret_key to derive identical HKDF sub-keys")
	}

	// Explicit individual sub-keys always take precedence (preserving zero-downtime key rotation).
	explicit := novice
	explicit.IAM.TOTPEncryptionKey = config.NewSecret("explicit-totp-rotation-key-minimum-32-chars")
	explicit.IAM.OTPPepper = config.NewSecret("explicit-otp-pepper-minimum-16-chars")
	explicit.Security.PaginationCursor.EncryptionKey = config.NewSecret("explicit-cursor-rotation-key-32-chars")
	explicit.Security.WorkspaceForwarding.EncryptionKey = config.NewSecret("explicit-workspace-forwarding-key-minimum-32b")
	resolvedExplicit, err := explicit.ResolveSecurityDefaults()
	if err != nil {
		t.Fatalf("ResolveSecurityDefaults(explicit): %v", err)
	}
	if resolvedExplicit.IAM.TOTPEncryptionKey.ExposeSecret() != "explicit-totp-rotation-key-minimum-32-chars" {
		t.Fatal("explicit totp_encryption_key was overwritten by derived key")
	}
	if resolvedExplicit.IAM.OTPPepper.ExposeSecret() != "explicit-otp-pepper-minimum-16-chars" {
		t.Fatal("explicit otp_pepper was overwritten by derived key")
	}
	if resolvedExplicit.Security.PaginationCursor.EncryptionKey.ExposeSecret() != "explicit-cursor-rotation-key-32-chars" {
		t.Fatal("explicit pagination_cursor.encryption_key was overwritten by derived key")
	}
	if resolvedExplicit.Security.WorkspaceForwarding.EncryptionKey.ExposeSecret() != "explicit-workspace-forwarding-key-minimum-32b" {
		t.Fatal("explicit workspace_forwarding.encryption_key was overwritten by derived key")
	}

	// Verify API & Worker assembly emit structured HKDF derivation key names without leaking any secret material.
	var logBuf bytes.Buffer
	logger := telemetry.NewLogger(&logBuf, slog.LevelInfo)
	asm, asmErr := Assemble(novice.ToAPIConfig(), InfraDeps{Logger: logger})
	if asmErr != nil {
		t.Fatalf("Assemble(novice) failed: %v", asmErr)
	}
	t.Cleanup(func() { _ = asm.Close() })
	if asm.CursorSealer == nil {
		t.Fatal("expected Assemble(novice) to build a live CursorSealer from derived security.pagination_cursor key")
	}

	workerCfg := novice.ToWorkerProcessConfig()
	workerAsm, workerErr := AssembleWorkers(InfraDeps{
		Logger:   logger,
		Security: &workerCfg.Security,
		IAM:      &workerCfg.IAM,
	})
	if workerErr != nil {
		t.Fatalf("AssembleWorkers(novice) failed: %v", workerErr)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })

	logged := logBuf.String()
	for _, want := range []string{
		"bootstrap_security_subkeys_derived",
		"hkdf_sha256",
		"iam.totp_encryption_key",
		"iam.otp_pepper",
		"security.pagination_cursor.encryption_key",
		"security.workspace_forwarding.encryption_key",
		"bootstrap_rate_limiter_fallback",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("expected startup log to contain %q, got: %s", want, logged)
		}
	}
	for _, forbidden := range []string{master, totpKey, otpPepper, cursorKey, forwardingKey} {
		if strings.Contains(logged, forbidden) {
			t.Fatalf("startup log leaked secret material: %s", logged)
		}
	}

	// 2. Weak secrets and public gRPC reflection MUST STILL BE REJECTED in private_network outside dev!
	weakSecret := novice
	weakSecret.Security.SecretKey = config.NewSecret("dev-only-weak-master-secret-key-32chars!")
	if err := weakSecret.Validate(); err == nil || !strings.Contains(err.Error(), "security.secret_key") {
		t.Fatalf("expected private_network prod to reject weak security.secret_key, got %v", err)
	}

	shortSecret := novice
	shortSecret.Security.SecretKey = config.NewSecret("too-short-secret-key")
	if err := shortSecret.Validate(); err == nil || !strings.Contains(err.Error(), "at least 32 characters") {
		t.Fatalf("expected short security.secret_key rejection, got %v", err)
	}

	weakDBPass := novice
	weakDBPass.DB.DSN = config.NewSecret("postgres://memoh:changeme@postgres:5432/memoh?sslmode=disable")
	if err := weakDBPass.Validate(); err == nil || !strings.Contains(err.Error(), "db.dsn") {
		t.Fatalf("expected private_network prod to reject weak db password, got %v", err)
	}

	pubReflect := novice
	pubReflect.PublicHTTP.GRPCReflectionEnabled = true
	if err := pubReflect.Validate(); !errors.Is(err, errPublicReflectionNonDev) {
		t.Fatalf("expected private_network prod to reject public gRPC reflection, got %v", err)
	}

	invalidMode := novice
	invalidMode.Security.TransportMode = "relaxed"
	if err := invalidMode.Validate(); err == nil || !strings.Contains(err.Error(), "security.transport_mode") {
		t.Fatalf("expected invalid transport_mode rejection, got %v", err)
	}

	// 3. Switching to strict_tls rejects plain HTTP URLs and sslmode=disable.
	strictCfg := novice
	strictCfg.Security.TransportMode = TransportModeStrictTLS
	if err := strictCfg.Validate(); err == nil || !strings.Contains(err.Error(), "must require TLS") {
		t.Fatalf("expected strict_tls to reject sslmode=disable and plain HTTP URLs, got %v", err)
	}
}

func TestStandaloneWorkspaceWithoutForwardingKey(t *testing.T) {
	t.Parallel()
	cfg := StandaloneConfig{AllInOneConfig: loadHardenedNonDevAllInOneConfig(t)}
	if !cfg.Security.SecretKey.IsEmpty() || cfg.Security.WorkspaceForwarding.IsConfigured() {
		t.Fatal("expected neither a master secret nor a forwarding key")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	asm, err := AssembleStandalone(cfg, InfraDeps{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	if asm.Workspace == nil {
		t.Fatal("standalone assembly omitted the workspace module")
	}
}

func TestWorkspaceForwardingKeyRotation(t *testing.T) {
	t.Parallel()
	cfg := loadHardenedNonDevAllInOneConfig(t)
	keys := &cfg.Security.WorkspaceForwarding
	keys.EncryptionKey = config.NewSecret(uuid.NewV7().String())
	original, err := keys.BuildKeyring()
	if err != nil {
		t.Fatal(err)
	}
	const purpose = "workspace.forward:test"
	sealed, err := original.Encrypt(purpose, []byte("request"), "connection")
	if err != nil || sealed.Kid != "v1" {
		t.Fatalf("seal before rotation: kid=%q, err=%v", sealed.Kid, err)
	}
	keys.PreviousKeys = map[string]config.Secret{"v1": keys.EncryptionKey}
	keys.KeyID = "v2"
	keys.EncryptionKey = config.NewSecret(uuid.NewV7().String())
	if validateErr := cfg.Validate(); validateErr != nil {
		t.Fatal(validateErr)
	}
	rotated, err := keys.BuildKeyring()
	if err != nil || rotated.CurrentID() != "v2" {
		t.Fatalf("activate new forwarding key: %v", err)
	}
	if got, err := rotated.Decrypt(purpose, sealed, "connection"); err != nil || string(got) != "request" {
		t.Fatalf("open in-flight request after rotation: %v", err)
	}
	if _, err := rotated.Decrypt(purpose, sealed, "other connection"); err == nil {
		t.Fatal("rotation allowed delivery to another connection")
	}
	keys.PreviousKeys["v1"] = config.NewSecret("dev-only-previous-forwarding-key-32-chars")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "security.workspace_forwarding: previous_keys") {
		t.Fatalf("production accepted a weak previous key: %v", err)
	}
	keys.PreviousKeys = nil
	keys.EncryptionKey = config.NewSecret("short")
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "security.workspace_forwarding: encryption_key") {
		t.Fatalf("production accepted a short active key: %v", err)
	}
}

func TestAssemblyLifecycleMethodsHandleNilAndContainerClose(t *testing.T) {
	t.Parallel()

	var nilAsm *Assembly
	if err := nilAsm.RunBackground(t.Context()); err != nil {
		t.Fatalf("nil Assembly.RunBackground failed: %v", err)
	}
	if err := nilAsm.Close(); err != nil {
		t.Fatalf("nil Assembly.Close failed: %v", err)
	}

	var closeOrder []string
	asm, err := AssembleWithExtension(DefaultAPIConfig(), InfraDeps{}, Extension{
		BuildOverlay: func(CoreRuntime) Overlay {
			return Overlay{
				Modules: []any{
					lifecycleTestModule{name: "first", order: &closeOrder},
					lifecycleTestModule{name: "second", order: &closeOrder},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := asm.RunBackground(ctx); err != nil {
			t.Fatalf("asm.RunBackground: %v", err)
		}
	})
	if err := asm.Close(); err != nil {
		t.Fatalf("asm.Close: %v", err)
	}
	if got := strings.Join(closeOrder, ","); got != "second,first" {
		t.Fatalf("expected LIFO Close order second,first, got %q", got)
	}
}

func TestNonDevConfigRejectsWeakPostgresSSLMode(t *testing.T) {
	t.Parallel()

	baseCfg := loadHardenedNonDevAllInOneConfig(t)
	makeHardenedNonDev := func() AllInOneConfig { return baseCfg }

	if err := makeHardenedNonDev().Validate(); err != nil {
		t.Fatalf("baseline hardened non-dev config failed Validate(): %v", err)
	}

	// Reject empty/omitted, disable, allow, prefer, and unknown sslmode values in non-dev strict_tls.
	weakDSNs := []struct {
		name string
		dsn  string
	}{
		{name: "missing_sslmode", dsn: "postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh"},
		{name: "empty_sslmode", dsn: "postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode="},
		{name: "disable", dsn: "postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=disable"},
		{name: "allow", dsn: "postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=allow"},
		{name: "prefer", dsn: "postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=prefer"},
		{name: "kv_prefer", dsn: "host=db.memoh.example user=role_app_tenant password=prod-tenant-secret dbname=memoh sslmode=prefer"},
		{name: "kv_missing", dsn: "host=db.memoh.example user=role_app_tenant password=prod-tenant-secret dbname=memoh"},
	}
	for _, tc := range weakDSNs {
		cfg := makeHardenedNonDev()
		cfg.DB.DSN = config.NewSecret(tc.dsn)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "must require TLS") {
			t.Fatalf("DB sslmode %s: expected TLS requirement error, got %v", tc.name, err)
		}
	}

	// Accept require, verify-ca, and verify-full in non-dev strict_tls.
	for _, mode := range []string{"require", "verify-ca", "verify-full"} {
		cfg := makeHardenedNonDev()
		cfg.DB.DSN = config.NewSecret("postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=" + mode)
		if err := cfg.Validate(); err != nil {
			t.Fatalf("DB sslmode=%s unexpectedly rejected in non-dev: %v", mode, err)
		}
	}
}

func TestDiagnosticsAndReflectionFailClosedValidation(t *testing.T) {
	t.Parallel()

	// All default configs must fail closed with pprof and gRPC reflection disabled,
	// and share one environment-scoped Redis key_prefix across API and worker processes.
	defAPI := DefaultAPIConfig()
	defWorker := DefaultWorkerProcessConfig()
	defAll := DefaultAllInOneConfig()
	if defAPI.Redis.KeyPrefix != "memoh:" || defWorker.Redis.KeyPrefix != "memoh:" || defAll.Redis.KeyPrefix != "memoh:" {
		t.Fatalf("expected shared default Redis KeyPrefix \"memoh:\" across api/worker/allinone, got api=%q worker=%q all=%q",
			defAPI.Redis.KeyPrefix, defWorker.Redis.KeyPrefix, defAll.Redis.KeyPrefix)
	}
	if defAPI.Diagnostics.PprofEnabled || defWorker.Diagnostics.PprofEnabled || defAll.Diagnostics.PprofEnabled {
		t.Fatal("expected Diagnostics.PprofEnabled to default to false across all config types")
	}
	if defAPI.PublicHTTP.GRPCReflectionEnabled || defAPI.InternalRPC.HTTP.GRPCReflectionEnabled {
		t.Fatal("expected GRPCReflectionEnabled to default to false on all listeners")
	}

	baseCfg := loadHardenedNonDevAllInOneConfig(t)
	makeHardenedNonDev := func() AllInOneConfig { return baseCfg }

	// Non-dev rejects wildcard/non-loopback pprof_addr and accepts explicit loopback 127.0.0.1:6060.
	for _, badAddr := range []string{"0.0.0.0:6060", ":6060"} {
		cfg := makeHardenedNonDev()
		cfg.Diagnostics.PprofEnabled = true
		cfg.Diagnostics.PprofAddr = badAddr
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "pprof_addr") {
			t.Fatalf("AllInOneConfig non-dev pprof_addr=%q: expected loopback rejection, got %v", badAddr, err)
		}
		w := DefaultWorkerProcessConfig()
		w.Env = "production"
		w.Diagnostics = cfg.Diagnostics
		w.DB = cfg.WorkerDB
		w.Redis = cfg.Redis
		w.IAM = cfg.IAM
		w.Notifications = cfg.Notifications
		if err := w.Validate(); err == nil || !strings.Contains(err.Error(), "pprof_addr") {
			t.Fatalf("WorkerProcessConfig non-dev pprof_addr=%q: expected loopback rejection, got %v", badAddr, err)
		}
	}

	loopbackPprof := makeHardenedNonDev()
	loopbackPprof.Diagnostics.PprofEnabled = true
	loopbackPprof.Diagnostics.PprofAddr = "127.0.0.1:6060"
	if err := loopbackPprof.Validate(); err != nil {
		t.Fatalf("non-dev loopback pprof_addr unexpectedly rejected: %v", err)
	}

	// Non-dev rejects public_http.grpc_reflection_enabled=true, while allowing internal_rpc.http.grpc_reflection_enabled=true.
	pubReflect := makeHardenedNonDev()
	pubReflect.PublicHTTP.GRPCReflectionEnabled = true
	if err := pubReflect.Validate(); !errors.Is(err, errPublicReflectionNonDev) {
		t.Fatalf("non-dev public reflection: got %v, want %v", err, errPublicReflectionNonDev)
	}

	intReflect := makeHardenedNonDev()
	intReflect.InternalRPC.HTTP.GRPCReflectionEnabled = true
	if err := intReflect.Validate(); err != nil {
		t.Fatalf("non-dev internal reflection unexpectedly rejected: %v", err)
	}

	// Invalid notifications.app_name fails validation on APIConfig and AllInOneConfig.
	badAppName := makeHardenedNonDev()
	badAppName.Notifications.AppName = "Memoh\r\nBad"
	if err := badAppName.Validate(); err == nil {
		t.Fatal("expected CRLF notifications.app_name to fail Validate()")
	}
}

func TestNonDevConfigRejectsWeakDevSecretsAndDBPasswords(t *testing.T) {
	t.Parallel()

	baseCfg := loadHardenedNonDevAllInOneConfig(t)
	makeHardenedNonDev := func() AllInOneConfig { return baseCfg }

	if err := makeHardenedNonDev().Validate(); err != nil {
		t.Fatalf("baseline hardened non-dev config failed Validate(): %v", err)
	}

	for _, weak := range []string{"changeme", "password", "secret", "dummy"} {
		rpcCfg := makeHardenedNonDev()
		rpcCfg.InternalRPC.SharedSecret = config.NewSecret(weak)
		if rejection, ok := errors.AsType[defaultInternalRPCSecretError](rpcCfg.Validate()); !ok || rejection.env != "production" {
			t.Fatalf("InternalRPC.SharedSecret=%q: expected defaultInternalRPCSecretError, got %v", weak, rpcCfg.Validate())
		}

		dbURICfg := makeHardenedNonDev()
		dbURICfg.DB.DSN = config.NewSecret("postgres://role_app_tenant:" + weak + "@db.memoh.example:5432/memoh?sslmode=verify-full")
		if err := dbURICfg.Validate(); err == nil || !strings.Contains(err.Error(), "db.dsn") {
			t.Fatalf("DB.DSN URI password=%q: expected db.dsn password rejection, got %v", weak, err)
		}

		dbKVCfg := makeHardenedNonDev()
		dbKVCfg.DB.DSN = config.NewSecret("host=db.memoh.example user=role_app_tenant password=" + weak + " dbname=memoh sslmode=verify-full")
		if err := dbKVCfg.Validate(); err == nil || !strings.Contains(err.Error(), "db.dsn") {
			t.Fatalf("DB.DSN KV password=%q: expected db.dsn password rejection, got %v", weak, err)
		}

		migCfg := makeHardenedNonDev()
		migCfg.Migrator.DSN = config.NewSecret("postgres://role_migrator:" + weak + "@db.memoh.example:5432/memoh?sslmode=verify-full")
		if err := migCfg.Validate(); err == nil || !strings.Contains(err.Error(), "migrator.dsn") {
			t.Fatalf("Migrator.DSN password=%q: expected migrator.dsn password rejection, got %v", weak, err)
		}
	}
}

func TestWorkerPoolHeadroomValidation(t *testing.T) {
	t.Parallel()

	t.Run("effective_worker_concurrency", func(t *testing.T) {
		t.Parallel()

		// Standard OSS queues: default(8) + scheduler(2) + maintenance(2) + event_relay(4) + domain_events(8) = 24.
		def := jobs.DefaultWorkerConfig()
		if got := EffectiveWorkerConcurrency(def, nil); got != 24 {
			t.Fatalf("EffectiveWorkerConcurrency(default, nil) = %d, want 24", got)
		}

		custom := def
		custom.DefaultQueueWorkers = 16
		custom.QueueWorkers = map[string]int{
			app.QueueDomainEvents: 20,
			app.QueueScheduler:    4,
		}
		// default(16) + scheduler(4) + maintenance(2) + event_relay(4) + domain_events(20) = 46.
		if got := EffectiveWorkerConcurrency(custom, nil); got != 46 {
			t.Fatalf("EffectiveWorkerConcurrency(custom, nil) = %d, want 46", got)
		}

		extra := map[string]int{
			"billing_psp":    4,
			"support_bridge": 6,
		}
		overridden := def
		overridden.QueueWorkers = map[string]int{"billing_psp": 10}
		if got := EffectiveWorkerConcurrency(overridden, extra); got != 40 {
			t.Fatalf("EffectiveWorkerConcurrency(overridden, extra) = %d, want 40", got)
		}
	})

	t.Run("worker_process_config_bounds", func(t *testing.T) {
		t.Parallel()

		base := loadHardenedNonDevAllInOneConfig(t).ToWorkerProcessConfig()

		// Pure platform worker has 24 OSS slots -> ceil(24 * 0.6) = 15, regardless of Redis.
		okMin := base
		okMin.DB.MaxConns = 15
		if err := okMin.Validate(); err != nil {
			t.Fatalf("expected WorkerProcessConfig db.max_conns=15 for 24 workers to pass, got %v", err)
		}

		tooLow := base
		tooLow.DB.MaxConns = 14
		if err := tooLow.Validate(); err == nil ||
			!strings.Contains(err.Error(), "db.max_conns (14)") ||
			!strings.Contains(err.Error(), "minimum 15") {
			t.Fatalf("expected WorkerProcessConfig db.max_conns=14 to fail headroom check, got %v", err)
		}

		// QueueWorkers override domain_events=28 -> 44 workers -> ceil(44 * 0.6) = 27.
		scaled := base
		scaled.Worker.QueueWorkers = map[string]int{app.QueueDomainEvents: 28}
		scaled.DB.MaxConns = 26
		if err := scaled.Validate(); err == nil ||
			!strings.Contains(err.Error(), "minimum 27") ||
			!strings.Contains(err.Error(), "44 effective River worker slots") {
			t.Fatalf("expected scaled WorkerProcessConfig db.max_conns=26 to fail for 44 workers, got %v", err)
		}
		scaled.DB.MaxConns = 27
		if err := scaled.Validate(); err != nil {
			t.Fatalf("expected scaled WorkerProcessConfig db.max_conns=27 to pass for 44 workers, got %v", err)
		}
	})

	t.Run("allinone_dedicated_and_single_dsn_bounds", func(t *testing.T) {
		t.Parallel()

		base := loadHardenedNonDevAllInOneConfig(t)
		if base.AgentWorker.Enabled {
			t.Fatal("expected AllInOneConfig.AgentWorker.Enabled to default to false")
		}

		// Dedicated worker_db needs no HTTP headroom (24 platform slots -> min 15).
		dedicatedOK := base
		dedicatedOK.WorkerDB.MaxConns = 15
		if err := dedicatedOK.Validate(); err != nil {
			t.Fatalf("expected dedicated worker_db.max_conns=15 to pass, got %v", err)
		}
		dedicatedLow := base
		dedicatedLow.WorkerDB.MaxConns = 14
		if err := dedicatedLow.Validate(); err == nil ||
			!strings.Contains(err.Error(), "worker_db.max_conns (14)") ||
			!strings.Contains(err.Error(), "minimum 15") {
			t.Fatalf("expected dedicated worker_db.max_conns=14 to fail, got %v", err)
		}

		// A non-dev single DSN needs 15 worker connections and 8 for HTTP (23 total) even with Redis enabled.
		singleNonDev := base
		singleNonDev.WorkerDB = db.PoolConfig{}
		singleNonDev.DB.MaxConns = 22
		if err := singleNonDev.Validate(); err == nil ||
			!strings.Contains(err.Error(), "db.max_conns (22)") ||
			!strings.Contains(err.Error(), "minimum 23") ||
			!strings.Contains(err.Error(), "HTTP headroom") {
			t.Fatalf("expected single-DSN non-dev db.max_conns=22 to fail with HTTP headroom error, got %v", err)
		}
		singleNonDev.DB.MaxConns = 23
		if err := singleNonDev.Validate(); err != nil {
			t.Fatalf("expected single-DSN non-dev db.max_conns=23 to pass, got %v", err)
		}

		// A dev single DSN needs no extra HTTP headroom.
		singleDev := base
		singleDev.Env = "local"
		singleDev.WorkerDB = db.PoolConfig{}
		singleDev.DB.MaxConns = 15
		if err := singleDev.Validate(); err != nil {
			t.Fatalf("expected single-DSN dev db.max_conns=15 to pass, got %v", err)
		}
		singleDev.DB.MaxConns = 14
		if err := singleDev.Validate(); err == nil || !strings.Contains(err.Error(), "minimum 15") {
			t.Fatalf("expected single-DSN dev db.max_conns=14 to fail, got %v", err)
		}
	})

	t.Run("agent_worker_isolation_and_headroom", func(t *testing.T) {
		t.Parallel()

		base := loadHardenedNonDevAllInOneConfig(t)

		// Dedicated AgentWorkerConfig: 16 wakeup slots -> ceil(16 * 0.6) = 10, requires Redis and non-public schema.
		agentCfg := base.ToAgentWorkerConfig()
		agentCfg.WorkspaceOperations = testWorkerConnector(t)
		agentCfg.DB.MaxConns = 10
		if err := agentCfg.Validate(); err != nil {
			t.Fatalf("expected dedicated AgentWorkerConfig db.max_conns=10 to pass, got %v", err)
		}
		agentLow := agentCfg
		agentLow.DB.MaxConns = 9
		if err := agentLow.Validate(); err == nil || !strings.Contains(err.Error(), "minimum 10") {
			t.Fatalf("expected AgentWorkerConfig db.max_conns=9 to fail, got %v", err)
		}
		agentNoRedis := agentCfg
		agentNoRedis.Redis.Addrs = nil
		if err := agentNoRedis.Validate(); !errors.Is(err, errAgentWorkerRedisRequired) {
			t.Fatalf("expected AgentWorkerConfig without Redis to fail with %v, got %v", errAgentWorkerRedisRequired, err)
		}
		agentPublic := agentCfg
		agentPublic.AgentWorker.WakeupRiverSchema = "public"
		if err := agentPublic.Validate(); err == nil || !strings.Contains(err.Error(), "wakeup_river_schema") {
			t.Fatalf("expected AgentWorkerConfig with public schema to fail, got %v", err)
		}

		// AllInOne with agent_worker.enabled=true without Redis fails closed.
		noRedisAll := base
		noRedisAll.AgentWorker.Enabled = true
		noRedisAll.Redis.Addrs = nil
		if err := noRedisAll.Validate(); !errors.Is(err, errAgentWorkerRedisRequired) {
			t.Fatalf("expected AllInOne agent_worker.enabled=true without Redis to fail, got %v", err)
		}

		// AllInOne with dedicated agent_worker_db isolates pool headroom from worker_db.
		isolatedAll := base
		isolatedAll.AgentWorker.Enabled = true
		isolatedAll.WorkerDB.MaxConns = 15
		isolatedAll.AgentWorkerDB = base.WorkerDB
		isolatedAll.AgentWorkerDB.MaxConns = 10
		if err := isolatedAll.Validate(); err != nil {
			t.Fatalf("expected isolated worker_db=15 + agent_worker_db=10 to pass, got %v", err)
		}
		isolatedAll.AgentWorkerDB.MaxConns = 9
		if err := isolatedAll.Validate(); err == nil || !strings.Contains(err.Error(), "agent_worker_db.max_conns (9)") || !strings.Contains(err.Error(), "minimum 10") {
			t.Fatalf("expected isolated agent_worker_db.max_conns=9 to fail, got %v", err)
		}

		// AllInOne sharing worker_db between platform and agent_worker requires ceil((24+16)*0.6) = 24.
		sharedWorkerDB := base
		sharedWorkerDB.AgentWorker.Enabled = true
		sharedWorkerDB.WorkerDB.MaxConns = 23
		if err := sharedWorkerDB.Validate(); err == nil || !strings.Contains(err.Error(), "worker_db.max_conns (23)") || !strings.Contains(err.Error(), "minimum 24") {
			t.Fatalf("expected shared worker_db.max_conns=23 for 40 slots to fail, got %v", err)
		}
		sharedWorkerDB.WorkerDB.MaxConns = 24
		if err := sharedWorkerDB.Validate(); err != nil {
			t.Fatalf("expected shared worker_db.max_conns=24 for 40 slots to pass, got %v", err)
		}

		// AllInOne single-DSN non-dev with agent_worker.enabled=true requires 24 + 8 = 32.
		singleEnabled := base
		singleEnabled.WorkerDB = db.PoolConfig{}
		singleEnabled.AgentWorker.Enabled = true
		singleEnabled.DB.MaxConns = 31
		if err := singleEnabled.Validate(); err == nil || !strings.Contains(err.Error(), "db.max_conns (31)") || !strings.Contains(err.Error(), "minimum 32") {
			t.Fatalf("expected single-DSN non-dev agent_worker enabled db.max_conns=31 to fail, got %v", err)
		}
		singleEnabled.DB.MaxConns = 32
		if err := singleEnabled.Validate(); err != nil {
			t.Fatalf("expected single-DSN non-dev agent_worker enabled db.max_conns=32 to pass, got %v", err)
		}
	})

	t.Run("extra_worker_queues_via_validate_options", func(t *testing.T) {
		t.Parallel()

		extra := ValidateOptions{
			ExtraWorkerQueues: map[string]int{
				"extra_a": 20,
				"extra_b": 18,
			},
		}
		// 24 + 38 = 62 -> ceil(62 * 0.6) = 38; non-dev single-DSN requires 38 + 8 = 46.
		w := loadHardenedNonDevAllInOneConfig(t).ToWorkerProcessConfig()
		w.DB.MaxConns = 37
		if err := w.ValidateWithOptions(extra); err == nil || !strings.Contains(err.Error(), "minimum 38") {
			t.Fatalf("expected WorkerProcessConfig with 62 slots and db.max_conns=37 to fail, got %v", err)
		}
		w.DB.MaxConns = 38
		if err := w.ValidateWithOptions(extra); err != nil {
			t.Fatalf("expected WorkerProcessConfig with 62 slots and db.max_conns=38 to pass, got %v", err)
		}

		single := loadHardenedNonDevAllInOneConfig(t)
		single.WorkerDB = db.PoolConfig{}
		single.DB.MaxConns = 45
		if err := single.ValidateWithOptions(extra); err == nil || !strings.Contains(err.Error(), "minimum 46") {
			t.Fatalf("expected single-DSN non-dev AllInOneConfig with 62 slots and db.max_conns=45 to fail, got %v", err)
		}
		single.DB.MaxConns = 46
		if err := single.ValidateWithOptions(extra); err != nil {
			t.Fatalf("expected single-DSN non-dev AllInOneConfig with 62 slots and db.max_conns=46 to pass, got %v", err)
		}
	})

	t.Run("events_deliver_timeout_validation_and_projection", func(t *testing.T) {
		t.Parallel()

		all := loadHardenedNonDevAllInOneConfig(t)
		all.Events.DeliverTimeout = 45 * time.Second
		if got := all.ToWorkerProcessConfig().Events.DeliverTimeout; got != 45*time.Second {
			t.Fatalf("ToWorkerProcessConfig().Events.DeliverTimeout = %v, want 45s", got)
		}

		badAll := all
		badAll.Events.DeliverTimeout = -time.Second
		if err := badAll.Validate(); err == nil || !strings.Contains(err.Error(), "deliver_timeout") {
			t.Fatalf("expected negative AllInOneConfig.Events.DeliverTimeout to fail validation, got %v", err)
		}

		badWorker := all.ToWorkerProcessConfig()
		badWorker.Events.DeliverTimeout = -time.Second
		if err := badWorker.Validate(); err == nil || !strings.Contains(err.Error(), "deliver_timeout") {
			t.Fatalf("expected negative WorkerProcessConfig.Events.DeliverTimeout to fail validation, got %v", err)
		}
	})

	t.Run("events_non_dev_secret_and_strict_tls_hygiene", func(t *testing.T) {
		t.Parallel()

		makeValidEventsCfg := func() events.Config {
			cliCfg := rpckit.DefaultClientConfig("https://agent-core.memoh.example:19090")
			cliCfg.SharedSecret = config.NewSecret("prod-peer-internal-secret-2026-strong")
			return events.Config{
				PeerName: "control-plane",
				Peers: []events.OutboundPeerConfig{{
					Name:              "agent-core",
					Client:            cliCfg,
					PeerToken:         config.NewSecret("prod-outbound-peer-token-2026-strong"),
					EventTypePrefixes: []string{"iam.tenant."},
				}},
				IngressPeers: []events.IngressPeerPolicy{{
					Name:                "agent-core",
					SharedSecret:        config.NewSecret("prod-ingress-peer-token-2026-strong"),
					AllowedSources:      []string{"agent-core"},
					AllowedTypePrefixes: []string{"agentcore."},
				}},
			}
		}

		// Valid hardened production events config passes across AllInOne, API, and Worker configs.
		validAll := loadHardenedNonDevAllInOneConfig(t)
		validAll.Events = makeValidEventsCfg()
		if err := validAll.Validate(); err != nil {
			t.Fatalf("valid non-dev AllInOneConfig.Events failed: %v", err)
		}
		if err := validAll.ToAPIConfig().Validate(); err != nil {
			t.Fatalf("valid non-dev APIConfig.Events failed: %v", err)
		}
		if err := validAll.ToWorkerProcessConfig().Validate(); err != nil {
			t.Fatalf("valid non-dev WorkerProcessConfig.Events failed: %v", err)
		}

		// Empty client.shared_secret fails validation across all configs.
		emptySecret := loadHardenedNonDevAllInOneConfig(t)
		emptySecret.Events = makeValidEventsCfg()
		emptySecret.Events.Peers[0].Client.SharedSecret = config.Secret{}
		if err := emptySecret.Validate(); err == nil || !strings.Contains(err.Error(), "shared_secret") {
			t.Fatalf("expected empty peers[0].client.shared_secret to fail AllInOneConfig, got %v", err)
		}
		if err := emptySecret.ToWorkerProcessConfig().Validate(); err == nil || !strings.Contains(err.Error(), "shared_secret") {
			t.Fatalf("expected empty peers[0].client.shared_secret to fail WorkerProcessConfig, got %v", err)
		}

		// Weak/dev secrets in non-dev fail across API, Worker, and AllInOne configs.
		badCases := []struct {
			name    string
			mutate  func(*events.Config)
			wantSub string
		}{
			{
				name: "default_dev_internal_secret_on_peer_client",
				mutate: func(e *events.Config) {
					e.Peers[0].Client.SharedSecret = config.NewSecret(DevInternalRPCSharedSecret)
				},
				wantSub: "events.peers[0].client.shared_secret",
			},
			{
				name: "weak_dev_peer_token",
				mutate: func(e *events.Config) {
					e.Peers[0].PeerToken = config.NewSecret("dev-peer-token")
				},
				wantSub: "events.peers[0].peer_token",
			},
			{
				name: "weak_dev_ingress_secret",
				mutate: func(e *events.Config) {
					e.IngressPeers[0].SharedSecret = config.NewSecret("dev-ingress-secret")
				},
				wantSub: "events.ingress_peers[0].shared_secret",
			},
			{
				name: "plain_http_peer_url_under_strict_tls",
				mutate: func(e *events.Config) {
					e.Peers[0].Client.BaseURL = "http://agent-core.memoh.example:19090"
				},
				wantSub: "events.peers[0].client.base_url",
			},
			{
				name: "loopback_peer_url_under_strict_tls",
				mutate: func(e *events.Config) {
					e.Peers[0].Client.BaseURL = "https://127.0.0.1:19090"
				},
				wantSub: "events.peers[0].client.base_url",
			},
		}
		for _, tc := range badCases {
			cfg := loadHardenedNonDevAllInOneConfig(t)
			ev := makeValidEventsCfg()
			tc.mutate(&ev)
			cfg.Events = ev

			if err := cfg.ToAPIConfig().Validate(); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("%s: APIConfig.Validate() = %v, want substring %q", tc.name, err, tc.wantSub)
			}
			if err := cfg.ToWorkerProcessConfig().Validate(); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("%s: WorkerProcessConfig.Validate() = %v, want substring %q", tc.name, err, tc.wantSub)
			}
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("%s: AllInOneConfig.Validate() = %v, want substring %q", tc.name, err, tc.wantSub)
			}
		}

		// private_network relaxes strictTLS URL check on peer base_url while still rejecting weak dev secrets.
		priv := loadHardenedNonDevAllInOneConfig(t)
		priv.Security.TransportMode = TransportModePrivateNetwork
		priv.Events = makeValidEventsCfg()
		priv.Events.Peers[0].Client.BaseURL = "http://10.0.1.25:19090"
		if err := priv.ToAPIConfig().Validate(); err != nil {
			t.Fatalf("private_network non-dev HTTP peer URL should pass APIConfig.Validate(): %v", err)
		}
		if err := priv.ToWorkerProcessConfig().Validate(); err != nil {
			t.Fatalf("private_network non-dev HTTP peer URL should pass WorkerProcessConfig.Validate(): %v", err)
		}
		priv.Events.Peers[0].Client.SharedSecret = config.NewSecret("dev-secret")
		if err := priv.ToWorkerProcessConfig().Validate(); err == nil || !strings.Contains(err.Error(), "events.peers[0].client.shared_secret") {
			t.Fatalf("private_network non-dev weak peer secret must still fail, got %v", err)
		}
	})
}

func TestSharedWorkerSchemaIsolation(t *testing.T) {
	t.Parallel()
	w := jobs.DefaultWorkerConfig()
	for _, schema := range []*string{&w.Schema, &w.PeriodicSchema} {
		*schema = DefaultAgentWorkerSettings().WakeupRiverSchema
		if w.Validate() != nil || validateSharedWorkerConfig(w, "") == nil {
			t.Fatalf("schema %q must be valid only for dedicated workers", *schema)
		}
		*schema = ""
	}
}

func TestWakeupAttemptProjection(t *testing.T) {
	t.Parallel()
	settings := DefaultAgentWorkerSettings()
	if settings.WakeupConfig().WakeupMaxAttempts != 0 || settings.Validate() != nil {
		t.Fatal("omission must preserve inheritance")
	}
	for n := range 10 {
		settings.WakeupMaxAttempts = &n
		if (settings.Validate() == nil) != (n >= 1 && n <= 8) {
			t.Fatalf("unexpected worker attempt boundary: %d", n)
		}
		for producer := 1; producer <= 8; producer++ {
			if (settings.validate(producer) == nil) != (n == producer) {
				t.Fatalf("worker=%d producer=%d", n, producer)
			}
		}
	}
}

func TestDirectAgentWakeupConfigValidation(t *testing.T) {
	t.Parallel()

	def := agentsession.DefaultWakeupConfig()
	custom := agentsession.WakeupConfig{
		WakeupRiverSchema:  def.WakeupRiverSchema,
		WakeupWorkers:      4,
		MaxActiveTurns:     128,
		WakeupTimeout:      15 * time.Second,
		WakeupMaxAttempts:  4,
		TurnHandoffTimeout: 2 * time.Second,
	}
	inherited := def
	inherited.WakeupMaxAttempts = 3

	for _, tc := range []struct {
		name            string
		producerAttempt int
		wakeup          agentsession.WakeupConfig
		want            agentsession.WakeupConfig
		wantErr         string
	}{
		{
			name:    "negative attempts does not default to 5",
			wakeup:  agentsession.WakeupConfig{WakeupMaxAttempts: -1},
			wantErr: "agent_worker.wakeup_max_attempts",
		},
		{
			name:            "negative attempts does not inherit producer budget",
			producerAttempt: 3,
			wakeup:          agentsession.WakeupConfig{WakeupMaxAttempts: -1},
			wantErr:         "agent_worker.wakeup_max_attempts",
		},
		{
			name:    "negative wakeup workers rejected",
			wakeup:  agentsession.WakeupConfig{WakeupWorkers: -1},
			wantErr: "wakeup_workers must be >= 1",
		},
		{
			name:    "negative max active turns rejected",
			wakeup:  agentsession.WakeupConfig{MaxActiveTurns: -1},
			wantErr: "max_active_turns must be >= 1",
		},
		{
			name:    "negative wakeup timeout rejected",
			wakeup:  agentsession.WakeupConfig{WakeupTimeout: -time.Second},
			wantErr: "wakeup_timeout must be > 0",
		},
		{
			name:    "negative turn handoff timeout rejected",
			wakeup:  agentsession.WakeupConfig{TurnHandoffTimeout: -time.Second},
			wantErr: "turn_handoff_timeout must be > 0",
		},
		{
			name:    "attempts above upper bound rejected",
			wakeup:  agentsession.WakeupConfig{WakeupMaxAttempts: 9},
			wantErr: "agent_worker.wakeup_max_attempts",
		},
		{
			name:            "conflicting positive attempts rejected",
			producerAttempt: 3,
			wakeup:          agentsession.WakeupConfig{WakeupMaxAttempts: 4},
			wantErr:         "must match llm_requests.wakeup_max_attempts",
		},
		{
			name:   "zero values fill defaults",
			wakeup: agentsession.WakeupConfig{},
			want:   def,
		},
		{
			name:            "zero attempts inherits producer budget",
			producerAttempt: 3,
			wakeup:          agentsession.WakeupConfig{},
			want:            inherited,
		},
		{
			name:   "valid positive values preserved",
			wakeup: custom,
			want:   custom,
		},
		{
			name:            "matching positive attempts preserved",
			producerAttempt: 4,
			wakeup:          custom,
			want:            custom,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultAPIConfig()
			cfg.LLMRequests.WakeupMaxAttempts = tc.producerAttempt
			wakeup := tc.wakeup
			asm, err := AssembleWithExtension(cfg, InfraDeps{AgentWakeup: &wakeup}, Extension{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("AssembleWithExtension err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("AssembleWithExtension unexpected error: %v", err)
			}
			t.Cleanup(func() { _ = asm.Close() })
			if got := asm.AgentSession.WakeupConfig(); got != tc.want {
				t.Fatalf("AgentSession.WakeupConfig() = %+v, want %+v", got, tc.want)
			}
		})
	}

	// Explicit zero on dedicated worker settings remains rejected.
	zero := 0
	workerCfg := DefaultAgentWorkerConfig()
	workerCfg.Env = "test"
	workerCfg.AgentWorker.WakeupMaxAttempts = &zero
	if _, err := AssembleAgentWorker(workerCfg, AgentWorkerDeps{}); err == nil || !strings.Contains(err.Error(), "agent_worker.wakeup_max_attempts") {
		t.Fatalf("AssembleAgentWorker(explicit 0 attempts) err = %v, want attempt error", err)
	}
}

func TestAllInOneWakeupAttemptConflictWhenDisabled(t *testing.T) {
	loadAllInOne := func(t *testing.T, yamlBody, llmEnv string) (AllInOneConfig, error) {
		t.Helper()
		const prefix = "TEST_MEMOH_DISABLED_CONFLICT_"
		path := filepath.Join(t.TempDir(), "allinone.yaml")
		if err := os.WriteFile(path, []byte(yamlBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if llmEnv != "" {
			t.Setenv(prefix+"LLM_REQUESTS__WAKEUP_MAX_ATTEMPTS", llmEnv)
		}
		return config.Load(loadHardenedNonDevAllInOneConfig(t), []string{path}, prefix)
	}

	// Legacy YAML explicit 5 + env override 3 loads and assembles when embedded agent_worker is disabled.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{name: "default_disabled", yaml: "agent_worker: {wakeup_max_attempts: 5}\n"},
		{name: "explicit_disabled", yaml: "agent_worker: {enabled: false, wakeup_max_attempts: 5}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadAllInOne(t, tc.yaml, "3")
			if err != nil {
				t.Fatalf("disabled all-in-one must allow differing valid attempts, got %v", err)
			}
			if cfg.AgentWorker.Enabled {
				t.Fatal("embedded agent_worker must remain disabled")
			}
			if cfg.AgentWorker.WakeupMaxAttempts == nil || *cfg.AgentWorker.WakeupMaxAttempts != 5 || cfg.LLMRequests.WakeupMaxAttempts != 3 {
				t.Fatalf("config values mutated: worker=%v llm=%d", cfg.AgentWorker.WakeupMaxAttempts, cfg.LLMRequests.WakeupMaxAttempts)
			}
			wakeup := cfg.AgentWorker.WakeupConfig()
			asm, err := AssembleWithExtension(cfg.ToAPIConfig(), InfraDeps{
				AgentWakeup:        &wakeup,
				DisableAgentWakeup: !cfg.AgentWorker.Enabled,
			}, Extension{})
			if err != nil {
				t.Fatalf("AssembleWithExtension(disabled all-in-one) failed: %v", err)
			}
			t.Cleanup(func() { _ = asm.Close() })
		})
	}

	// Same conflicting values must still fail in split API (DisableAgentWakeup=false) and standalone worker.
	t.Run("split_api_and_standalone_worker_reject_conflict", func(t *testing.T) {
		cfg, err := loadAllInOne(t, "agent_worker: {enabled: false, wakeup_max_attempts: 5}\n", "3")
		if err != nil {
			t.Fatalf("load disabled all-in-one: %v", err)
		}
		wakeup := cfg.AgentWorker.WakeupConfig()
		if _, apiErr := AssembleWithExtension(cfg.ToAPIConfig(), InfraDeps{
			AgentWakeup: &wakeup,
		}, Extension{}); apiErr == nil || !strings.Contains(apiErr.Error(), "must match llm_requests.wakeup_max_attempts") {
			t.Fatalf("split API must still reject conflicting attempts, got %v", apiErr)
		}

		workerCfg := cfg.ToAgentWorkerConfig()
		workerCfg.WorkspaceOperations = testWorkerConnector(t)
		workerCfg.Redis.Addrs = []string{"127.0.0.1:6379"}
		if valErr := workerCfg.Validate(); valErr == nil || !strings.Contains(valErr.Error(), "must match llm_requests.wakeup_max_attempts") {
			t.Fatalf("standalone AgentWorkerConfig.Validate must still reject conflict, got %v", valErr)
		}
		if _, wErr := AssembleAgentWorker(workerCfg, AgentWorkerDeps{}); wErr == nil || !strings.Contains(wErr.Error(), "must match llm_requests.wakeup_max_attempts") {
			t.Fatalf("AssembleAgentWorker must still reject conflict, got %v", wErr)
		}
	})

	// Same YAML with agent_worker.enabled=true must still reject conflict during config load/validation.
	t.Run("enabled_rejects_conflict", func(t *testing.T) {
		_, err := loadAllInOne(t, "redis: {addrs: ['redis.internal:6379'], tls_enabled: true}\ndb: {max_conns: 32}\nagent_worker: {enabled: true, wakeup_max_attempts: 5}\n", "3")
		if err == nil || !strings.Contains(err.Error(), "must match llm_requests.wakeup_max_attempts") {
			t.Fatalf("enabled all-in-one Validate err = %v, want conflict", err)
		}
	})

	// Invalid field values remain rejected even when embedded agent_worker is disabled.
	for _, tc := range []struct {
		name    string
		yaml    string
		llmEnv  string
		wantErr string
	}{
		{name: "disabled_explicit_zero_worker", yaml: "agent_worker: {enabled: false, wakeup_max_attempts: 0}\n", llmEnv: "3", wantErr: "agent_worker.wakeup_max_attempts"},
		{name: "disabled_negative_worker", yaml: "agent_worker: {enabled: false, wakeup_max_attempts: -1}\n", llmEnv: "3", wantErr: "agent_worker.wakeup_max_attempts"},
		{name: "disabled_over_max_worker", yaml: "agent_worker: {enabled: false, wakeup_max_attempts: 9}\n", llmEnv: "3", wantErr: "agent_worker.wakeup_max_attempts"},
		{name: "disabled_negative_llm", yaml: "agent_worker: {enabled: false, wakeup_max_attempts: 5}\n", llmEnv: "-1", wantErr: "llm_requests.wakeup_max_attempts"},
		{name: "disabled_over_max_llm", yaml: "agent_worker: {enabled: false, wakeup_max_attempts: 5}\n", llmEnv: "9", wantErr: "llm_requests.wakeup_max_attempts"},
		{name: "disabled_negative_wakeup_workers", yaml: "agent_worker: {enabled: false, wakeup_workers: -1}\n", wantErr: "wakeup_workers must be >= 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadAllInOne(t, tc.yaml, tc.llmEnv); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("%s err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}

	// Matching positive values, omission inheritance, and negative direct WakeupConfig rejection remain unchanged.
	t.Run("matching_omission_and_negative_preserved", func(t *testing.T) {
		if _, err := loadAllInOne(t, "agent_worker: {enabled: false, wakeup_max_attempts: 3}\n", "3"); err != nil {
			t.Fatalf("disabled matching attempts failed: %v", err)
		}
		if _, err := loadAllInOne(t, "redis: {addrs: ['redis.internal:6379'], tls_enabled: true}\ndb: {max_conns: 32}\nagent_worker: {enabled: true, wakeup_max_attempts: 3}\n", "3"); err != nil {
			t.Fatalf("enabled matching attempts failed: %v", err)
		}

		cfg, err := loadAllInOne(t, "agent_worker: {enabled: false}\n", "3")
		if err != nil {
			t.Fatalf("omitted worker with llm=3 failed: %v", err)
		}
		wakeup := cfg.AgentWorker.WakeupConfig()
		asm, err := AssembleWithExtension(cfg.ToAPIConfig(), InfraDeps{
			AgentWakeup:        &wakeup,
			DisableAgentWakeup: true,
		}, Extension{})
		if err != nil {
			t.Fatalf("AssembleWithExtension(omitted worker) failed: %v", err)
		}
		t.Cleanup(func() { _ = asm.Close() })
		if got := asm.AgentSession.WakeupConfig().WakeupMaxAttempts; got != 3 {
			t.Fatalf("omitted worker budget = %d, want inherited 3", got)
		}

		// Negative direct AgentWakeup still fails even when DisableAgentWakeup=true.
		badWakeup := agentsession.WakeupConfig{WakeupMaxAttempts: -1}
		if _, badErr := AssembleWithExtension(cfg.ToAPIConfig(), InfraDeps{
			AgentWakeup:        &badWakeup,
			DisableAgentWakeup: true,
		}, Extension{}); badErr == nil || !strings.Contains(badErr.Error(), "agent_worker.wakeup_max_attempts") {
			t.Fatalf("DisableAgentWakeup must still reject negative WakeupMaxAttempts, got %v", badErr)
		}
	})
}

func TestAgentWorkerTurnHandoffTimeout(t *testing.T) {
	const (
		prefix      = "TEST_MEMOH_HANDOFF_"
		nonPositive = "turn_handoff_timeout must be > 0"
		overDrain   = "turn_handoff_timeout must be <= agent_worker.drain_timeout"
	)
	for _, tc := range []struct {
		name, yaml, drainEnv, handoffEnv string
		drain, handoff                   time.Duration
		wantErr                          string
	}{
		{name: "defaults", drain: 15 * time.Second, handoff: 5 * time.Second},
		{name: "legacy YAML", yaml: "drain_timeout: 3s", drain: 3 * time.Second, handoff: 3 * time.Second},
		{name: "legacy env", drainEnv: "3s", drain: 3 * time.Second, handoff: 3 * time.Second},
		{name: "equal to drain", yaml: "drain_timeout: 3s, turn_handoff_timeout: 3s", drain: 3 * time.Second, handoff: 3 * time.Second},
		{name: "longer than default", yaml: "turn_handoff_timeout: 6s", drain: 15 * time.Second, handoff: 6 * time.Second},
		{name: "env overrides YAML", yaml: "drain_timeout: 3s, turn_handoff_timeout: 5s", handoffEnv: "250ms", drain: 3 * time.Second, handoff: 250 * time.Millisecond},
		{name: "zero", yaml: "turn_handoff_timeout: 0s", wantErr: nonPositive},
		{name: "negative", handoffEnv: "-1s", wantErr: nonPositive},
		{name: "explicit default", yaml: "drain_timeout: 3s, turn_handoff_timeout: 5s", wantErr: overDrain},
		{name: "env over drain", drainEnv: "5s", handoffEnv: "6s", wantErr: overDrain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			if tc.yaml != "" {
				path := filepath.Join(t.TempDir(), "worker.yaml")
				if err := os.WriteFile(path, []byte("agent_worker: {"+tc.yaml+"}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				paths = []string{path}
			}
			if tc.drainEnv != "" {
				t.Setenv(prefix+"AGENT_WORKER__DRAIN_TIMEOUT", tc.drainEnv)
			}
			if tc.handoffEnv != "" {
				t.Setenv(prefix+"AGENT_WORKER__TURN_HANDOFF_TIMEOUT", tc.handoffEnv)
			}
			check := func(mode string, cfg AgentWorkerConfig, loadErr error) {
				t.Helper()
				if tc.wantErr != "" {
					if loadErr == nil || !strings.Contains(loadErr.Error(), tc.wantErr) {
						t.Fatalf("%s: load error = %v, want %q", mode, loadErr, tc.wantErr)
					}
					return
				}
				if loadErr != nil {
					t.Fatalf("%s: load: %v", mode, loadErr)
				}
				var deps AgentWorkerDeps
				if mode != "dedicated" {
					deps.WorkspaceOperations = struct{ sessionpub.WorkspaceOperations }{}
				}
				worker, err := AssembleAgentWorker(cfg, deps)
				if err != nil {
					t.Fatalf("%s: assemble: %v", mode, err)
				}
				t.Cleanup(func() { _ = worker.Close() })
				if got := worker.workerCfg.DrainTimeout; got != tc.drain {
					t.Fatalf("%s: drain timeout = %s, want %s", mode, got, tc.drain)
				}
				if got := worker.AgentSession.WakeupConfig().TurnHandoffTimeout; got != tc.handoff {
					t.Fatalf("%s: turn handoff timeout = %s, want %s", mode, got, tc.handoff)
				}
			}

			base := loadHardenedNonDevAllInOneConfig(t)
			base.WorkerDB.MaxConns = 24
			worker := base.ToAgentWorkerConfig()
			worker.WorkspaceOperations = testWorkerConnector(t)
			dedicated, err := config.Load(worker, paths, prefix)
			check("dedicated", dedicated, err)
			for mode, enabled := range map[string]bool{"embedded": true, "disabled": false} {
				base.AgentWorker.Enabled = enabled
				all, loadErr := config.Load(base, paths, prefix)
				check(mode, all.ToAgentWorkerConfig(), loadErr)
			}
		})
	}
}

func TestOSSConfigLoadRejectsLegacyTopLevelStorage(t *testing.T) {
	ossYAML := filepath.Join("..", "..", "deploy", "configs", "oss.yaml")

	legacyYAML := filepath.Join(t.TempDir(), "legacy-storage.yaml")
	if err := os.WriteFile(legacyYAML, []byte("storage:\n  endpoint: \"http://127.0.0.1:19000\"\n  bucket: \"legacy\"\n"), 0o600); err != nil {
		t.Fatalf("write legacy storage yaml: %v", err)
	}
	if _, err := config.Load(DefaultAllInOneConfig(), []string{ossYAML, legacyYAML}, ""); err == nil {
		t.Fatal("expected strict OSS config.Load to reject removed top-level storage YAML block")
	}

	const envPrefix = "TEST_MEMOH_"
	t.Setenv(envPrefix+"STORAGE__ENDPOINT", "http://127.0.0.1:19000")
	if _, err := config.Load(DefaultAllInOneConfig(), []string{ossYAML}, envPrefix); err == nil {
		t.Fatal("expected strict OSS config.Load to reject removed MEMOH_STORAGE__* env var")
	}
}

func TestBootstrapDerivesLLMRequestsKeyAndValidatesSSRF(t *testing.T) {
	t.Parallel()

	cfg := DefaultAPIConfig()
	cfg.Security.SecretKey = config.NewSecret("9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")
	resolved, err := cfg.ResolveSecurityDefaults()
	if err != nil {
		t.Fatalf("ResolveSecurityDefaults: %v", err)
	}
	if resolved.LLMRequests.SecretEncryptionKey.IsEmpty() {
		t.Fatal("expected llm_requests.secret_encryption_key to be derived from security.secret_key")
	}
	if resolved.LLMRequests.SecretEncryptionKey.ExposeSecret() == resolved.IAM.TOTPEncryptionKey.ExposeSecret() {
		t.Fatal("expected distinct HKDF subkeys for llm_requests and iam")
	}

	explicit := cfg
	explicit.LLMRequests.SecretEncryptionKey = config.NewSecret("2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae")
	resolvedExplicit, err := explicit.ResolveSecurityDefaults()
	if err != nil {
		t.Fatalf("ResolveSecurityDefaults(explicit): %v", err)
	}
	if resolvedExplicit.LLMRequests.SecretEncryptionKey.ExposeSecret() != explicit.LLMRequests.SecretEncryptionKey.ExposeSecret() {
		t.Fatal("explicit llm_requests.secret_encryption_key must take precedence over HKDF derivation")
	}

	// Non-dev strict_tls rejects allow_insecure_custom_base_url across API, AgentWorker, and AllInOne configs.
	strictAll := loadHardenedNonDevAllInOneConfig(t)
	strictAll.LLMRequests.AllowInsecureCustomBaseURL = true
	if vErr := strictAll.Validate(); vErr == nil || !strings.Contains(vErr.Error(), "allow_insecure_custom_base_url") {
		t.Fatalf("expected strict_tls AllInOneConfig to reject allow_insecure_custom_base_url, got %v", vErr)
	}
	if vErr := strictAll.ToAPIConfig().Validate(); vErr == nil || !strings.Contains(vErr.Error(), "allow_insecure_custom_base_url") {
		t.Fatalf("expected strict_tls APIConfig to reject allow_insecure_custom_base_url, got %v", vErr)
	}
	if vErr := strictAll.ToAgentWorkerConfig().Validate(); vErr == nil || !strings.Contains(vErr.Error(), "allow_insecure_custom_base_url") {
		t.Fatalf("expected strict_tls AgentWorkerConfig to reject allow_insecure_custom_base_url, got %v", vErr)
	}

	// private_network permits allow_insecure_custom_base_url for self-hosted gateways.
	privAll := strictAll
	privAll.Security.TransportMode = TransportModePrivateNetwork
	if vErr := privAll.Validate(); vErr != nil {
		t.Fatalf("expected private_network AllInOneConfig to allow allow_insecure_custom_base_url, got %v", vErr)
	}
}

func TestAgentSessionDependencies(t *testing.T) {
	t.Parallel()

	req := llm.StreamRequest{
		TenantID:   uuid.NewV7(),
		ProviderID: llm.NewProviderID(),
		Input:      []llm.InputItem{llm.MessageItem{Role: llm.RoleUser, Text: "hello"}},
	}
	resolver := &sessionTargetResolver{target: sessionspi.ResolvedTarget{
		TenantID:   req.TenantID,
		ProviderID: req.ProviderID,
		Config:     llm.ResponsesConfig{BaseURL: "https://model.invalid/v1", DefaultModel: "host-model"},
		Models:     []llm.ModelSpec{{ID: "host-model", ContextWindow: new(int64(256000))}},
		Credential: sessionspi.NoCredential(),
	}}
	var usage sessionUsageRecorder
	ext := Extension{AgentSession: sessionspi.Extension{TargetResolver: resolver, Metering: &usage}}
	api, err := AssembleWithExtension(DefaultAPIConfig(), InfraDeps{}, ext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })

	// Platform worker assembly stays strictly decoupled from AgentCore wakeup execution.
	platformWorker, err := AssembleWorkersWithExtension(InfraDeps{}, ext)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = platformWorker.Close() })
	for _, queue := range []string{sessionpub.WakeupQueueName, "agentcore_event_maintenance"} {
		if _, leaked := platformWorker.Registry.Queues()[queue]; leaked {
			t.Fatalf("platform WorkerAssembly must not register %q queue", queue)
		}
	}

	// Dedicated AgentCore worker assembly owns the turn-execution module without an Operator,
	// normalizes empty wakeup schema to agentcore_jobs, and rejects explicit "public".
	emptySchemaCfg := DefaultAgentWorkerConfig()
	emptySchemaCfg.Env = "test"
	emptySchemaCfg.AgentWorker.WakeupRiverSchema = ""
	emptySchemaCfg.LLMRequests.WakeupMaxAttempts = 3
	agentWorker, err := AssembleAgentWorker(emptySchemaCfg, AgentWorkerDeps{
		Extension: ext.AgentSession,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentWorker.Close() })
	if got := agentWorker.AgentSession.WakeupConfig().WakeupMaxAttempts; got != emptySchemaCfg.LLMRequests.WakeupMaxAttempts {
		t.Fatalf("omitted worker budget did not preserve the producer budget: %d", got)
	}
	if agentWorker.AgentSession.WakeupConfig().WakeupRiverSchema != sessionpub.DefaultWakeupRiverSchema {
		t.Fatalf("expected empty wakeup schema to normalize to %q, got %q", sessionpub.DefaultWakeupRiverSchema, agentWorker.AgentSession.WakeupConfig().WakeupRiverSchema)
	}
	if api.AgentSession.Operator() == nil || agentWorker.AgentSession.Operator() != nil {
		t.Fatal("only the API may accept session commands")
	}

	publicSchemaCfg := DefaultAgentWorkerConfig()
	publicSchemaCfg.Env = "test"
	publicSchemaCfg.AgentWorker.WakeupRiverSchema = "public"
	if _, pubErr := AssembleAgentWorker(publicSchemaCfg, AgentWorkerDeps{}); pubErr == nil {
		t.Fatal("AssembleAgentWorker must reject explicit public wakeup schema")
	}
	publicWakeup := DefaultAgentWorkerConfig().AgentWorker.WakeupConfig()
	publicWakeup.WakeupRiverSchema = "public"
	if _, pubErr := AssembleWithExtension(DefaultAPIConfig(), InfraDeps{AgentWakeup: &publicWakeup}, ext); pubErr == nil {
		t.Fatal("AssembleWithExtension must reject explicit public wakeup schema")
	}

	// Producer-side llm_requests.wakeup_max_attempts propagates to split cmd/api assemblies without agent_worker config.
	customAPICfg := DefaultAPIConfig()
	customAPICfg.LLMRequests.WakeupMaxAttempts = 3
	customAPI, err := AssembleWithExtension(customAPICfg, InfraDeps{}, ext)
	if err != nil {
		t.Fatalf("AssembleWithExtension(custom llm_requests.wakeup_max_attempts): %v", err)
	}
	t.Cleanup(func() { _ = customAPI.Close() })
	if got := customAPI.AgentSession.WakeupConfig().WakeupMaxAttempts; got != 3 {
		t.Fatalf("API AgentSession WakeupMaxAttempts = %d, want 3", got)
	}
	badAPICfg := DefaultAPIConfig()
	badAPICfg.LLMRequests.WakeupMaxAttempts = -1
	if valErr := badAPICfg.Validate(); valErr == nil {
		t.Fatal("expected negative llm_requests.wakeup_max_attempts to fail validation")
	}

	// DisableAgentWakeup prevents single-binary deployments from admitting blackhole wakeups when agent_worker.enabled=false.
	disabledAPI, err := AssembleWithExtension(DefaultAPIConfig(), InfraDeps{DisableAgentWakeup: true}, ext)
	if err != nil {
		t.Fatalf("AssembleWithExtension(DisableAgentWakeup): %v", err)
	}
	t.Cleanup(func() { _ = disabledAPI.Close() })
	chatActor := uuid.NewV7()
	chatCtx := authctxtest.WithCustomer(t.Context(), chatActor, req.TenantID, sessionpub.PermChatUse)
	_, submitErr := disabledAPI.AgentSession.Operator().SubmitControl(chatCtx, sessionop.Submission{
		TenantID: req.TenantID, ActorID: chatActor,
		ConversationID: uuid.NewV7().String(), MessageID: uuid.NewV7().String(),
		Action: &sessionop.InputCommand{Text: "hello", ProviderID: req.ProviderID},
	})
	if submitErr == nil || !strings.Contains(submitErr.Error(), "turn coordination is not configured") {
		t.Fatalf("SubmitControl with DisableAgentWakeup err = %v, want precondition coordination unavailable", submitErr)
	}

	// MarkDraining broadcasts via Container.NotifyDrain without direct AgentSession coupling.
	NewHTTPServers(DefaultAPIConfig(), api, nil).MarkDraining()

	// Exercise both clients without dialing the resolved endpoint.
	ctx, cancel := context.WithCancel(authctxtest.WithCustomer(t.Context(), uuid.NewV7(), req.TenantID, sessionpub.PermProvidersWrite))
	cancel()
	for i, client := range []llm.Client{api.AgentSession.Client(), agentWorker.AgentSession.Client()} {
		if _, err = client.Stream(ctx, req, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("client %d: expected cancellation, got %v", i, err)
		}
		if len(usage) != i+1 || usage[i].Operation != sessionspi.OperationStream ||
			usage[i].TenantID != req.TenantID || usage[i].ProviderID != req.ProviderID || usage[i].Model != "host-model" {
			t.Fatalf("client %d: expected one metered call to the host target, got %+v", i, usage)
		}
	}
}

func TestOSSDefaultExtraResetGUCsAndPoolHardening(t *testing.T) {
	t.Parallel()

	want := []string{
		"app.api_key_sha256",
		"app.iam_erasure_email",
		"app.invite_token_sha256",
		"app.workspace_credential_sha256",
		"app.workspace_enrollment_sha256",
	}
	got := DefaultExtraResetGUCs()
	if !slices.Equal(got, want) {
		t.Fatalf("DefaultExtraResetGUCs() = %v, want %v", got, want)
	}
	// Mutating returned slice must not affect subsequent calls.
	got[0] = "app.mutated"
	if again := DefaultExtraResetGUCs(); !slices.Equal(again, want) {
		t.Fatalf("DefaultExtraResetGUCs() mutated across calls: %v", again)
	}

	base := db.DefaultPoolConfig()
	base.ExtraResetGUCs = []string{"app.operator_custom"}

	prodMulti := ApplyDefaultPoolHardening(base, "production", iampub.TenancyModeMulti)
	if !prodMulti.RequireRLSNonSuperuser {
		t.Fatal("expected production + multi_tenant to set RequireRLSNonSuperuser=true")
	}
	for _, guc := range append([]string{"app.operator_custom"}, want...) {
		if !slices.Contains(prodMulti.ExtraResetGUCs, guc) {
			t.Fatalf("ApplyDefaultPoolHardening missing GUC %q in %v", guc, prodMulti.ExtraResetGUCs)
		}
	}
	if len(base.ExtraResetGUCs) != 1 {
		t.Fatalf("ApplyDefaultPoolHardening mutated caller slice: %v", base.ExtraResetGUCs)
	}

	prodSingle := ApplyDefaultPoolHardening(base, "production", iampub.TenancyModeSingle)
	if prodSingle.RequireRLSNonSuperuser {
		t.Fatal("expected production + single_tenant to leave RequireRLSNonSuperuser=false")
	}

	devMulti := ApplyDefaultPoolHardening(base, "dev", iampub.TenancyModeMulti)
	if devMulti.RequireRLSNonSuperuser {
		t.Fatal("expected dev + multi_tenant to leave RequireRLSNonSuperuser=false")
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgxpool"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/cmd/seed/seedlib"
	"github.com/felinics/memoh/v2/server/db/migrations"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var ossSeedCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_full", jobs.MigrateOptionsFingerprint(app.RiverMigrateOptions()), migrations.FS),
	Migrate:     bootstrap.RunMigrations,
})

func TestMain(m *testing.M) {
	os.Exit(ossSeedCluster.RunMain(m))
}

func TestMockOIDCTemplateNoDrift(t *testing.T) {
	t.Parallel()

	tplPath := filepath.Join("..", "..", "..", "deploy", "dev", "mock-oidc", "config.template.yaml")
	disk, err := os.ReadFile(tplPath)
	if err != nil {
		t.Fatalf("read %s: %v", tplPath, err)
	}
	want, err := renderOSSOIDCConfig(seedlib.DefaultCoreSpec(profileRich))
	if err != nil {
		t.Fatalf("renderOSSOIDCConfig: %v", err)
	}
	if !bytes.Equal(disk, want) {
		t.Fatalf("deploy/dev/mock-oidc/config.template.yaml drifted from server/cmd/seed -profile=rich -render-oidc-only;\nregenerate with: go run ./server/cmd/seed -profile=rich -render-oidc-only -oidc-out=deploy/dev/mock-oidc/config.template.yaml")
	}
}

func TestSeedCLIArgsAndRenderOIDCOnly(t *testing.T) {
	t.Parallel()

	t.Run("render_oidc_only_stdout_and_file", func(t *testing.T) {
		t.Parallel()
		fs := flag.NewFlagSet("seed", flag.ContinueOnError)
		opts, err := parseCLIFlags(fs, []string{
			"-profile=minimal",
			"-owners=3",
			"-admins=1",
			"-users=8",
			"-tenants=4",
			"-render-oidc-only",
		})
		if err != nil {
			t.Fatalf("parseCLIFlags: %v", err)
		}
		var stdout bytes.Buffer
		opts.stdout = &stdout
		opts.stderr = &bytes.Buffer{}
		if runErr := runWithOptions(t.Context(), opts); runErr != nil {
			t.Fatalf("runWithOptions(-render-oidc-only stdout): %v", runErr)
		}
		rendered := stdout.String()
		for _, want := range []string{
			"founder@dev.memoh.ai",
			"founder-2@dev.memoh.ai",
			"founder-3@dev.memoh.ai",
			"admin@dev.memoh.ai",
			seedlib.JITCustomerEmail,
			seedlib.DefaultCustomerOIDCClientID,
		} {
			if !strings.Contains(rendered, want) {
				t.Errorf("rendered Dex YAML missing %q", want)
			}
		}

		outPath := filepath.Join(t.TempDir(), "config.local.yaml")
		opts.oidcOutPath = outPath
		if runErr := runWithOptions(t.Context(), opts); runErr != nil {
			t.Fatalf("runWithOptions(-render-oidc-only file): %v", runErr)
		}
		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("read rendered file: %v", err)
		}
		if string(got) != rendered {
			t.Fatal("file output differs from stdout output")
		}
	})

	t.Run("conflicting_alias_flags_rejected", func(t *testing.T) {
		t.Parallel()
		fs := flag.NewFlagSet("seed", flag.ContinueOnError)
		if _, err := parseCLIFlags(fs, []string{"-users=5", "-extra-users=10"}); err == nil {
			t.Fatal("expected conflicting -users/-extra-users to fail")
		}
		fs2 := flag.NewFlagSet("seed", flag.ContinueOnError)
		if _, err := parseCLIFlags(fs2, []string{"-tenants=3", "-extra-tenants=6"}); err == nil {
			t.Fatal("expected conflicting -tenants/-extra-tenants to fail")
		}
	})

	t.Run("totp_only_default_custom_uri_and_invalid", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		fs := flag.NewFlagSet("seed", flag.ContinueOnError)
		opts, err := parseCLIFlags(fs, []string{"-totp", "-json"})
		if err != nil {
			t.Fatalf("parseCLIFlags(-totp -json): %v", err)
		}
		opts.stdout = &out
		opts.stderr = &bytes.Buffer{}
		if runErr := runWithOptions(t.Context(), opts); runErr != nil {
			t.Fatalf("runWithOptions(-totp -json): %v", runErr)
		}
		var res struct {
			Account          string `json:"account"`
			Secret           string `json:"secret"`
			Code             string `json:"code"`
			RemainingSeconds int    `json:"remaining_seconds"`
		}
		if unmarshalErr := json.Unmarshal(out.Bytes(), &res); unmarshalErr != nil {
			t.Fatalf("unmarshal totp json: %v\nraw: %s", unmarshalErr, out.String())
		}
		if res.Account != seedlib.DefaultMFAAccountEmail ||
			res.Secret != seedlib.DeterministicMFATOTPSecret(seedlib.DefaultSeed) ||
			len(res.Code) != 6 || res.RemainingSeconds < 1 || res.RemainingSeconds > 30 {
			t.Fatalf("unexpected default totp output: %+v", res)
		}

		// Custom otpauth:// URI input normalizes secret and extracts label.
		out.Reset()
		uri := "otpauth://totp/Memoh:custom@dev.memoh.ai?secret=jbsw-y3dp%20ehpk3pxp=&issuer=Memoh"
		fsURI := flag.NewFlagSet("seed", flag.ContinueOnError)
		optsURI, err := parseCLIFlags(fsURI, []string{"-totp", "-totp-secret=" + uri, "-json"})
		if err != nil {
			t.Fatalf("parseCLIFlags(uri): %v", err)
		}
		optsURI.stdout = &out
		optsURI.stderr = &bytes.Buffer{}
		if runErr := runWithOptions(t.Context(), optsURI); runErr != nil {
			t.Fatalf("runWithOptions(uri): %v", runErr)
		}
		if unmarshalErr := json.Unmarshal(out.Bytes(), &res); unmarshalErr != nil {
			t.Fatalf("unmarshal uri totp json: %v", unmarshalErr)
		}
		if res.Secret != "JBSWY3DPEHPK3PXP" || res.Account != "Memoh:custom@dev.memoh.ai" || len(res.Code) != 6 {
			t.Fatalf("unexpected uri totp output: %+v", res)
		}

		// Invalid Base32 secret must fail loudly.
		fsBad := flag.NewFlagSet("seed", flag.ContinueOnError)
		optsBad, err := parseCLIFlags(fsBad, []string{"-totp", "-totp-secret=not-valid-base32!!!"})
		if err != nil {
			t.Fatalf("parseCLIFlags(bad): %v", err)
		}
		optsBad.stdout = &bytes.Buffer{}
		optsBad.stderr = &bytes.Buffer{}
		if runErr := runWithOptions(t.Context(), optsBad); runErr == nil {
			t.Fatal("expected invalid base32 secret to fail")
		}
	})
}

func TestSeedRefusesNonDevEnvironments(t *testing.T) {
	t.Parallel()

	for _, env := range []string{"prod", "staging", "production"} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			cfgPath := filepath.Join(t.TempDir(), env+".yaml")
			yamlBody := `env: ` + env + `
security:
  secret_key: "prod-master-secret-key-at-least-32-chars!"
  transport_mode: private_network
db:
  dsn: "postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=disable"
iam:
  public_base_url: "http://memoh.internal:18080"
  frontend_base_url: "http://memoh.internal:3000"
`
			if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
				t.Fatal(err)
			}
			err := runWithOptions(t.Context(), seedOptions{
				cfgPath: cfgPath,
				profile: profileMinimal,
				stdout:  &bytes.Buffer{},
				stderr:  &bytes.Buffer{},
			})
			if !errors.Is(err, errSeedNonDevRefused) {
				t.Fatalf("runWithOptions(%s) = %v, want %v", env, err, errSeedNonDevRefused)
			}
		})
	}
}

func TestSeedRejectsUnknownProfile(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", "full", "staging", "enterprise"} {
		if _, err := parseProfile(bad); !errors.Is(err, errInvalidProfile) {
			t.Fatalf("parseProfile(%q) = %v, want %v", bad, err, errInvalidProfile)
		}
	}
	if got, err := parseProfile("scale"); err != nil || got != profileScale {
		t.Fatalf("parseProfile(scale) = (%q, %v), want (%q, nil)", got, err, profileScale)
	}
}

func TestSeedMinimalAndRichIdempotentJSONAndLiveAuthPG18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	cluster := ossSeedCluster.Acquire(t)

	t.Run("minimal_profile_2x_idempotent", func(t *testing.T) {
		t.Parallel()
		testDB := cluster.NewDatabase(t)
		cfg := buildTestAllInOneConfig(t, testDB)
		conns, err := openSeedConns(t.Context(), cfg)
		if err != nil {
			t.Fatalf("openSeedConns: %v", err)
		}
		t.Cleanup(func() { conns.Close(t.Context()) })

		spec := seedlib.DefaultCoreSpec(profileMinimal)
		now := time.Now().UTC()
		first, err := seedFixtures(t.Context(), conns, cfg, spec, now)
		if err != nil {
			t.Fatalf("first minimal seed: %v", err)
		}
		second, err := seedFixtures(t.Context(), conns, cfg, spec, now)
		if err != nil {
			t.Fatalf("second minimal seed: %v", err)
		}
		b1, err := json.Marshal(first)
		if err != nil {
			t.Fatalf("marshal first minimal report: %v", err)
		}
		b2, err := json.Marshal(second)
		if err != nil {
			t.Fatalf("marshal second minimal report: %v", err)
		}
		if second.Counts != first.Counts || !bytes.Equal(b1, b2) {
			t.Fatalf("non-idempotent minimal seed:\nfirst=%s\nsecond=%s", b1, b2)
		}
		assertMinimalOSSSeedCounts(t, spec, first)
		if first.Credentials.LocalPassword != seedlib.DefaultLocalPassword || first.URLs.WebPortal == "" {
			t.Fatalf("expected minimal OSS seed to expose local password and web portal URL: creds=%+v urls=%+v", first.Credentials, first.URLs)
		}
		if len(first.Customers) == 0 || first.Customers[0].Email != founderEmail {
			t.Fatalf("expected primary founder anchor in minimal customers: %+v", first.Customers)
		}
		if spec.Actors.Owners >= 2 && (len(first.Customers) < 2 || first.Customers[1].Email != "founder-2@dev.memoh.ai") {
			t.Fatalf("expected secondary owner anchor in minimal customers: %+v", first.Customers)
		}
		if !iampub.IsSessionTokenShape(first.Credentials.CustomerSessionToken) ||
			first.Credentials.PersonalAccessToken == "" ||
			first.Credentials.TenantAPIKey == "" {
			t.Fatalf("minimal seed produced invalid credential shapes: %+v", first.Credentials)
		}
	})

	t.Run("rich_profile_2x_idempotent_json_diversity_and_live_auth", func(t *testing.T) {
		t.Parallel()
		testDB := cluster.NewDatabase(t)
		cfgPath := writeTestDevYAML(t, testDB)
		oidcPath := filepath.Join(t.TempDir(), "config.local.yaml")

		var out1, err1 bytes.Buffer
		if err := runWithOptions(t.Context(), seedOptions{
			cfgPath:     cfgPath,
			profile:     profileRich,
			oidcOutPath: oidcPath,
			jsonOut:     true,
			stdout:      &out1,
			stderr:      &err1,
		}); err != nil {
			t.Fatalf("first rich runWithOptions(-json): %v", err)
		}
		var rep1 seedReport
		if err := json.Unmarshal(out1.Bytes(), &rep1); err != nil {
			t.Fatalf("unmarshal rich JSON output 1: %v\nraw:\n%s", err, out1.String())
		}
		if !rep1.OIDCConfigChanged || rep1.OIDCConfigPath != oidcPath {
			t.Fatalf("expected first OIDC config write to report changed=true, got path=%q changed=%v", rep1.OIDCConfigPath, rep1.OIDCConfigChanged)
		}

		var out2, err2 bytes.Buffer
		if err := runWithOptions(t.Context(), seedOptions{
			cfgPath:     cfgPath,
			profile:     profileRich,
			oidcOutPath: oidcPath,
			jsonOut:     true,
			stdout:      &out2,
			stderr:      &err2,
		}); err != nil {
			t.Fatalf("second rich runWithOptions(-json): %v", err)
		}
		var rep2 seedReport
		if err := json.Unmarshal(out2.Bytes(), &rep2); err != nil {
			t.Fatalf("unmarshal rich JSON output 2: %v\nraw:\n%s", err, out2.String())
		}
		if rep2.OIDCConfigChanged {
			t.Fatal("expected second OIDC config write to report changed=false")
		}
		// Normalize expected OIDCConfigChanged delta before byte comparison.
		rep1Cmp := rep1
		rep1Cmp.OIDCConfigChanged = false
		c1, err := json.Marshal(rep1Cmp)
		if err != nil {
			t.Fatalf("marshal first rich report: %v", err)
		}
		c2, err := json.Marshal(rep2)
		if err != nil {
			t.Fatalf("marshal second rich report: %v", err)
		}
		if rep2.Counts != rep1.Counts || !bytes.Equal(c1, c2) {
			t.Fatalf("non-idempotent rich seed report:\nfirst=%s\nsecond=%s", c1, c2)
		}

		assertRichOSSSeedCounts(t, rep1)
		if rep1.FounderEmail != founderEmail ||
			rep1.Credentials.LocalPassword != seedlib.DefaultLocalPassword ||
			rep1.SuspendedEmail != seedlib.SuspendedEmail ||
			rep1.URLs.WebPortal == "" ||
			rep1.PendingInvitation == nil || rep1.PendingInvitation.Token == "" || !strings.Contains(rep1.PendingInvitation.URL, "/teams/invites/") ||
			rep1.MFAAccount == nil || rep1.MFAAccount.Email != seedlib.DefaultMFAAccountEmail || rep1.MFAAccount.TOTPSecret == "" || len(rep1.MFAAccount.RecoveryCodes) == 0 {
			t.Fatalf("unexpected rich interactive fixtures: creds=%+v urls=%+v inv=%+v mfa=%+v", rep1.Credentials, rep1.URLs, rep1.PendingInvitation, rep1.MFAAccount)
		}

		verifyRichDiversityInDB(t, testDB, rep1)

		var cheatOut, cheatErr bytes.Buffer
		if err := runWithOptions(t.Context(), seedOptions{
			cfgPath: cfgPath,
			profile: profileRich,
			jsonOut: false,
			stdout:  &cheatOut,
			stderr:  &cheatErr,
		}); err != nil {
			t.Fatalf("third rich runWithOptions(cheat sheet): %v", err)
		}
		cheat := cheatOut.String()
		for _, want := range []string{
			"Memoh OSS Dev Seed Cheat Sheet",
			"Web Portal:",
			fmt.Sprintf("OWNER (x%d):", rep1.Spec.Actors.Owners),
			"founder@dev.memoh.ai",
			fmt.Sprintf("ADMIN (x%d):", rep1.Spec.Actors.Admins),
			"admin@dev.memoh.ai",
			seedlib.DefaultMFAAccountEmail,
			fmt.Sprintf("MEMBER (x%d):", rep1.Spec.Actors.Members),
			"member@dev.memoh.ai",
			"SUSPENDED:",
			seedlib.SuspendedEmail,
			"MFA (TOTP):",
			seedlib.DefaultMFAAccountEmail,
			seedlib.JITCustomerEmail,
			"Local Password (default): founder@dev.memoh.ai / " + seedlib.DefaultLocalPassword,
			"TOTP MFA / Step-Up:",
			rep1.MFAAccount.TOTPSecret,
			"Tenant Invite Link:",
			rep1.PendingInvitation.URL,
			rep1.Credentials.CustomerSessionCookie,
			rep1.Credentials.PersonalAccessToken,
			rep1.Credentials.TenantAPIKey,
		} {
			if !strings.Contains(cheat, want) {
				t.Errorf("cheat sheet missing %q\ncheat:\n%s", want, cheat)
			}
		}

		verifyLiveSeededCredentials(t, testDB, rep1)
	})

	t.Run("custom_spec_and_scale_pg18", func(t *testing.T) {
		t.Parallel()
		const (
			scaleFactor      = 2
			owners           = 3
			admins           = 2
			members          = 1
			baseExtraUsers   = 6
			baseExtraTenants = 5
			baseSecEvents    = 10
			baseInboxItems   = 12
		)
		buildSpecYAML := func(scale int) string {
			return fmt.Sprintf(`
profile: minimal
seed: custom-seed-99
at: "2026-12-08T12:00:00Z"
scale: %d
actors:
  owners: %d
  admins: %d
  members: %d
  extra_users: %d
  extra_tenants: %d
  include_suspended_user: true
volumes:
  security_events: %d
  inbox_items: %d
`, scale, owners, admins, members, baseExtraUsers, baseExtraTenants, baseSecEvents, baseInboxItems)
		}
		runCustomSeed := func(scale int) seedReport {
			t.Helper()
			dbInst := cluster.NewDatabase(t)
			cfgPath := writeTestDevYAML(t, dbInst)
			specPath := writeTempYAML(t, fmt.Sprintf("custom-seed-scale-%d.yaml", scale), buildSpecYAML(scale))
			var out bytes.Buffer
			if err := runWithOptions(t.Context(), seedOptions{
				cfgPath:  cfgPath,
				profile:  profileMinimal,
				specPath: specPath,
				jsonOut:  true,
				stdout:   &out,
				stderr:   &bytes.Buffer{},
			}); err != nil {
				t.Fatalf("custom spec runWithOptions(scale=%d): %v", scale, err)
			}
			var rep seedReport
			if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
				t.Fatalf("unmarshal custom spec JSON (scale=%d): %v", scale, err)
			}
			return rep
		}

		base := runCustomSeed(1)
		scaled := runCustomSeed(scaleFactor)

		namedUsers := owners + admins + members
		if len(base.Customers) != namedUsers || len(scaled.Customers) != len(base.Customers) {
			t.Fatalf("named customer counts changed under scale: base=%d scaled=%d want=%d", len(base.Customers), len(scaled.Customers), namedUsers)
		}
		// Minimal profile with include_suspended_user=true seeds named users + 1 suspended anchor + scaled extra_users,
		// and 1 primary tenant + scaled extra_tenants.
		if base.Counts.Users != namedUsers+1+baseExtraUsers ||
			base.Counts.Tenants != 1+baseExtraTenants ||
			base.Counts.SecurityEvents != baseSecEvents ||
			base.Counts.InboxItems != baseInboxItems {
			t.Fatalf("unexpected baseline custom counts: %+v", base.Counts)
		}
		if scaled.Counts.Users-base.Counts.Users != baseExtraUsers*(scaleFactor-1) ||
			scaled.Counts.Tenants-base.Counts.Tenants != baseExtraTenants*(scaleFactor-1) ||
			scaled.Counts.SecurityEvents != base.Counts.SecurityEvents*scaleFactor ||
			scaled.Counts.InboxItems != base.Counts.InboxItems*scaleFactor {
			t.Fatalf("custom counts did not scale proportionally (scale=%d): base=%+v scaled=%+v", scaleFactor, base.Counts, scaled.Counts)
		}
		if scaled.FounderUserUUID == seedlib.FounderUserID {
			t.Fatal("expected custom seed to produce distinct UUIDs from DefaultSeed")
		}
	})

	t.Run("novice_oss_yaml_single_tenant", func(t *testing.T) {
		t.Parallel()
		testDB := cluster.NewDatabase(t)
		cfgPath := writeTestNoviceOSSYAML(t, testDB)

		var out1, err1 bytes.Buffer
		if err := runWithOptions(t.Context(), seedOptions{
			cfgPath: cfgPath,
			profile: profileRich,
			jsonOut: true,
			stdout:  &out1,
			stderr:  &err1,
		}); err != nil {
			t.Fatalf("first novice oss.yaml runWithOptions: %v", err)
		}
		var rep1 seedReport
		if err := json.Unmarshal(out1.Bytes(), &rep1); err != nil {
			t.Fatalf("unmarshal novice JSON 1: %v\nraw:\n%s", err, out1.String())
		}

		var out2, err2 bytes.Buffer
		if err := runWithOptions(t.Context(), seedOptions{
			cfgPath: cfgPath,
			profile: profileRich,
			jsonOut: true,
			stdout:  &out2,
			stderr:  &err2,
		}); err != nil {
			t.Fatalf("second novice oss.yaml runWithOptions: %v", err)
		}
		if !bytes.Equal(out1.Bytes(), out2.Bytes()) {
			t.Fatalf("non-idempotent novice seed report:\nfirst=%s\nsecond=%s", out1.String(), out2.String())
		}
		if rep1.Counts.Tenants != 1 || rep1.URLs.InternalRPC != "" {
			t.Fatalf("unexpected novice single-tenant seed report: %+v", rep1)
		}
		// Single-tenant mode must attach every ACTIVE user to the default tenant (no orphan active accounts).
		adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 2)
		var orphanActive int
		if err := adminRO.RawPool().QueryRow(t.Context(), `
			SELECT count(*) FROM public.iam_users u
			WHERE u.status = 'ACTIVE'
			  AND NOT EXISTS (SELECT 1 FROM public.iam_tenant_members m WHERE m.user_id = u.id)`).Scan(&orphanActive); err != nil {
			t.Fatalf("query single-tenant orphan active users: %v", err)
		}
		if orphanActive != 0 {
			t.Fatalf("single-tenant mode left %d ACTIVE users outside default tenant", orphanActive)
		}

		verifyLiveNoviceSeededCredentials(t, testDB, cfgPath, rep1)
	})
}

func assertMinimalOSSSeedCounts(t *testing.T, spec seedlib.CoreSpec, rep seedReport) {
	t.Helper()
	c := rep.Counts
	namedUsers := spec.Actors.Owners + spec.Actors.Admins + spec.Actors.Members
	if namedUsers <= 0 || len(rep.Customers) != namedUsers {
		t.Fatalf("unexpected minimal named customers: got=%d want=%d", len(rep.Customers), namedUsers)
	}
	// Baseline minimal entities must be populated while keeping rich demo noise at zero.
	if c.Users != namedUsers || c.Tenants != 1 || c.Memberships < namedUsers ||
		c.OAuthIdentities != namedUsers || c.Sessions != namedUsers ||
		c.PATs <= 0 || c.TenantAPIKeys <= 0 || c.LocalPasswords != namedUsers {
		t.Fatalf("unexpected minimal baseline counts: %+v", c)
	}
	if c.Invitations != 0 || c.TOTPFactors != 0 || c.RecoveryCodes != 0 ||
		c.SecurityEvents != 0 || c.InboxItems != 0 || c.Preferences != 0 ||
		rep.PendingInvitation != nil || rep.MFAAccount != nil || rep.SuspendedEmail != "" {
		t.Fatalf("minimal profile must not seed rich demo fixtures: counts=%+v inv=%v mfa=%v suspended=%q",
			c, rep.PendingInvitation, rep.MFAAccount, rep.SuspendedEmail)
	}
}

func assertRichOSSSeedCounts(t *testing.T, rep seedReport) {
	t.Helper()
	c := rep.Counts
	namedUsers := rep.Spec.Actors.Owners + rep.Spec.Actors.Admins + rep.Spec.Actors.Members
	if namedUsers <= 0 || len(rep.Customers) != namedUsers {
		t.Fatalf("unexpected rich named customers: got=%d want=%d", len(rep.Customers), namedUsers)
	}
	if c.Users <= namedUsers || c.Tenants <= 1 || c.Memberships < c.Tenants ||
		c.OAuthIdentities != namedUsers || c.Sessions < namedUsers ||
		c.Invitations <= 0 || c.TenantAPIKeys <= 0 || c.PATs <= 0 ||
		c.LocalPasswords < namedUsers || c.TOTPFactors <= 0 ||
		rep.MFAAccount == nil || len(rep.MFAAccount.RecoveryCodes) == 0 || c.RecoveryCodes != len(rep.MFAAccount.RecoveryCodes) ||
		c.SecurityEvents <= 0 || c.SecurityEvents != rep.Spec.Volumes.SecurityEvents ||
		c.InboxItems <= 0 || c.InboxItems != rep.Spec.Volumes.InboxItems ||
		c.Preferences <= 0 {
		t.Fatalf("unexpected rich seed counts: %+v (spec=%+v)", c, rep.Spec)
	}
}

func verifyRichDiversityInDB(t *testing.T, testDB *dbtest.TestDatabase, rep seedReport) {
	t.Helper()
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 4)
	ctx := t.Context()

	// Verify user status diversity (all named customers ACTIVE, plus SUSPENDED and DELETED_TOMBSTONE).
	var activeUsers, suspUsers, tombUsers int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'ACTIVE'),
			count(*) FILTER (WHERE status = 'SUSPENDED'),
			count(*) FILTER (WHERE status = 'DELETED_TOMBSTONE')
		FROM public.iam_users`,
	).Scan(&activeUsers, &suspUsers, &tombUsers); err != nil {
		t.Fatalf("query iam_users statuses: %v", err)
	}
	if activeUsers < len(rep.Customers) || suspUsers <= 0 || tombUsers <= 0 || activeUsers+suspUsers+tombUsers != rep.Counts.Users {
		t.Fatalf("insufficient user status diversity: active=%d suspended=%d tombstone=%d total=%d", activeUsers, suspUsers, tombUsers, rep.Counts.Users)
	}

	// Verify JIT customer is NOT seeded in Postgres.
	var jitCount int
	if err := adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, seedlib.JITCustomerEmail).Scan(&jitCount); err != nil {
		t.Fatalf("query jit customer: %v", err)
	}
	if jitCount != 0 {
		t.Fatalf("expected JIT customer %s to remain unseeded in DB, found %d", seedlib.JITCustomerEmail, jitCount)
	}

	// Verify tenant lifecycle diversity across anchor + extra tenants (ACTIVE, SUSPENDED, PENDING_DELETION, DELETED).
	var activeTenants, suspTenants, deletingTenants, deletedTenants int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'ACTIVE' AND suspended_at IS NULL),
			count(*) FILTER (WHERE status = 'ACTIVE' AND suspended_at IS NOT NULL),
			count(*) FILTER (WHERE status = 'PENDING_DELETION'),
			count(*) FILTER (WHERE status = 'DELETED')
		FROM public.iam_tenants`,
	).Scan(&activeTenants, &suspTenants, &deletingTenants, &deletedTenants); err != nil {
		t.Fatalf("query iam_tenants statuses: %v", err)
	}
	if activeTenants <= 0 || suspTenants <= 0 || deletingTenants <= 0 || deletedTenants <= 0 || activeTenants+suspTenants+deletingTenants+deletedTenants != rep.Counts.Tenants {
		t.Fatalf("insufficient tenant status diversity: active=%d suspended=%d pending_deletion=%d deleted=%d total=%d",
			activeTenants, suspTenants, deletingTenants, deletedTenants, rep.Counts.Tenants)
	}

	verifyOSSSeedInvariantsInDB(t, testDB)

	// Verify extra tenants are NOT hollow: multiple tenants have >= 2 members and multiple tenants have API keys.
	var multiMemberTenants, keyTenants int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT count(*) FROM (SELECT tenant_id FROM public.iam_tenant_members GROUP BY tenant_id HAVING count(*) >= 2) s`,
	).Scan(&multiMemberTenants); err != nil {
		t.Fatalf("query multi-member tenants: %v", err)
	}
	if err := adminRO.RawPool().QueryRow(ctx, `SELECT count(DISTINCT tenant_id) FROM public.iam_tenant_api_keys`).Scan(&keyTenants); err != nil {
		t.Fatalf("query tenant api key spread: %v", err)
	}
	if multiMemberTenants <= 1 || keyTenants <= 1 {
		t.Fatalf("expected non-hollow extra tenants: multiMemberTenants=%d keyTenants=%d", multiMemberTenants, keyTenants)
	}

	// Verify security events span both LAST_1H and LAST_30D, multiple users, and multiple outcomes.
	var recentEvents, histEvents, distinctActors, distinctOutcomes int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE occurred_at >= now() - interval '1 hour'),
			count(*) FILTER (WHERE occurred_at < now() - interval '1 hour' AND occurred_at >= now() - interval '30 days'),
			count(DISTINCT actor_id) FILTER (WHERE actor_id IS NOT NULL),
			count(DISTINCT outcome)
		FROM public.iam_auth_security_events`,
	).Scan(&recentEvents, &histEvents, &distinctActors, &distinctOutcomes); err != nil {
		t.Fatalf("query security events spread: %v", err)
	}
	if recentEvents <= 0 || histEvents <= 0 || distinctActors <= 1 || distinctOutcomes <= 1 {
		t.Fatalf("insufficient security event diversity: recent1h=%d hist30d=%d actors=%d outcomes=%d", recentEvents, histEvents, distinctActors, distinctOutcomes)
	}

	// Verify inbox items are distributed across multiple recipients and cover read & unread states.
	var inboxRecipients, unreadItems, readItems int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT
			count(DISTINCT recipient_user_id),
			count(*) FILTER (WHERE read_at IS NULL),
			count(*) FILTER (WHERE read_at IS NOT NULL)
		FROM public.notif_inbox_items`,
	).Scan(&inboxRecipients, &unreadItems, &readItems); err != nil {
		t.Fatalf("query inbox diversity: %v", err)
	}
	if inboxRecipients <= 1 || unreadItems <= 0 || readItems <= 0 {
		t.Fatalf("insufficient inbox diversity: recipients=%d unread=%d read=%d", inboxRecipients, unreadItems, readItems)
	}

	// Verify OIDC identities match DexLocalSubject for every named customer.
	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 4)
	for _, c := range rep.Customers {
		var linkedUserID string
		if err := appPool.RawPool().QueryRow(ctx,
			`SELECT user_id::text FROM public.iam_oauth_identities WHERE provider = 'oidc' AND provider_subject = $1`,
			seedlib.DexLocalSubject(c.OIDCUserID),
		).Scan(&linkedUserID); err != nil {
			t.Fatalf("missing OIDC link for %s (sub=%s): %v", c.Email, c.OIDCSubject, err)
		}
		if linkedUserID != c.UserID.String() {
			t.Fatalf("OIDC link for %s pointed to %s, want %s", c.Email, linkedUserID, c.UserID)
		}
	}
}

func verifyLiveSeededCredentials(t *testing.T, testDB *dbtest.TestDatabase, rep seedReport) {
	t.Helper()

	cfg := buildTestAllInOneConfig(t, testDB)
	apiCfg := cfg.ToAPIConfig()

	pools := testDB.OpenRolePools(t)
	enqueuer, err := jobs.NewEnqueuer(pools.App)
	if err != nil {
		t.Fatalf("jobs.NewEnqueuer: %v", err)
	}

	asm, err := bootstrap.Assemble(apiCfg, bootstrap.InfraDeps{
		Pool:          pools.App,
		WorkerPool:    pools.Worker,
		SystemReader:  pools.Worker,
		Enqueuer:      enqueuer,
		Env:           apiCfg.Env,
		I18N:          &apiCfg.I18N,
		IAM:           &apiCfg.IAM,
		Notifications: &apiCfg.Notifications,
	})
	if err != nil {
		t.Fatalf("bootstrap.Assemble: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	servers := bootstrap.NewHTTPServers(apiCfg, asm, nil)
	pubSrv := httptest.NewTestServer(t, servers.Public.Handler)
	pubSrv.Start()

	pubCli := rpckit.NewClient(pubSrv.Client(), pubSrv.URL)
	withHeaders := func(pairs ...string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		for i := 0; i+1 < len(pairs); i += 2 {
			info.RequestHeader().Set(pairs[i], pairs[i+1])
		}
		return ctx
	}

	acctClient := iamv1connect.NewAccountServiceClient(pubCli)
	// Verify every seeded named customer (#1..N owners, admins, members) authenticates via their session cookie.
	for _, cust := range rep.Customers {
		cookie := iampub.LocalSessionCookieName + "=" + cust.SessionToken
		meResp, meErr := acctClient.GetMe(withHeaders("Cookie", cookie), &iamv1.GetMeRequest{})
		if meErr != nil {
			t.Fatalf("Customer Session Cookie GetMe failed for %s: %v", cust.Email, meErr)
		}
		if meResp.GetUser().GetEmail() != cust.Email {
			t.Fatalf("GetMe email = %q, want %q", meResp.GetUser().GetEmail(), cust.Email)
		}
	}

	notifClient := notificationsv1connect.NewNotificationServiceClient(pubCli)
	inboxResp, err := notifClient.ListInboxItems(withHeaders("Cookie", rep.Credentials.CustomerSessionCookie), &notifv1.ListInboxItemsRequest{PageSize: 10})
	if err != nil {
		t.Fatalf("Customer Session Cookie ListInboxItems failed: %v", err)
	}
	if len(inboxResp.GetItems()) != 10 || inboxResp.GetNextPageToken() == "" {
		t.Fatalf("expected paginated seeded inbox items for founder, got count=%d next=%q", len(inboxResp.GetItems()), inboxResp.GetNextPageToken())
	}

	// Verify read-time localized template re-rendering produces Japanese copy for templated security alerts.
	jaInbox, err := notifClient.ListInboxItems(withHeaders(
		"Cookie", rep.Credentials.CustomerSessionCookie,
		"Accept-Language", "ja-JP",
	), &notifv1.ListInboxItemsRequest{PageSize: 20})
	if err != nil {
		t.Fatalf("Customer Session Cookie ListInboxItems(ja-JP) failed: %v", err)
	}
	foundLocalized := false
	for _, it := range jaInbox.GetItems() {
		if it.GetCategory() == "SECURITY" && it.GetLocale() == "ja-JP" && !strings.Contains(it.GetTitle(), "Security alert") {
			foundLocalized = true
			break
		}
	}
	if !foundLocalized {
		t.Fatalf("expected templated security alert inbox item to re-render in ja-JP, got %+v", jaInbox.GetItems())
	}

	prefResp, err := notifClient.GetPreferences(withHeaders("Cookie", rep.Credentials.CustomerSessionCookie), &notifv1.GetPreferencesRequest{})
	if err != nil {
		t.Fatalf("Customer Session Cookie GetPreferences failed: %v", err)
	}
	if len(prefResp.GetPreferences()) == 0 {
		t.Fatal("expected non-empty 4NF notification preferences")
	}

	tenantClient := iamv1connect.NewTenantServiceClient(pubCli)
	patResp, err := tenantClient.GetCurrentTenant(withHeaders(
		"Authorization", "Bearer "+rep.Credentials.PersonalAccessToken,
		httpkit.DefaultTenantHeader, rep.DevTenantID,
	), &iamv1.GetCurrentTenantRequest{})
	if err != nil {
		t.Fatalf("PAT GetCurrentTenant failed: %v", err)
	}
	if patResp.GetTenant().GetSlug() != devTenantSlug {
		t.Fatalf("PAT GetCurrentTenant slug = %q, want %q", patResp.GetTenant().GetSlug(), devTenantSlug)
	}

	tkResp, err := tenantClient.GetCurrentTenant(withHeaders("Authorization", "Bearer "+rep.Credentials.TenantAPIKey), &iamv1.GetCurrentTenantRequest{})
	if err != nil {
		t.Fatalf("Tenant API Key GetCurrentTenant failed: %v", err)
	}
	if tkResp.GetTenant().GetSlug() != devTenantSlug {
		t.Fatalf("Tenant API Key GetCurrentTenant slug = %q, want %q", tkResp.GetTenant().GetSlug(), devTenantSlug)
	}

	verifyLiveLocalPasswordAndMFA(t, pubCli, rep)

	badReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, pubSrv.URL+iamv1connect.TenantServiceGetCurrentTenantProcedure, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer dev:"+rep.FounderUserUUID.String()+":"+rep.DevTenantUUID.String()+":OWNER")
	badResp, err := pubSrv.Client().Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode == http.StatusOK {
		t.Fatal("expected synthetic Bearer dev: token to be rejected, got HTTP 200")
	}
}

func verifyLiveNoviceSeededCredentials(t *testing.T, testDB *dbtest.TestDatabase, cfgPath string, rep seedReport) {
	t.Helper()

	cfg, err := config.Load(bootstrap.DefaultAllInOneConfig(), []string{cfgPath}, "")
	if err != nil {
		t.Fatalf("load novice test yaml: %v", err)
	}
	apiCfg := cfg.ToAPIConfig()
	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 8)

	var stateCount int
	if scanErr := appPool.RawPool().QueryRow(t.Context(), `SELECT count(*) FROM public.iam_instance_state WHERE default_tenant_id = $1`, rep.DevTenantUUID).Scan(&stateCount); scanErr != nil {
		t.Fatalf("query iam_instance_state: %v", scanErr)
	}
	if stateCount != 1 {
		t.Fatalf("iam_instance_state count = %d, want 1", stateCount)
	}

	enqueuer, err := jobs.NewEnqueuer(appPool)
	if err != nil {
		t.Fatalf("jobs.NewEnqueuer(novice): %v", err)
	}

	asm, err := bootstrap.Assemble(apiCfg, bootstrap.InfraDeps{
		Pool:          appPool,
		Enqueuer:      enqueuer,
		Env:           apiCfg.Env,
		I18N:          &apiCfg.I18N,
		IAM:           &apiCfg.IAM,
		Notifications: &apiCfg.Notifications,
	})
	if err != nil {
		t.Fatalf("bootstrap.Assemble(novice): %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	servers := bootstrap.NewHTTPServers(apiCfg, asm, nil)
	if servers.InternalRPC != nil {
		t.Fatalf("expected novice oss.yaml to disable internal server, got %v", servers.InternalRPC != nil)
	}
	pubSrv := httptest.NewTestServer(t, servers.Public.Handler)
	pubSrv.Start()

	pubCli := rpckit.NewClient(pubSrv.Client(), pubSrv.URL)

	tenantClient := iamv1connect.NewTenantServiceClient(pubCli)
	tenantCtx, tenantInfo := connect.NewClientContext(t.Context())
	tenantInfo.RequestHeader().Set("Cookie", rep.Credentials.CustomerSessionCookie)
	tenantResp, err := tenantClient.GetCurrentTenant(tenantCtx, &iamv1.GetCurrentTenantRequest{})
	if err != nil {
		t.Fatalf("novice implicit-tenant GetCurrentTenant failed: %v", err)
	}
	if tenantResp.GetTenant().GetId() != rep.DevTenantID || tenantResp.GetTenant().GetSlug() != devTenantSlug {
		t.Fatalf("novice GetCurrentTenant = %+v, want tenant %s (%s)", tenantResp.GetTenant(), rep.DevTenantID, devTenantSlug)
	}

	notifClient := notificationsv1connect.NewNotificationServiceClient(pubCli)
	inboxCtx, inboxInfo := connect.NewClientContext(t.Context())
	inboxInfo.RequestHeader().Set("Cookie", rep.Credentials.CustomerSessionCookie)
	inboxResp, err := notifClient.ListInboxItems(inboxCtx, &notifv1.ListInboxItemsRequest{PageSize: 10})
	if err != nil {
		t.Fatalf("novice ListInboxItems failed: %v", err)
	}
	if len(inboxResp.GetItems()) != 10 {
		t.Fatalf("novice ListInboxItems count = %d, want 10", len(inboxResp.GetItems()))
	}

	authClient := iamv1connect.NewAuthServiceClient(pubCli)
	loginResp, err := authClient.LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{
		Email:    founderEmail,
		Password: rep.Credentials.LocalPassword,
	})
	if err != nil {
		t.Fatalf("novice LoginWithPassword(founder) failed: %v", err)
	}
	if loginResp.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || loginResp.GetUser().GetEmail() != founderEmail {
		t.Fatalf("novice LoginWithPassword(founder) = %+v, want AUTHENTICATED", loginResp)
	}
}

func verifyLiveLocalPasswordAndMFA(t *testing.T, pubCli *connect.Client, rep seedReport) {
	t.Helper()

	authClient := iamv1connect.NewAuthServiceClient(pubCli)
	founderLogin, err := authClient.LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{
		Email:    founderEmail,
		Password: rep.Credentials.LocalPassword,
	})
	if err != nil {
		t.Fatalf("LoginWithPassword(founder) failed: %v", err)
	}
	if founderLogin.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || founderLogin.GetUser().GetEmail() != founderEmail {
		t.Fatalf("LoginWithPassword(founder) = %+v, want AUTHENTICATED", founderLogin)
	}

	mfaLogin1, err := authClient.LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{
		Email:    rep.MFAAccount.Email,
		Password: rep.Credentials.LocalPassword,
	})
	if err != nil {
		t.Fatalf("LoginWithPassword(admin-2) #1 failed: %v", err)
	}
	if mfaLogin1.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED || mfaLogin1.GetMfaTicket() == "" {
		t.Fatalf("LoginWithPassword(admin-2) = %+v, want MFA_REQUIRED with ticket", mfaLogin1)
	}
	totpCode, err := seedlib.GenerateTOTPCode(rep.MFAAccount.TOTPSecret, time.Now().UTC())
	if err != nil {
		t.Fatalf("GenerateTOTPCode: %v", err)
	}
	totpVerify, err := authClient.VerifyMFAChallenge(t.Context(), &iamv1.VerifyMFAChallengeRequest{
		MfaTicket: mfaLogin1.GetMfaTicket(),
		TotpCode:  totpCode,
	})
	if err != nil || totpVerify.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatalf("VerifyMFAChallenge(totp) = (%+v, %v), want AUTHENTICATED", totpVerify, err)
	}

	mfaLogin2, err := authClient.LoginWithPassword(t.Context(), &iamv1.LoginWithPasswordRequest{
		Email:    rep.MFAAccount.Email,
		Password: rep.Credentials.LocalPassword,
	})
	if err != nil || mfaLogin2.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_MFA_REQUIRED {
		t.Fatalf("LoginWithPassword(admin-2) #2 = (%+v, %v), want MFA_REQUIRED", mfaLogin2, err)
	}
	rcVerify, err := authClient.VerifyMFAChallenge(t.Context(), &iamv1.VerifyMFAChallengeRequest{
		MfaTicket:    mfaLogin2.GetMfaTicket(),
		RecoveryCode: rep.MFAAccount.RecoveryCodes[0],
	})
	if err != nil || rcVerify.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED || !rcVerify.GetUsedRecoveryCode() {
		t.Fatalf("VerifyMFAChallenge(recovery_code) = (%+v, %v), want AUTHENTICATED with used_recovery_code=true", rcVerify, err)
	}

	tenantClient := iamv1connect.NewTenantServiceClient(pubCli)
	invResp, err := tenantClient.InspectTenantInvitation(t.Context(), &iamv1.InspectTenantInvitationRequest{
		Token: rep.PendingInvitation.Token,
	})
	if err != nil {
		t.Fatalf("InspectTenantInvitation(pending) failed: %v", err)
	}
	if invResp.GetTenantSlug() != devTenantSlug || invResp.GetStatus() != "PENDING" || invResp.GetRole() != string(iampub.RoleMember) {
		t.Fatalf("InspectTenantInvitation(pending) = %+v, want memoh-dev PENDING MEMBER", invResp)
	}
}

func buildTestAllInOneConfig(t *testing.T, testDB *dbtest.TestDatabase) bootstrap.AllInOneConfig {
	t.Helper()
	ossYAML := filepath.Join("..", "..", "..", "deploy", "configs", "oss.yaml")
	cfg, err := config.Load(bootstrap.DefaultAllInOneConfig(), []string{ossYAML}, "")
	if err != nil {
		t.Fatalf("load oss.yaml: %v", err)
	}
	cfg.Env = "test"
	cfg.InternalRPC.Enabled = true
	cfg.InternalRPC.SharedSecret = config.NewSecret(bootstrap.DevInternalRPCSharedSecret)
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
	cfg.IAM.Admission.OpenSignup = true
	cfg.DB = testDB.PoolConfig(dbtest.RoleAppTenant, 8)
	cfg.WorkerDB = testDB.PoolConfig(dbtest.RoleWorker, 4)
	cfg.Migrator.DSN = config.NewSecret(testDB.Migrator)
	return cfg
}

func writeTestNoviceOSSYAML(t *testing.T, testDB *dbtest.TestDatabase) string {
	t.Helper()
	ossYAML := filepath.Join("..", "..", "..", "deploy", "configs", "oss.yaml")
	raw, err := os.ReadFile(ossYAML)
	if err != nil {
		t.Fatalf("read oss.yaml: %v", err)
	}
	replacer := strings.NewReplacer(
		"postgres://role_app_tenant:app_tenant_dev@127.0.0.1:15432/memoh?sslmode=disable", testDB.App,
		"postgres://role_worker:worker_dev@127.0.0.1:15432/memoh?sslmode=disable", testDB.Worker,
		"postgres://role_migrator:migrator_dev@127.0.0.1:15432/memoh?sslmode=disable", testDB.Migrator,
	)
	return writeTempYAML(t, "oss-novice.yaml", replacer.Replace(string(raw)))
}

func writeTestDevYAML(t *testing.T, testDB *dbtest.TestDatabase) string {
	t.Helper()
	yamlBody := `env: local
security:
  secret_key: "dev-only-memoh-master-secret-key-32bytes!"
  transport_mode: private_network
edge:
  trusted_origins:
    - "http://localhost:3000"
    - "http://127.0.0.1:3000"
  allow_local_plain_http: true
internal_rpc:
  enabled: true
  shared_secret: "` + bootstrap.DevInternalRPCSharedSecret + `"
db:
  dsn: "` + testDB.App + `"
worker_db:
  dsn: "` + testDB.Worker + `"
migrator:
  dsn: "` + testDB.Migrator + `"
iam:
  public_base_url: "http://localhost:18080"
  frontend_base_url: "http://localhost:3000"
  tenancy:
    mode: multi_tenant
  admission:
    open_signup: true
`
	return writeTempYAML(t, "oss-test.yaml", yamlBody)
}

func verifyOSSSeedInvariantsInDB(t *testing.T, testDB *dbtest.TestDatabase) {
	t.Helper()
	ctx := t.Context()
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 2).RawPool()
	// Credential metadata tables without role_admin_ro grants (and without FORCE RLS) are checked via migrator.
	migRO := testDB.OpenRolePool(t, dbtest.RoleMigrator, 2).RawPool()

	type invCheck struct {
		name  string
		pool  *pgxpool.Pool
		query string
	}
	checks := []invCheck{
		{
			"sole_owner_per_tenant", adminRO,
			`SELECT count(*) FROM (
				SELECT tenant_id FROM public.iam_tenant_members WHERE role = 'OWNER' GROUP BY tenant_id HAVING count(*) <> 1
			) s`,
		},
		{
			"no_active_api_keys_on_suspended_or_deleted_tenants", adminRO,
			`SELECT count(*) FROM public.iam_tenant_api_keys k
			 JOIN public.iam_tenants t ON t.id = k.tenant_id
			 WHERE (t.suspended_at IS NOT NULL OR t.status = 'DELETED') AND k.revoked_at IS NULL`,
		},
		{
			"suspended_and_tombstoned_users_have_revocation_watermark_and_gdpr_redaction", adminRO,
			`SELECT count(*) FROM public.iam_users
			 WHERE (status IN ('SUSPENDED', 'DELETED_TOMBSTONE') AND credentials_revoked_at IS NULL)
			    OR (status = 'DELETED_TOMBSTONE' AND (email NOT LIKE 'deleted+%@tombstone.invalid' OR display_name <> 'Deleted User'))`,
		},
		{
			"tenant_scoped_pats_never_hold_account_inbox_scopes", migRO,
			`SELECT count(*) FROM public.iam_personal_access_tokens
			 WHERE scoped_tenant_id IS NOT NULL
			   AND (scopes && ARRAY['notifications:inbox:read', 'notifications:inbox:write'])`,
		},
		{
			"pat_ttl_within_365_days_and_after_user_creation", migRO,
			`SELECT count(*) FROM public.iam_personal_access_tokens p
			 JOIN public.iam_users u ON u.id = p.user_id
			 WHERE p.created_at < u.created_at
			    OR p.expires_at - p.created_at > interval '365 days'
			    OR (p.revoked_at IS NOT NULL AND p.revoked_at <= p.created_at)`,
		},
		{
			"sessions_aal2_requires_totp_and_step_up_and_masked_ip", migRO,
			`SELECT count(*) FROM public.iam_sessions s
			 JOIN public.iam_users u ON u.id = s.user_id
			 WHERE s.ip_masked <> '127.0.0.0/24'
			    OR s.created_at < u.created_at
			    OR s.last_seen_at < s.created_at
			    OR (s.revoked_at IS NOT NULL AND s.revoked_at < s.created_at)
			    OR (s.aal = 'AAL2' AND (s.step_up_verified_at IS NULL OR NOT EXISTS (SELECT 1 FROM public.iam_totp_factors f WHERE f.user_id = s.user_id AND f.verified_at IS NOT NULL)))`,
		},
		{
			"invitations_valid_lifecycle_and_timestamps", adminRO,
			`SELECT count(*) FROM public.iam_tenant_invitations i
			 JOIN public.iam_tenants t ON t.id = i.tenant_id
			 WHERE i.created_at < t.created_at
			    OR i.expires_at <= i.created_at
			    OR i.updated_at < i.created_at
			    OR (i.status = 'ACCEPTED' AND (i.accepted_by_user_id IS NULL OR i.accepted_at IS NULL))
			    OR (t.status = 'DELETED' AND i.status = 'PENDING')`,
		},
		{
			"members_joined_after_tenant_and_user_created", adminRO,
			`SELECT count(*) FROM public.iam_tenant_members m
			 JOIN public.iam_tenants t ON t.id = m.tenant_id
			 JOIN public.iam_users u ON u.id = m.user_id
			 WHERE m.joined_at < t.created_at OR m.joined_at < u.created_at`,
		},
		{
			"security_events_clean_ip_metadata_and_timing", adminRO,
			`SELECT count(*) FROM public.iam_auth_security_events e
			 LEFT JOIN public.iam_users u ON u.id = e.actor_id
			 WHERE e.ip_masked <> '127.0.0.0/24'
			    OR e.context_tenant_id IS NOT NULL
			    OR e.metadata <> '{}'::jsonb
			    OR (u.id IS NOT NULL AND e.occurred_at < u.created_at)`,
		},
		{
			"inbox_valid_action_paths_and_timing", adminRO,
			`SELECT count(*) FROM public.notif_inbox_items i
			 JOIN public.iam_users u ON u.id = i.recipient_user_id
			 WHERE i.created_at < u.created_at
			    OR (i.read_at IS NOT NULL AND (i.read_at <= i.created_at OR i.read_at > now() + interval '1 second'))
			    OR i.action_path IN ('/settings/security', '/settings/tokens', '/status', '/tenants/memoh-dev', '/tenants/memoh-dev/members')`,
		},
		{
			"has_expired_and_valid_rotated_pats", migRO,
			`SELECT CASE WHEN
				(SELECT count(*) FROM public.iam_personal_access_tokens WHERE revoked_at IS NULL AND expires_at < now()) > 0
				AND (SELECT count(*) FROM public.iam_personal_access_tokens s
					 JOIN public.iam_personal_access_tokens p ON p.id = s.rotated_from_id
					 WHERE p.grace_ends_at IS NOT NULL AND p.rotated_from_id IS NULL
					   AND s.grace_ends_at IS NULL AND s.created_at > p.created_at) > 0
				AND (SELECT count(*) FROM public.iam_personal_access_tokens WHERE rotated_from_id IS NOT NULL AND grace_ends_at IS NOT NULL) = 0
			 THEN 0 ELSE 1 END`,
		},
		{
			"has_expired_and_valid_rotated_tenant_keys_and_templated_inbox", adminRO,
			`SELECT CASE WHEN
				(SELECT count(*) FROM public.iam_tenant_api_keys WHERE revoked_at IS NULL AND expires_at < now()) > 0
				AND (SELECT count(*) FROM public.iam_tenant_api_keys s
					 JOIN public.iam_tenant_api_keys p ON p.id = s.rotated_from_id
					 WHERE p.grace_ends_at IS NOT NULL AND p.rotated_from_id IS NULL
					   AND s.grace_ends_at IS NULL AND s.created_at > p.created_at) > 0
				AND (SELECT count(*) FROM public.iam_tenant_api_keys WHERE rotated_from_id IS NOT NULL AND grace_ends_at IS NOT NULL) = 0
				AND (SELECT count(*) FROM public.notif_inbox_items WHERE template_id = 'inbox.security_alert.v1') > 0
			 THEN 0 ELSE 1 END`,
		},
	}

	for _, chk := range checks {
		var violations int
		if err := chk.pool.QueryRow(ctx, chk.query).Scan(&violations); err != nil {
			t.Fatalf("invariant check %s query failed: %v", chk.name, err)
		}
		if violations != 0 {
			t.Errorf("OSS seed invariant %s violated: count=%d", chk.name, violations)
		}
	}
}

func writeTempYAML(t *testing.T, name, content string) string {
	t.Helper()
	tmpDir := t.TempDir()
	root, err := os.OpenRoot(tmpDir)
	if err != nil {
		t.Fatalf("open temp root: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := root.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatalf("write test yaml: %v", err)
	}
	return filepath.Join(tmpDir, name)
}

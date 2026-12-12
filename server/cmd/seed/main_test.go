package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	notifv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/cmd/seed/seedlib"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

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
			"-teams=4",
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
		if _, err := parseCLIFlags(fs2, []string{"-teams=3", "-extra-teams=6"}); err == nil {
			t.Fatal("expected conflicting -teams/-extra-teams to fail")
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

	cluster := dbtest.StartCluster(t, dbtest.ClusterSpec{
		Migrate: bootstrap.RunMigrations,
	})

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
		b1, _ := json.Marshal(first)
		b2, _ := json.Marshal(second)
		if !bytes.Equal(b1, b2) {
			t.Fatalf("non-idempotent minimal seed:\nfirst=%s\nsecond=%s", b1, b2)
		}
		if first.Counts.Users != 2 || first.Counts.Teams != 1 || first.Counts.OAuthIdentities != 2 ||
			first.Counts.Sessions != 2 || first.Counts.PATs != 2 || first.Counts.TeamAPIKeys != 1 ||
			first.Counts.LocalPasswords != 2 || first.Counts.TOTPFactors != 0 || first.Counts.RecoveryCodes != 0 ||
			first.Counts.SecurityEvents != 0 || first.Counts.InboxItems != 0 {
			t.Fatalf("unexpected minimal counts: %+v", first.Counts)
		}
		if first.Credentials.LocalPassword != seedlib.DefaultLocalPassword || first.URLs.WebPortal == "" {
			t.Fatalf("expected minimal OSS seed to expose local password and web portal URL: creds=%+v urls=%+v", first.Credentials, first.URLs)
		}
		if len(first.Customers) != 2 || first.Customers[0].Email != founderEmail || first.Customers[1].Email != "founder-2@dev.memoh.ai" {
			t.Fatalf("unexpected minimal customers: %+v", first.Customers)
		}
		if !iampub.IsSessionTokenShape(first.Credentials.CustomerSessionToken) ||
			first.Credentials.PersonalAccessToken == "" ||
			first.Credentials.TeamAPIKey == "" {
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
		c1, _ := json.Marshal(rep1Cmp)
		c2, _ := json.Marshal(rep2)
		if !bytes.Equal(c1, c2) {
			t.Fatalf("non-idempotent rich seed report:\nfirst=%s\nsecond=%s", c1, c2)
		}

		// Rich defaults: 6 named + 1 suspended anchor + 22 extra = 29 users; 4 anchors + 20 extra = 24 teams.
		if rep1.Counts.Users != 29 || rep1.Counts.Teams != 24 || rep1.Counts.OAuthIdentities != 6 ||
			rep1.Counts.Invitations < 10 || rep1.Counts.TeamAPIKeys < 25 || rep1.Counts.PATs < 15 ||
			rep1.Counts.LocalPasswords != 7 || rep1.Counts.TOTPFactors != 1 || rep1.Counts.RecoveryCodes != 10 ||
			rep1.Counts.SecurityEvents != seedlib.SecurityEventSeedCount ||
			rep1.Counts.InboxItems != seedlib.DefaultRichInboxItems || rep1.Counts.Preferences < 15 {
			t.Fatalf("unexpected rich seed counts: %+v", rep1.Counts)
		}
		if rep1.Credentials.LocalPassword != seedlib.DefaultLocalPassword ||
			rep1.SuspendedEmail != seedlib.SuspendedEmail ||
			rep1.URLs.WebPortal == "" ||
			rep1.PendingInvitation == nil || rep1.PendingInvitation.Token == "" || !strings.Contains(rep1.PendingInvitation.URL, "/teams/invites/") ||
			rep1.MFAAccount == nil || rep1.MFAAccount.Email != "admin-2@dev.memoh.ai" || rep1.MFAAccount.TOTPSecret == "" || len(rep1.MFAAccount.RecoveryCodes) != 10 {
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
			"OWNER (x2):",
			"founder@dev.memoh.ai, founder-2@dev.memoh.ai",
			"ADMIN (x2):",
			"admin@dev.memoh.ai, admin-2@dev.memoh.ai",
			"MEMBER (x2):",
			"member@dev.memoh.ai, member-2@dev.memoh.ai",
			"SUSPENDED:",
			seedlib.SuspendedEmail,
			"MFA (TOTP):",
			"admin-2@dev.memoh.ai",
			seedlib.JITCustomerEmail,
			"Local Password (default): founder@dev.memoh.ai / " + seedlib.DefaultLocalPassword,
			"TOTP MFA / Step-Up:",
			rep1.MFAAccount.TOTPSecret,
			"Team Invite Link:",
			rep1.PendingInvitation.URL,
			rep1.Credentials.CustomerSessionCookie,
			rep1.Credentials.PersonalAccessToken,
			rep1.Credentials.TeamAPIKey,
		} {
			if !strings.Contains(cheat, want) {
				t.Errorf("cheat sheet missing %q\ncheat:\n%s", want, cheat)
			}
		}

		verifyLiveSeededCredentials(t, testDB, rep1)
	})

	t.Run("custom_spec_and_scale_pg18", func(t *testing.T) {
		t.Parallel()
		testDB := cluster.NewDatabase(t)
		cfgPath := writeTestDevYAML(t, testDB)
		specPath := writeTempYAML(t, "custom-seed.yaml", `
profile: minimal
seed: custom-seed-99
at: "2026-12-08T12:00:00Z"
scale: 2
actors:
  owners: 3
  admins: 2
  members: 1
  extra_users: 6
  extra_teams: 5
  include_suspended_user: true
volumes:
  security_events: 10
  inbox_items: 12
`)

		var out bytes.Buffer
		if err := runWithOptions(t.Context(), seedOptions{
			cfgPath:  cfgPath,
			profile:  profileMinimal,
			specPath: specPath,
			jsonOut:  true,
			stdout:   &out,
			stderr:   &bytes.Buffer{},
		}); err != nil {
			t.Fatalf("custom spec runWithOptions: %v", err)
		}
		var rep seedReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal custom spec JSON: %v", err)
		}
		// 6 named + 1 suspended + (6*2=12) extra = 19 users; 1 anchor + (5*2=10) extra = 11 teams.
		if rep.Counts.Users != 19 || rep.Counts.Teams != 11 || rep.Counts.SecurityEvents != 20 || rep.Counts.InboxItems != 24 {
			t.Fatalf("unexpected scaled custom counts: %+v", rep.Counts)
		}
		if rep.FounderUserUUID == seedlib.FounderUserID {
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
		if rep1.Counts.Teams != 1 || rep1.URLs.InternalRPC != "" {
			t.Fatalf("unexpected novice single-tenant seed report: %+v", rep1)
		}

		verifyLiveNoviceSeededCredentials(t, testDB, cfgPath, rep1)
	})
}

func verifyRichDiversityInDB(t *testing.T, testDB *dbtest.TestDatabase, rep seedReport) {
	t.Helper()
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 4)
	ctx := t.Context()

	// Verify user status diversity (multiple ACTIVE, multiple SUSPENDED, at least 1 DELETED_TOMBSTONE).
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
	if activeUsers < 20 || suspUsers < 3 || tombUsers < 1 {
		t.Fatalf("insufficient user status diversity: active=%d suspended=%d tombstone=%d", activeUsers, suspUsers, tombUsers)
	}

	// Verify JIT customer is NOT seeded in Postgres.
	var jitCount int
	if err := adminRO.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.iam_users WHERE email_normalized = $1`, seedlib.JITCustomerEmail).Scan(&jitCount); err != nil {
		t.Fatalf("query jit customer: %v", err)
	}
	if jitCount != 0 {
		t.Fatalf("expected JIT customer %s to remain unseeded in DB, found %d", seedlib.JITCustomerEmail, jitCount)
	}

	// Verify team lifecycle diversity across anchor + extra teams.
	var activeTeams, suspTeams, deletingTeams int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE status = 'ACTIVE' AND suspended_at IS NULL),
			count(*) FILTER (WHERE status = 'ACTIVE' AND suspended_at IS NOT NULL),
			count(*) FILTER (WHERE status = 'PENDING_DELETION')
		FROM public.iam_teams`,
	).Scan(&activeTeams, &suspTeams, &deletingTeams); err != nil {
		t.Fatalf("query iam_teams statuses: %v", err)
	}
	if activeTeams < 14 || suspTeams < 4 || deletingTeams < 3 {
		t.Fatalf("insufficient team status diversity: active=%d suspended=%d pending_deletion=%d", activeTeams, suspTeams, deletingTeams)
	}

	// Verify extra teams are NOT hollow: multiple teams have >= 2 members and multiple teams have API keys.
	var multiMemberTeams, keyTeams int
	if err := adminRO.RawPool().QueryRow(ctx, `
		SELECT count(*) FROM (SELECT team_id FROM public.iam_team_members GROUP BY team_id HAVING count(*) >= 2) s`,
	).Scan(&multiMemberTeams); err != nil {
		t.Fatalf("query multi-member teams: %v", err)
	}
	if err := adminRO.RawPool().QueryRow(ctx, `SELECT count(DISTINCT team_id) FROM public.iam_team_api_keys`).Scan(&keyTeams); err != nil {
		t.Fatalf("query team api key spread: %v", err)
	}
	if multiMemberTeams < 15 || keyTeams < 15 {
		t.Fatalf("expected non-hollow extra teams: multiMemberTeams=%d keyTeams=%d", multiMemberTeams, keyTeams)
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
	if recentEvents < 5 || histEvents < 15 || distinctActors < 5 || distinctOutcomes < 3 {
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
	if inboxRecipients < 6 || unreadItems < 10 || readItems < 5 {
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

	asm, err := bootstrap.Assemble(apiCfg, bootstrap.InfraDeps{
		Pool:          pools.App,
		WorkerPool:    pools.Worker,
		SystemReader:  pools.Worker,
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

	prefResp, err := notifClient.GetPreferences(withHeaders("Cookie", rep.Credentials.CustomerSessionCookie), &notifv1.GetPreferencesRequest{})
	if err != nil {
		t.Fatalf("Customer Session Cookie GetPreferences failed: %v", err)
	}
	if len(prefResp.GetPreferences()) == 0 {
		t.Fatal("expected non-empty 4NF notification preferences")
	}

	teamClient := iamv1connect.NewTeamServiceClient(pubCli)
	patResp, err := teamClient.GetCurrentTeam(withHeaders(
		"Authorization", "Bearer "+rep.Credentials.PersonalAccessToken,
		httpkit.DefaultTeamHeader, rep.DevTeamID,
	), &iamv1.GetCurrentTeamRequest{})
	if err != nil {
		t.Fatalf("PAT GetCurrentTeam failed: %v", err)
	}
	if patResp.GetTeam().GetSlug() != devTeamSlug {
		t.Fatalf("PAT GetCurrentTeam slug = %q, want %q", patResp.GetTeam().GetSlug(), devTeamSlug)
	}

	tkResp, err := teamClient.GetCurrentTeam(withHeaders("Authorization", "Bearer "+rep.Credentials.TeamAPIKey), &iamv1.GetCurrentTeamRequest{})
	if err != nil {
		t.Fatalf("Team API Key GetCurrentTeam failed: %v", err)
	}
	if tkResp.GetTeam().GetSlug() != devTeamSlug {
		t.Fatalf("Team API Key GetCurrentTeam slug = %q, want %q", tkResp.GetTeam().GetSlug(), devTeamSlug)
	}

	verifyLiveLocalPasswordAndMFA(t, pubCli, rep)

	badReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, pubSrv.URL+iamv1connect.TeamServiceGetCurrentTeamProcedure, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer dev:"+rep.FounderUserUUID.String()+":"+rep.DevTeamUUID.String()+":OWNER")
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
	if scanErr := appPool.RawPool().QueryRow(t.Context(), `SELECT count(*) FROM public.iam_instance_state WHERE default_team_id = $1`, rep.DevTeamUUID).Scan(&stateCount); scanErr != nil {
		t.Fatalf("query iam_instance_state: %v", scanErr)
	}
	if stateCount != 1 {
		t.Fatalf("iam_instance_state count = %d, want 1", stateCount)
	}

	asm, err := bootstrap.Assemble(apiCfg, bootstrap.InfraDeps{
		Pool:          appPool,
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

	teamClient := iamv1connect.NewTeamServiceClient(pubCli)
	teamCtx, teamInfo := connect.NewClientContext(t.Context())
	teamInfo.RequestHeader().Set("Cookie", rep.Credentials.CustomerSessionCookie)
	teamResp, err := teamClient.GetCurrentTeam(teamCtx, &iamv1.GetCurrentTeamRequest{})
	if err != nil {
		t.Fatalf("novice implicit-team GetCurrentTeam failed: %v", err)
	}
	if teamResp.GetTeam().GetId() != rep.DevTeamID || teamResp.GetTeam().GetSlug() != devTeamSlug {
		t.Fatalf("novice GetCurrentTeam = %+v, want team %s (%s)", teamResp.GetTeam(), rep.DevTeamID, devTeamSlug)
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
	if err != nil || rcVerify.GetOutcome() != iamv1.AuthOutcome_AUTH_OUTCOME_AUTHENTICATED {
		t.Fatalf("VerifyMFAChallenge(recovery_code) = (%+v, %v), want AUTHENTICATED", rcVerify, err)
	}

	teamClient := iamv1connect.NewTeamServiceClient(pubCli)
	invResp, err := teamClient.InspectTeamInvitation(t.Context(), &iamv1.InspectTeamInvitationRequest{
		Token: rep.PendingInvitation.Token,
	})
	if err != nil {
		t.Fatalf("InspectTeamInvitation(pending) failed: %v", err)
	}
	if invResp.GetTeamSlug() != devTeamSlug || invResp.GetStatus() != "PENDING" || invResp.GetRole() != string(iampub.RoleMember) {
		t.Fatalf("InspectTeamInvitation(pending) = %+v, want memoh-dev PENDING MEMBER", invResp)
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

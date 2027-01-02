package benchlib

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	// DefaultInvalidTokenPoolSize is the fixed count of unknown structured tokens used to exercise Redis negative caching.
	DefaultInvalidTokenPoolSize = 16
	// DefaultS1MinActiveCredentials ensures S1 exercises active credential sets above 4096 when running full-scale tenant counts.
	DefaultS1MinActiveCredentials = 4200
	fullScaleTenantThreshold      = 200
	publicSchema                  = "public"
	credEnvLive                   = "live"
	colCreatedAt                  = "created_at"
	colTenantID                   = "tenant_id"
	colExpiresAt                  = "expires_at"
	colStatus                     = "status"
	colUserID                     = "user_id"
	colTokenSHA256                = "token_sha256"
)

// SeededTenant holds the identifiers and active credentials for one bulk-seeded tenant.
type SeededTenant struct {
	// UserID is the owner user UUID.
	UserID uuid.UUID
	// TenantID is the tenant UUID.
	TenantID uuid.UUID
	// TenantIDStr is the canonical tnt_ TypeID string sent in X-Memoh-Tenant-ID.
	TenantIDStr string
	// Email is the owner email address.
	Email string
	// Slug is the unique tenant slug.
	Slug string
	// SessionToken is the raw session token for Cookie authentication.
	SessionToken string
	// PATToken is the raw personal access token (mc_pat_live_...) for Bearer authentication.
	PATToken string
	// TenantKeyToken is the raw tenant API key (mc_tk_live_...) for Bearer authentication.
	TenantKeyToken string
}

// OSSTenantSeed holds all seeded tenants and invalid probe tokens for OSS and host-module scenarios.
type OSSTenantSeed struct {
	// Tenants lists the seeded active tenants in deterministic rank order [0..N).
	Tenants []SeededTenant
	// InvalidTokens holds valid-shape structured tokens absent from the database to hit Redis negative cache.
	InvalidTokens []string
	// ActiveCredentialCount is the total number of active credentials inserted across sessions, PATs, and tenant API keys.
	ActiveCredentialCount int
}

// OSSSeedConfig controls bulk COPY tenant seeding behavior.
type OSSSeedConfig struct {
	// Prefix namespaces emails and tenant slugs to avoid collisions across runs.
	Prefix string
	// TenantCount is the number of tenants to create.
	TenantCount int
	// MinActiveCredentials ensures at least this many total active credentials exist across the tenant set.
	MinActiveCredentials int
	// SeedInboxItems controls whether synthetic notif_inbox_items rows are seeded per tenant.
	SeedInboxItems bool
	// SeedIdleMaintenanceRows seeds active non-expired invitations (for S5 idle-scan benchmarks).
	SeedIdleMaintenanceRows bool
}

type ossSeedTables struct {
	users      [][]any
	tenants    [][]any
	members    [][]any
	sessions   [][]any
	pats       [][]any
	tenantKeys [][]any
	inbox      [][]any
	invites    [][]any
}

type tenantCredDigests struct {
	sess      [32]byte
	pat       [32]byte
	key       [32]byte
	patPrefix string
	keyPrefix string
}

// SeedOSSTenants bulk-seeds tenants and credentials using PostgreSQL COPY and runs ANALYZE.
func SeedOSSTenants(ctx context.Context, superDSN string, cfg OSSSeedConfig) (OSSTenantSeed, error) {
	if cfg.TenantCount <= 0 {
		return OSSTenantSeed{}, fmt.Errorf("benchlib: tenant count must be positive, got %d", cfg.TenantCount)
	}
	prefix := strings.TrimSpace(cfg.Prefix)
	if prefix == "" {
		prefix = "bench-" + strings.ReplaceAll(uuid.NewV7().String(), "-", "")[:8]
	}

	conn, err := pgx.Connect(ctx, superDSN)
	if err != nil {
		return OSSTenantSeed{}, fmt.Errorf("benchlib: connect superuser for seed: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	now := time.Now().UTC().Truncate(time.Microsecond)
	seed, tables, err := buildOSSTenantRows(prefix, cfg, now)
	if err != nil {
		return OSSTenantSeed{}, err
	}
	if err := copyOSSTenantRows(ctx, conn, tables); err != nil {
		return OSSTenantSeed{}, err
	}
	if _, err := conn.Exec(ctx, "ANALYZE"); err != nil {
		return OSSTenantSeed{}, fmt.Errorf("benchlib: ANALYZE after seed: %w", err)
	}
	return seed, nil
}

func buildOSSTenantRows(prefix string, cfg OSSSeedConfig, now time.Time) (OSSTenantSeed, ossSeedTables, error) {
	n := cfg.TenantCount
	t := ossSeedTables{
		users:      make([][]any, 0, n),
		tenants:    make([][]any, 0, n),
		members:    make([][]any, 0, n),
		sessions:   make([][]any, 0, n),
		pats:       make([][]any, 0, n),
		tenantKeys: make([][]any, 0, n),
	}
	tenants := make([]SeededTenant, n)
	patScopes := []string{string(iampub.PermTenantRead), string(iampub.PermTenantWrite)}
	keyScopes := []string{string(iampub.PermTenantRead)}

	for i := range n {
		st, err := appendSingleTenantRows(prefix, i, now, patScopes, keyScopes, cfg, &t)
		if err != nil {
			return OSSTenantSeed{}, ossSeedTables{}, err
		}
		tenants[i] = st
	}

	activeCreds := len(t.sessions) + len(t.pats) + len(t.tenantKeys)
	if cfg.MinActiveCredentials > activeCreds {
		extra := cfg.MinActiveCredentials - activeCreds
		if err := appendExtraActiveCredentials(tenants, extra, now, keyScopes, &t); err != nil {
			return OSSTenantSeed{}, ossSeedTables{}, err
		}
		activeCreds += extra
	}

	invalidTokens, err := generateInvalidStructuredTokens(DefaultInvalidTokenPoolSize)
	if err != nil {
		return OSSTenantSeed{}, ossSeedTables{}, err
	}
	return OSSTenantSeed{
		Tenants:               tenants,
		InvalidTokens:         invalidTokens,
		ActiveCredentialCount: activeCreds,
	}, t, nil
}

func appendSingleTenantRows(
	prefix string,
	idx int,
	now time.Time,
	patScopes, keyScopes []string,
	cfg OSSSeedConfig,
	t *ossSeedTables,
) (SeededTenant, error) {
	st, digests, err := mintTenantCredentials(prefix, idx)
	if err != nil {
		return SeededTenant{}, err
	}
	t.users = append(t.users, []any{st.UserID, st.Email, st.Email, fmt.Sprintf("Bench User %d", idx), fmt.Sprintf("%s-u%05d", prefix, idx), "ACTIVE", "en-US", now, now})
	t.tenants = append(t.tenants, []any{st.TenantID, st.Slug, fmt.Sprintf("Bench Tenant %d", idx), "ACTIVE", (*time.Time)(nil), st.UserID, now, now})
	t.members = append(t.members, []any{st.TenantID, st.UserID, "OWNER", now})
	t.sessions = append(t.sessions, []any{
		uuid.NewV7(), st.UserID, digests.sess[:], "bench-agent", "127.0.0.0", "AAL1",
		now, now, now.Add(24 * time.Hour), now.Add(24 * time.Hour), (*time.Time)(nil),
	})
	t.pats = append(t.pats, []any{
		uuid.NewV7(), st.UserID, fmt.Sprintf("bench-pat-%d", idx), digests.patPrefix, digests.pat[:],
		patScopes, credEnvLive, now.Add(24 * time.Hour), now, now,
	})
	t.tenantKeys = append(t.tenantKeys, []any{
		uuid.NewV7(), st.TenantID, fmt.Sprintf("bench-key-%d", idx), digests.keyPrefix, digests.key[:],
		keyScopes, credEnvLive, st.UserID, now, now,
	})
	appendOptionalTenantFixtures(prefix, idx, st, now, cfg, t)
	return st, nil
}

func mintTenantCredentials(prefix string, idx int) (SeededTenant, tenantCredDigests, error) {
	uid := uuid.NewV7()
	tid := uuid.NewV7()
	sessTok, err := crypto.RandomBase62(iampub.SessionTokenLength)
	if err != nil {
		return SeededTenant{}, tenantCredDigests{}, fmt.Errorf("benchlib: generate session token: %w", err)
	}
	patTok, patPrefix, patDigest, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		return SeededTenant{}, tenantCredDigests{}, fmt.Errorf("benchlib: generate PAT token: %w", err)
	}
	keyTok, keyPrefix, keyDigest, err := crypto.GenerateStructuredToken("mc_tk_live", 0)
	if err != nil {
		return SeededTenant{}, tenantCredDigests{}, fmt.Errorf("benchlib: generate tenant API key: %w", err)
	}
	st := SeededTenant{
		UserID:         uid,
		TenantID:       tid,
		TenantIDStr:    iampub.TenantIDFromUUID(tid).String(),
		Email:          fmt.Sprintf("%s-u%05d@bench.memoh.test", prefix, idx),
		Slug:           fmt.Sprintf("%s-t%05d", prefix, idx),
		SessionToken:   sessTok,
		PATToken:       patTok,
		TenantKeyToken: keyTok,
	}
	digests := tenantCredDigests{
		sess:      crypto.SHA256Sum(sessTok),
		pat:       patDigest,
		key:       keyDigest,
		patPrefix: patPrefix,
		keyPrefix: keyPrefix,
	}
	return st, digests, nil
}

func appendOptionalTenantFixtures(prefix string, idx int, st SeededTenant, now time.Time, cfg OSSSeedConfig, t *ossSeedTables) {
	if cfg.SeedInboxItems {
		tid := st.TenantID
		t.inbox = append(t.inbox, []any{
			now.Add(-time.Minute), uuid.NewV7(), st.UserID, &tid, "TENANT", "INFO", "en-US",
			"Bench Inbox Item", "Benchmark fixture inbox message", "/tenant", (*time.Time)(nil), (*string)(nil),
		})
	}
	if cfg.SeedIdleMaintenanceRows {
		invDigest := sha256.Sum256(fmt.Appendf(nil, "%s-inv-%d", prefix, idx))
		t.invites = append(t.invites, []any{
			uuid.NewV7(), st.TenantID, fmt.Sprintf("%s-inv-%05d@bench.memoh.test", prefix, idx), "MEMBER",
			invDigest[:], st.UserID, "PENDING", now.Add(48 * time.Hour), now,
		})
	}
}

func appendExtraActiveCredentials(tenants []SeededTenant, extra int, now time.Time, keyScopes []string, t *ossSeedTables) error {
	for i := range extra {
		tenant := tenants[i%len(tenants)]
		_, keyPrefix, keyDigest, err := crypto.GenerateStructuredToken("mc_tk_live", 0)
		if err != nil {
			return fmt.Errorf("benchlib: generate extra active credential: %w", err)
		}
		t.tenantKeys = append(t.tenantKeys, []any{
			uuid.NewV7(), tenant.TenantID, fmt.Sprintf("bench-extra-key-%d", i), keyPrefix, keyDigest[:],
			keyScopes, credEnvLive, tenant.UserID, now, now,
		})
	}
	return nil
}

func generateInvalidStructuredTokens(count int) ([]string, error) {
	out := make([]string, count)
	for i := range count {
		prefix := "mc_pat_live"
		if i%2 == 1 {
			prefix = "mc_tk_live"
		}
		tok, _, _, err := crypto.GenerateStructuredToken(prefix, 0)
		if err != nil {
			return nil, fmt.Errorf("benchlib: generate invalid token: %w", err)
		}
		out[i] = tok
	}
	return out, nil
}

func copyOSSTenantRows(ctx context.Context, conn *pgx.Conn, t ossSeedTables) error {
	copies := []struct {
		table pgx.Identifier
		cols  []string
		rows  [][]any
	}{
		{
			pgx.Identifier{publicSchema, "iam_users"},
			[]string{"id", "email", "email_normalized", "display_name", "handle", colStatus, "locale", colCreatedAt, "updated_at"},
			t.users,
		},
		{
			pgx.Identifier{publicSchema, "iam_tenants"},
			[]string{"id", "slug", "display_name", colStatus, "delete_after", "created_by", colCreatedAt, "updated_at"},
			t.tenants,
		},
		{
			pgx.Identifier{publicSchema, "iam_tenant_members"},
			[]string{colTenantID, colUserID, "role", "joined_at"},
			t.members,
		},
		{
			pgx.Identifier{publicSchema, "iam_sessions"},
			[]string{"id", colUserID, colTokenSHA256, "user_agent_summary", "ip_masked", "aal", colCreatedAt, "last_seen_at", colExpiresAt, "absolute_expires_at", "revoked_at"},
			t.sessions,
		},
		{
			pgx.Identifier{publicSchema, "iam_personal_access_tokens"},
			[]string{"id", colUserID, "name", "token_prefix", colTokenSHA256, "scopes", "environment", colExpiresAt, "last_used_at", colCreatedAt},
			t.pats,
		},
		{
			pgx.Identifier{publicSchema, "iam_tenant_api_keys"},
			[]string{"id", colTenantID, "name", "key_prefix", colTokenSHA256, "scopes", "environment", "created_by_user_id", "last_used_at", colCreatedAt},
			t.tenantKeys,
		},
		{
			pgx.Identifier{publicSchema, "notif_inbox_items"},
			[]string{colCreatedAt, "id", "recipient_user_id", "scope_tenant_id", "category", "severity", "locale", "title", "body", "action_path", "read_at", "dedup_key"},
			t.inbox,
		},
		{
			pgx.Identifier{publicSchema, "iam_tenant_invitations"},
			[]string{"id", colTenantID, "email_normalized", "role", colTokenSHA256, "invited_by_user_id", colStatus, colExpiresAt, colCreatedAt},
			t.invites,
		},
	}
	for _, c := range copies {
		if err := CopyRows(ctx, conn, c.table, c.cols, c.rows); err != nil {
			return err
		}
	}
	return nil
}

// CopyRows bulk-loads rows into table using PostgreSQL binary COPY protocol.
func CopyRows(ctx context.Context, conn *pgx.Conn, table pgx.Identifier, cols []string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	if _, err := conn.CopyFrom(ctx, table, slices.Clone(cols), pgx.CopyFromRows(rows)); err != nil {
		return fmt.Errorf("benchlib: copy %s: %w", table.Sanitize(), err)
	}
	return nil
}

// MinActiveCredentialsForTenants computes the target active credential set size for S1.
func MinActiveCredentialsForTenants(tenants int) int {
	if tenants >= fullScaleTenantThreshold {
		return max(tenants*3, DefaultS1MinActiveCredentials)
	}
	return max(tenants*3, 180)
}

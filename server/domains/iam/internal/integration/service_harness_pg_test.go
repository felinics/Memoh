package integration_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	iamjobs "github.com/felinics/memoh/v2/server/domains/iam/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/directory"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/factor"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/federation"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/identity"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type iamServiceHarness struct {
	t           *testing.T
	testDB      *dbtest.TestDatabase
	appPool     *db.Pool
	adminRW     *db.Pool
	adminRO     *db.Pool
	workerPool  *db.Pool
	observer    *pgx.Conn
	store       *store.Store
	ceremonies  *store.CeremonyStore
	negCache    *iamtest.FakeNegativeCache
	fakeLimiter *redistest.FakeRateLimiter
	pub         *eventstest.FakePublisher
	enq         *jobstest.FakeEnqueuer
	fakeMailer  *iamtest.FakeOutboundMailer
	mailer      *shared.OutboundMailer
	admission   *iamtest.FakeSignupAdmissionProvider
	avatars     *iamtest.FakeAvatarStore
	webauthn    *iamtest.FakeWebAuthnProvider
	providers   *iamspi.IdentityProviderRegistry
	policy      *shared.Policy
	security    *shared.SecurityRecorder
	rates       *shared.RateGuard
	sessions    *shared.SessionHelper
	cursor      *pagination.Sealer
	clock       shared.Clock
	settings    shared.CustomerSettings
	fedSettings shared.FederationSettings

	clockMu sync.RWMutex
	now     time.Time

	credSvc     *credential.Service
	dirSvc      *directory.Service
	factorSvc   *factor.Service
	fedSvc      *federation.Service
	identitySvc *identity.Service
	tenantSvc   *tenant.Service
}

type harnessConfig struct {
	now                   time.Time
	env                   string
	settings              shared.CustomerSettings
	fedSettings           shared.FederationSettings
	rateSettings          shared.RateLimitSettings
	useFakeLimiter        bool
	customLimiter         redis.RateLimiter
	withMailer            bool
	withAvatars           bool
	withWebAuthn          bool
	webauthn              *iamtest.FakeWebAuthnProvider
	withAdmission         bool
	providers             []iamspi.IdentityProvider
	googleIDTokenVerifier iamspi.IDTokenVerifier
	permContribs          []iamspi.PermissionContributor
	middlewares           iamspi.TenantAdmissionMiddlewares
	memberRemovalHooks    []iamspi.MemberRemovalHook
	memberAccessHooks     []iamspi.MemberAccessRevocationHook
	metrics               *metrics.Recorder
	consumeMFAChallenge   func(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error)
	generateSlug          func(displayName string) (string, error)
	generateHandle        func(displayName, email string, attempt int) (string, error)
}

type harnessOption func(*harnessConfig)

func defaultHarnessConfig() harnessConfig {
	return harnessConfig{
		now: iamtest.DefaultNow(),
		env: public.EnvLive,
		settings: shared.CustomerSettings{
			TenancyMode:         public.TenancyModeMulti,
			SingleTenantName:    "Memoh",
			SingleTenantSlug:    "default",
			Admission:           public.AdmissionPolicy{OpenSignup: true, AllowTenantInviteSignup: true},
			SessionIdleTTL:      24 * time.Hour,
			SessionMaxTTL:       72 * time.Hour,
			StepUpWindow:        5 * time.Minute,
			FirstFactorWindow:   15 * time.Minute,
			FactorChallengeTTL:  5 * time.Minute,
			SignupTicketTTL:     15 * time.Minute,
			OTPTTL:              10 * time.Minute,
			OTPMaxAttempts:      5,
			InvitationTTL:       7 * 24 * time.Hour,
			TenantDeletionGrace: 7 * 24 * time.Hour,
			PATDefaultTTL:       24 * time.Hour,
			PATMaxTTL:           30 * 24 * time.Hour,
			PasswordMinLength:   12,
			PasswordMaxLength:   128,
			TOTPIssuer:          "Memoh",
			FrontendBaseURL:     "https://app.example.com",
			PublicBaseURL:       "https://api.example.com",
			LoginMagicPath:      "/login/magic",
		},
		fedSettings: shared.FederationSettings{
			StateTTL:           10 * time.Minute,
			DeviceLifetime:     10 * time.Minute,
			DevicePollInterval: 5,
		},
		rateSettings: shared.RateLimitSettings{
			PublicPerIP:    100,
			PublicPerEmail: 20,
			AuthAction:     50,
			Invite:         50,
		},
	}
}

func withNow(ts time.Time) harnessOption {
	return func(c *harnessConfig) { c.now = ts.UTC() }
}

func withSettings(fn func(*shared.CustomerSettings)) harnessOption {
	return func(c *harnessConfig) { fn(&c.settings) }
}

func withFedSettings(fn func(*shared.FederationSettings)) harnessOption {
	return func(c *harnessConfig) { fn(&c.fedSettings) }
}

func withMemberRemovalHooks(hooks ...iamspi.MemberRemovalHook) harnessOption {
	return func(c *harnessConfig) { c.memberRemovalHooks = append(c.memberRemovalHooks, hooks...) }
}

func withRateSettings(s shared.RateLimitSettings) harnessOption {
	return func(c *harnessConfig) { c.rateSettings = s }
}

func withGoogleIDTokenVerifier(v iamspi.IDTokenVerifier) harnessOption {
	return func(c *harnessConfig) { c.googleIDTokenVerifier = v }
}

func withFakeLimiter() harnessOption {
	return func(c *harnessConfig) { c.useFakeLimiter = true }
}

func withRateLimiter(l redis.RateLimiter) harnessOption {
	return func(c *harnessConfig) { c.customLimiter = l }
}

func withMailer() harnessOption {
	return func(c *harnessConfig) { c.withMailer = true }
}

func withAvatars() harnessOption {
	return func(c *harnessConfig) { c.withAvatars = true }
}

func withWebAuthn(wa *iamtest.FakeWebAuthnProvider) harnessOption {
	return func(c *harnessConfig) {
		c.withWebAuthn = true
		c.webauthn = wa
	}
}

func withAdmissionHook() harnessOption {
	return func(c *harnessConfig) { c.withAdmission = true }
}

func withProviders(ps ...iamspi.IdentityProvider) harnessOption {
	return func(c *harnessConfig) { c.providers = append(c.providers, ps...) }
}

func withPermContributors(cs ...iamspi.PermissionContributor) harnessOption {
	return func(c *harnessConfig) { c.permContribs = append(c.permContribs, cs...) }
}

func withTenantMiddlewares(mw iamspi.TenantAdmissionMiddlewares) harnessOption {
	return func(c *harnessConfig) { c.middlewares = mw }
}

func withMetrics(rec *metrics.Recorder) harnessOption {
	return func(c *harnessConfig) { c.metrics = rec }
}

func withConsumeMFAChallenge(fn func(ctx context.Context, ticketDigest []byte) (domain.MFAChallengeRecord, error)) harnessOption {
	return func(c *harnessConfig) { c.consumeMFAChallenge = fn }
}

func withGenerateSlug(fn func(displayName string) (string, error)) harnessOption {
	return func(c *harnessConfig) { c.generateSlug = fn }
}

func withGenerateHandle(fn func(displayName, email string, attempt int) (string, error)) harnessOption {
	return func(c *harnessConfig) { c.generateHandle = fn }
}

func withTOTPKey(t *testing.T, key string) harnessOption {
	t.Helper()
	kr, err := crypto.NewKeyringFromSecret("v1", key, nil)
	okResult(t, err)
	return func(c *harnessConfig) {
		c.settings.TOTPEncryptionKey = config.NewSecret(key)
		c.settings.TOTPKeyring = kr
	}
}

func newIAMServiceHarness(t *testing.T, opts ...harnessOption) *iamServiceHarness {
	t.Helper()
	dbtest.RequirePostgres(t)

	cfg := defaultHarnessConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	testDB := ossIAMCluster.NewDatabase(t)
	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 8)
	adminRW := testDB.OpenRolePool(t, dbtest.RoleAdminRW, 4)
	adminRO := testDB.OpenRolePool(t, dbtest.RoleAdminRO, 4)
	workerPool := testDB.OpenRolePool(t, dbtest.RoleWorker, 4)

	observer := testDB.OpenSuperuser(t)

	h := &iamServiceHarness{
		t:           t,
		testDB:      testDB,
		appPool:     appPool,
		adminRW:     adminRW,
		adminRO:     adminRO,
		workerPool:  workerPool,
		observer:    observer,
		store:       store.New(),
		negCache:    iamtest.NewFakeNegativeCache(),
		pub:         &eventstest.FakePublisher{},
		enq:         jobstest.NewFakeEnqueuer(jobs.NewRegistry()),
		cursor:      paginationtest.NewSealer(),
		now:         cfg.now,
		settings:    cfg.settings,
		fedSettings: cfg.fedSettings,
	}
	h.clock = shared.NewClock(h.currentNow)
	h.ceremonies = store.NewCeremonyStore(
		redis.NewEphemeralStore(nil, redis.WithEphemeralClock(h.clock.Now)),
		h.clock.Now,
	)

	var limiter redis.RateLimiter
	switch {
	case cfg.customLimiter != nil:
		limiter = cfg.customLimiter
	case cfg.useFakeLimiter:
		h.fakeLimiter = redistest.NewFakeRateLimiter(true)
		limiter = h.fakeLimiter
	default:
		limiter = redis.NewMemoryRateLimiterWithClock(h.clock.Now)
	}

	if cfg.withMailer {
		h.fakeMailer = &iamtest.FakeOutboundMailer{}
		h.mailer = shared.NewOutboundMailer(h.fakeMailer, h.enq, nil)
	}
	if cfg.withAvatars {
		h.avatars = iamtest.NewFakeAvatarStore()
	}
	if cfg.withWebAuthn {
		if cfg.webauthn != nil {
			h.webauthn = cfg.webauthn
		} else {
			h.webauthn = &iamtest.FakeWebAuthnProvider{}
		}
	}
	if cfg.withAdmission {
		h.admission = iamtest.NewFakeSignupAdmissionProvider()
	}

	reg, err := iamspi.NewIdentityProviderRegistry(cfg.providers...)
	okResult(t, err)
	h.providers = reg

	h.policy = shared.NewPolicy(cfg.permContribs, cfg.env)
	h.security = shared.NewSecurityRecorder(h.store, h.pub, nil, cfg.metrics, h.clock)
	h.rates = shared.NewRateGuard(limiter, nil, cfg.rateSettings)
	h.sessions = shared.NewSessionHelper(appPool, appPool, h.store, h.security, h.mailer, h.rates, h.clock, h.settings)
	h.sessions.AttachIdentityProviders(reg)

	var (
		identAvatars      identity.AvatarStore
		tenantAvatars     tenant.AvatarStore
		waProvider        factor.WebAuthnProvider
		admissionProvider iamspi.SignupAdmissionProvider
	)
	if h.avatars != nil {
		identAvatars = h.avatars
		tenantAvatars = h.avatars
	}
	if h.webauthn != nil {
		waProvider = h.webauthn
	}
	if h.admission != nil {
		admissionProvider = h.admission
	}

	h.tenantSvc = tenant.New(tenant.Deps{
		MemberRemovalHooks: cfg.memberRemovalHooks,
		MemberRevoker:      shared.MemberAccessRevoker{Policy: h.policy, Hooks: cfg.memberAccessHooks},
		Tx:                 appPool,
		SystemReader:       workerPool,
		GlobalReader:       adminRO,
		Store:              h.store,
		SignupAdmission:    admissionProvider,
		Events:             h.pub,
		Jobs:               h.enq,
		Flags:              flags.NewStore(nil, nil),
		Middlewares:        cfg.middlewares,
		Sessions:           h.sessions,
		Security:           h.security,
		Mailer:             h.mailer,
		Rates:              h.rates,
		Policy:             h.policy,
		Avatars:            tenantAvatars,
		CursorSealer:       h.cursor,
		Clock:              h.clock,
		Settings:           h.settings,
		GenerateSlug:       cfg.generateSlug,
	})

	h.factorSvc = factor.New(factor.Deps{
		Store:               h.store,
		Ceremonies:          h.ceremonies,
		WebAuthn:            waProvider,
		Sessions:            h.sessions,
		Security:            h.security,
		Mailer:              h.mailer,
		Rates:               h.rates,
		Metrics:             cfg.metrics,
		Clock:               h.clock,
		Settings:            h.settings,
		ConsumeMFAChallenge: cfg.consumeMFAChallenge,
	})

	h.credSvc = credential.New(credential.Deps{
		Tx:           appPool,
		GlobalTx:     appPool,
		GlobalRead:   appPool,
		GlobalExec:   appPool,
		Store:        h.store,
		NegCache:     h.negCache,
		Sessions:     h.sessions,
		Security:     h.security,
		Policy:       h.policy,
		Metrics:      cfg.metrics,
		CursorSealer: h.cursor,
		Clock:        h.clock,
		Settings:     h.settings,
	})

	h.dirSvc = directory.New(directory.Deps{
		SystemReader:     workerPool,
		GlobalReader:     adminRO,
		GlobalTx:         appPool,
		Store:            h.store,
		Events:           h.pub,
		Mailer:           h.mailer,
		TenancyMode:      h.settings.TenancyMode,
		SecurityAlertTTL: h.settings.SecurityAlertTTLOrDefault(),
		NegCache:         h.negCache,
		Security:         h.security,
	})

	h.identitySvc = identity.New(identity.Deps{
		Tx:              appPool,
		Store:           h.store,
		Ceremonies:      h.ceremonies,
		Events:          h.pub,
		Jobs:            h.enq,
		SignupAdmission: admissionProvider,
		TenantSvc:       h.tenantSvc,
		FactorSvc:       h.factorSvc,
		Sessions:        h.sessions,
		Security:        h.security,
		Mailer:          h.mailer,
		Rates:           h.rates,
		Policy:          h.policy,
		Metrics:         cfg.metrics,
		Avatars:         identAvatars,
		GenerateHandle:  cfg.generateHandle,
		CursorSealer:    h.cursor,
		Clock:           h.clock,
		Settings:        h.settings,
	})

	h.fedSvc = federation.New(federation.Deps{
		Store:                 h.store,
		Ceremonies:            h.ceremonies,
		Providers:             reg,
		GoogleIDTokenVerifier: cfg.googleIDTokenVerifier,
		FactorSvc:             h.factorSvc,
		CredSvc:               h.credSvc,
		IdentitySvc:           h.identitySvc,
		Sessions:              h.sessions,
		Security:              h.security,
		Rates:                 h.rates,
		Policy:                h.policy,
		Metrics:               cfg.metrics,
		Clock:                 h.clock,
		CustomerSettings:      h.settings,
		Settings:              h.fedSettings,
	})

	return h
}

func (h *iamServiceHarness) currentNow() time.Time {
	h.clockMu.RLock()
	defer h.clockMu.RUnlock()
	return h.now
}

func (h *iamServiceHarness) advance(d time.Duration) {
	h.clockMu.Lock()
	h.now = h.now.Add(d)
	h.clockMu.Unlock()
}

func (h *iamServiceHarness) seedUser(opts ...func(*public.User)) public.User {
	h.t.Helper()
	now := h.currentNow()
	u := iamtest.NewTestUser(func(u *public.User) {
		u.CreatedAt = now
		u.UpdatedAt = now
	})
	for _, opt := range opts {
		opt(&u)
	}
	if u.EmailNormalized == "" {
		u.EmailNormalized = strings.ToLower(strings.TrimSpace(u.Email))
	}
	if u.Locale == "" {
		u.Locale = "en-US"
	}
	if u.Status == public.UserDeletedTombstone {
		u.Handle = ""
	} else if u.Handle == "" {
		u.Handle = strings.ReplaceAll(u.ID.UUID().String(), "-", "")
	}
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_users (id, email, email_normalized, display_name, handle, status, locale, credentials_revoked_at, avatar_object_key, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, $8, $9, $10, $11)`,
		u.ID.UUID(), u.Email, u.EmailNormalized, u.DisplayName, u.Handle, string(u.Status), u.Locale,
		u.CredentialsRevokedAt, u.AvatarObjectKey, u.CreatedAt, u.UpdatedAt,
	)
	okResult(h.t, err)
	return u
}

func (h *iamServiceHarness) setUserStatus(userID public.UserID, status public.UserStatus) {
	h.t.Helper()
	var err error
	if status == public.UserDeletedTombstone {
		_, err = h.observer.Exec(h.t.Context(), `UPDATE public.iam_users SET status = $2, handle = NULL, updated_at = $3 WHERE id = $1`, userID.UUID(), string(status), h.currentNow())
	} else {
		_, err = h.observer.Exec(h.t.Context(), `UPDATE public.iam_users SET status = $2, updated_at = $3 WHERE id = $1`, userID.UUID(), string(status), h.currentNow())
	}
	okResult(h.t, err)
}

func (h *iamServiceHarness) getUser(userID public.UserID) public.User {
	h.t.Helper()
	var out public.User
	okResult(h.t, h.appPool.WithinGlobalRead(h.t.Context(), nil, func(rCtx context.Context, r db.GlobalReader) error {
		var err error
		out, err = h.store.GetUserByID(rCtx, r, userID)
		return err
	}))
	return out
}

func (h *iamServiceHarness) seedTenant(ownerID public.UserID, opts ...func(*public.Tenant)) public.Tenant {
	h.t.Helper()
	now := h.currentNow()
	tm := iamtest.NewTestTenant(ownerID, func(tm *public.Tenant) {
		tm.CreatedAt = now
		tm.UpdatedAt = now
	})
	for _, opt := range opts {
		opt(&tm)
	}
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_tenants (id, slug, display_name, status, suspended_at, delete_after, created_by, avatar_object_key, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		tm.ID.UUID(), tm.Slug, tm.DisplayName, string(tm.Status), tm.SuspendedAt, tm.DeleteAfter,
		tm.CreatedBy.UUID(), tm.AvatarObjectKey, tm.CreatedAt, tm.UpdatedAt,
	)
	okResult(h.t, err)
	return tm
}

func (h *iamServiceHarness) updateTenantRow(tm public.Tenant) {
	h.t.Helper()
	_, err := h.observer.Exec(h.t.Context(), `
		UPDATE public.iam_tenants
		SET status = $2, suspended_at = $3, delete_after = $4, avatar_object_key = $5, updated_at = $6
		WHERE id = $1`,
		tm.ID.UUID(), string(tm.Status), tm.SuspendedAt, tm.DeleteAfter, tm.AvatarObjectKey, h.currentNow(),
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) getTenant(tenantID public.TenantID) public.Tenant {
	h.t.Helper()
	var (
		out      public.Tenant
		id       uuid.UUID
		status   string
		createdB uuid.UUID
	)
	err := h.observer.QueryRow(h.t.Context(), `
		SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, avatar_object_key, created_at, updated_at
		FROM public.iam_tenants WHERE id = $1`, tenantID.UUID()).Scan(
		&id, &out.Slug, &out.DisplayName, &status, &out.SuspendedAt, &out.DeleteAfter,
		&createdB, &out.AvatarObjectKey, &out.CreatedAt, &out.UpdatedAt,
	)
	okResult(h.t, err)
	out.ID = public.TenantIDFromUUID(id)
	out.Status = public.TenantStatus(status)
	out.CreatedBy = public.UserIDFromUUID(createdB)
	return out
}

func (h *iamServiceHarness) allTenants() []public.Tenant {
	h.t.Helper()
	rows, err := h.observer.Query(h.t.Context(), `
		SELECT id, slug, display_name, status, suspended_at, delete_after, created_by, avatar_object_key, created_at, updated_at
		FROM public.iam_tenants ORDER BY created_at ASC, id ASC`)
	okResult(h.t, err)
	defer rows.Close()
	var out []public.Tenant
	for rows.Next() {
		var (
			tm       public.Tenant
			id       uuid.UUID
			status   string
			createdB uuid.UUID
		)
		okResult(h.t, rows.Scan(&id, &tm.Slug, &tm.DisplayName, &status, &tm.SuspendedAt, &tm.DeleteAfter, &createdB, &tm.AvatarObjectKey, &tm.CreatedAt, &tm.UpdatedAt))
		tm.ID = public.TenantIDFromUUID(id)
		tm.Status = public.TenantStatus(status)
		tm.CreatedBy = public.UserIDFromUUID(createdB)
		out = append(out, tm)
	}
	okResult(h.t, rows.Err())
	return out
}

func (h *iamServiceHarness) seedMember(tenantID public.TenantID, userID public.UserID, role public.Role, joinedAt time.Time) {
	h.t.Helper()
	if joinedAt.IsZero() {
		joinedAt = h.currentNow()
	}
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_tenant_members (tenant_id, user_id, role, joined_at)
		VALUES ($1, $2, $3, $4)`,
		tenantID.UUID(), userID.UUID(), string(role), joinedAt,
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) deleteMember(tenantID public.TenantID, userID public.UserID) {
	h.t.Helper()
	_, err := h.observer.Exec(h.t.Context(), `DELETE FROM public.iam_tenant_members WHERE tenant_id = $1 AND user_id = $2`, tenantID.UUID(), userID.UUID())
	okResult(h.t, err)
}

func (h *iamServiceHarness) memberRole(tenantID public.TenantID, userID public.UserID) public.Role {
	h.t.Helper()
	var role string
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT role FROM public.iam_tenant_members WHERE tenant_id = $1 AND user_id = $2`, tenantID.UUID(), userID.UUID()).Scan(&role))
	return public.Role(role)
}

func (h *iamServiceHarness) seedSession(userID public.UserID, opts ...func(*public.Session)) (public.Session, string) {
	h.t.Helper()
	now := h.currentNow()
	s := iamtest.NewTestSession(userID, func(s *public.Session) {
		s.CreatedAt = now
		s.ExpiresAt = now.Add(time.Hour)
		s.AAL = shared.AAL1
	})
	for _, opt := range opts {
		opt(&s)
	}
	if s.AAL == "" {
		s.AAL = shared.AAL1
	}
	rawToken, err := crypto.RandomBase62(public.SessionTokenLength)
	okResult(h.t, err)
	digest := crypto.SHA256Sum(rawToken)
	lastSeen := s.LastSeenAt
	if lastSeen.IsZero() {
		lastSeen = s.CreatedAt
	}
	s.LastSeenAt = lastSeen
	absExp := s.AbsoluteExpiresAt
	if absExp.IsZero() {
		absExp = s.ExpiresAt
	}
	s.AbsoluteExpiresAt = absExp
	_, err = h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_sessions (id, user_id, token_sha256, user_agent_summary, ip_masked, aal, step_up_verified_at, created_at, last_seen_at, expires_at, absolute_expires_at, revoked_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		s.ID, s.UserID.UUID(), digest[:], s.UserAgentSummary, s.IPMasked, s.AAL, s.StepUpVerifiedAt,
		s.CreatedAt, lastSeen, s.ExpiresAt, absExp, s.RevokedAt,
	)
	okResult(h.t, err)
	return s, rawToken
}

func (h *iamServiceHarness) updateSessionRow(s public.Session) {
	h.t.Helper()
	_, err := h.observer.Exec(h.t.Context(), `
		UPDATE public.iam_sessions SET aal = $2, step_up_verified_at = $3, revoked_at = $4 WHERE id = $1`,
		s.ID, s.AAL, s.StepUpVerifiedAt, s.RevokedAt,
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) getSession(userID public.UserID, sessionID uuid.UUID) public.Session {
	h.t.Helper()
	var out public.Session
	okResult(h.t, h.appPool.WithinGlobalRead(h.t.Context(), nil, func(rCtx context.Context, r db.GlobalReader) error {
		var err error
		out, err = h.store.GetSessionByID(rCtx, r, userID, sessionID)
		return err
	}))
	return out
}

func (h *iamServiceHarness) activeSessionCount(userID public.UserID) int {
	h.t.Helper()
	var n int
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT count(*) FROM public.iam_sessions WHERE user_id = $1 AND revoked_at IS NULL`, userID.UUID()).Scan(&n))
	return n
}

func (h *iamServiceHarness) seedPAT(userID public.UserID, scopes []string, scopedTenant *public.TenantID, opts ...func(*public.PersonalAccessToken)) string {
	h.t.Helper()
	now := h.currentNow()
	const env = public.EnvLive
	raw, prefix, digest, err := crypto.GenerateStructuredToken("mc_pat_"+env, 0)
	okResult(h.t, err)
	pat := iamtest.NewTestPAT(userID, func(p *public.PersonalAccessToken) {
		p.TokenPrefix = prefix
		p.Environment = env
		p.Scopes = scopes
		p.ScopedTenantID = scopedTenant
		p.CreatedAt = now
		p.ExpiresAt = now.Add(24 * time.Hour)
	})
	for _, opt := range opts {
		opt(&pat)
	}
	var scopedUUID *uuid.UUID
	if pat.ScopedTenantID != nil {
		u := pat.ScopedTenantID.UUID()
		scopedUUID = &u
	}
	_, err = h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_personal_access_tokens (id, user_id, name, token_prefix, token_sha256, scopes, scoped_tenant_id, environment, expires_at, revoked_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		pat.ID, pat.UserID.UUID(), pat.Name, pat.TokenPrefix, digest[:], pat.Scopes, scopedUUID,
		pat.Environment, pat.ExpiresAt, pat.RevokedAt, pat.CreatedAt,
	)
	okResult(h.t, err)
	return raw
}

func (h *iamServiceHarness) seedPassword(userID public.UserID, plainPassword string) {
	h.t.Helper()
	hash, err := domain.HashPassword(plainPassword, 12, 128)
	okResult(h.t, err)
	_, err = h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_user_passwords (user_id, password_hash, updated_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (user_id) DO UPDATE SET password_hash = EXCLUDED.password_hash, updated_at = EXCLUDED.updated_at`,
		userID.UUID(), hash, h.currentNow(),
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) seedPasskey(pk domain.Passkey) domain.Passkey {
	h.t.Helper()
	if pk.ID == uuid.Nil() {
		pk.ID = uuid.NewV7()
	}
	if len(pk.CredentialID) == 0 {
		id := uuid.NewV7()
		pk.CredentialID = id[:]
	}
	if len(pk.PublicKey) == 0 {
		pk.PublicKey = []byte("pk-" + pk.ID.String())
	}
	if pk.Nickname == "" {
		pk.Nickname = "Passkey"
	}
	if pk.CreatedAt.IsZero() {
		pk.CreatedAt = h.currentNow()
	}
	if pk.AAGUID == nil {
		pk.AAGUID = []byte{}
	}
	if pk.Transports == nil {
		pk.Transports = []string{}
	}
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_passkey_credentials (id, user_id, credential_id, public_key, attestation_type, aaguid, sign_count, transports, backup_eligible, backup_state, nickname, created_at, last_used_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		pk.ID, pk.UserID.UUID(), pk.CredentialID, pk.PublicKey, pk.AttestationType, pk.AAGUID,
		pk.SignCount, pk.Transports, pk.BackupEligible, pk.BackupState, pk.Nickname, pk.CreatedAt, pk.LastUsedAt,
	)
	okResult(h.t, err)
	return pk
}

func (h *iamServiceHarness) seedTOTP(userID public.UserID, ciphertext []byte, verifiedAt *time.Time) {
	h.t.Helper()
	if len(ciphertext) == 0 {
		ciphertext = []byte("seeded-totp-ciphertext")
	}
	now := h.currentNow()
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_totp_factors (user_id, secret_ciphertext, verified_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $4)
		ON CONFLICT (user_id) DO UPDATE SET secret_ciphertext = EXCLUDED.secret_ciphertext, verified_at = EXCLUDED.verified_at, updated_at = EXCLUDED.updated_at`,
		userID.UUID(), ciphertext, verifiedAt, now,
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) getTOTPCiphertext(userID public.UserID) []byte {
	h.t.Helper()
	var ct []byte
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT secret_ciphertext FROM public.iam_totp_factors WHERE user_id = $1`, userID.UUID()).Scan(&ct))
	return ct
}

func (h *iamServiceHarness) seedOAuthIdentity(link store.OAuthIdentity) {
	h.t.Helper()
	if link.ID == uuid.Nil() {
		link.ID = uuid.NewV7()
	}
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_oauth_identities (id, user_id, provider, provider_subject, provider_email, email_verified, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		link.ID, link.UserID.UUID(), link.Provider, link.Subject, link.ProviderEmail, link.EmailVerified, h.currentNow(),
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) oauthIdentities() []store.OAuthIdentity {
	h.t.Helper()
	rows, err := h.observer.Query(h.t.Context(), `
		SELECT id, user_id, provider, provider_subject, provider_email, email_verified
		FROM public.iam_oauth_identities ORDER BY created_at ASC, id ASC`)
	okResult(h.t, err)
	defer rows.Close()
	var out []store.OAuthIdentity
	for rows.Next() {
		var (
			rec store.OAuthIdentity
			uid uuid.UUID
		)
		okResult(h.t, rows.Scan(&rec.ID, &uid, &rec.Provider, &rec.Subject, &rec.ProviderEmail, &rec.EmailVerified))
		rec.UserID = public.UserIDFromUUID(uid)
		out = append(out, rec)
	}
	okResult(h.t, rows.Err())
	return out
}

func (h *iamServiceHarness) seedOTPChallenge(email, purpose, code, magicToken string) uuid.UUID {
	h.t.Helper()
	cid := uuid.NewV7()
	normEmail := strings.ToLower(strings.TrimSpace(email))
	pepper := h.settings.OTPPepper.ExposeSecret()
	mac := crypto.HMACSHA256([]byte(pepper), cid.String()+"\x00"+normEmail+"\x00"+code)
	var magicDigest []byte
	if magicToken != "" {
		sum := crypto.SHA256Sum(magicToken)
		magicDigest = sum[:]
	}
	now := h.currentNow()
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_otp_challenges (id, email_normalized, purpose, code_hmac, magic_token_sha256, max_attempts, expires_at, locale, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		cid, normEmail, purpose, mac, magicDigest, 5, now.Add(10*time.Minute), "en-US", now,
	)
	okResult(h.t, err)
	return cid
}

func (h *iamServiceHarness) seedMemberInvitation(tenantID public.TenantID, inviterID public.UserID, email string) string {
	h.t.Helper()
	rawToken, _, digest, err := crypto.GenerateStructuredToken(public.TenantInvitationTokenPrefix, 32)
	okResult(h.t, err)
	invID := public.NewTenantInvitationID()
	now := h.currentNow()
	_, err = h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_tenant_invitations (id, tenant_id, email_normalized, role, token_sha256, invited_by_user_id, status, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', $7, $8, $8)`,
		invID.UUID(), tenantID.UUID(), strings.ToLower(strings.TrimSpace(email)), string(public.RoleMember),
		digest[:], inviterID.UUID(), now.Add(24*time.Hour), now,
	)
	okResult(h.t, err)
	return rawToken
}

func (h *iamServiceHarness) invitationDigest(invID public.TenantInvitationID) []byte {
	h.t.Helper()
	var digest []byte
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT token_sha256 FROM public.iam_tenant_invitations WHERE id = $1`, invID.UUID()).Scan(&digest))
	return digest
}

func (h *iamServiceHarness) seedInstanceState(defaultTenantID public.TenantID, initializedAt time.Time) {
	h.t.Helper()
	_, err := h.observer.Exec(h.t.Context(), `
		INSERT INTO public.iam_instance_state (singleton, default_tenant_id, initialized_at)
		VALUES (true, $1, $2)
		ON CONFLICT (singleton) DO UPDATE SET default_tenant_id = EXCLUDED.default_tenant_id, initialized_at = EXCLUDED.initialized_at`,
		defaultTenantID.UUID(), initializedAt,
	)
	okResult(h.t, err)
}

func (h *iamServiceHarness) hasInstanceState() bool {
	h.t.Helper()
	var n int
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT count(*) FROM public.iam_instance_state`).Scan(&n))
	return n == 1
}

func (h *iamServiceHarness) unusedRecoveryCodeCount(userID public.UserID) int {
	h.t.Helper()
	var n int
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT count(*) FROM public.iam_recovery_codes WHERE user_id = $1 AND used_at IS NULL`, userID.UUID()).Scan(&n))
	return n
}

func (h *iamServiceHarness) totalRecoveryCodeCount(userID public.UserID) int {
	h.t.Helper()
	var n int
	okResult(h.t, h.observer.QueryRow(h.t.Context(), `SELECT count(*) FROM public.iam_recovery_codes WHERE user_id = $1`, userID.UUID()).Scan(&n))
	return n
}

func (h *iamServiceHarness) legalAcceptances() []public.LegalAcceptance {
	h.t.Helper()
	rows, err := h.observer.Query(h.t.Context(), `
		SELECT id, user_id, document_type, document_version, document_url, accepted_at, ip_masked, user_agent_summary, signup_method
		FROM public.iam_legal_acceptances ORDER BY accepted_at ASC, id ASC`)
	okResult(h.t, err)
	defer rows.Close()
	var out []public.LegalAcceptance
	for rows.Next() {
		var (
			rec public.LegalAcceptance
			uid uuid.UUID
		)
		okResult(h.t, rows.Scan(&rec.ID, &uid, &rec.DocumentType, &rec.DocumentVersion, &rec.DocumentURL, &rec.AcceptedAt, &rec.IPMasked, &rec.UserAgentSummary, &rec.SignupMethod))
		rec.UserID = public.UserIDFromUUID(uid)
		out = append(out, rec)
	}
	okResult(h.t, rows.Err())
	return out
}

func (h *iamServiceHarness) securityEvents() []domain.AuthSecurityEvent {
	h.t.Helper()
	rows, err := h.observer.Query(h.t.Context(), `
		SELECT id, occurred_at, actor_type, actor_id, context_tenant_id, action, target_type, target_id, outcome, ip_masked, user_agent_summary, reason, request_id, trace_id
		FROM public.iam_auth_security_events ORDER BY occurred_at ASC, id ASC`)
	okResult(h.t, err)
	defer rows.Close()
	var out []domain.AuthSecurityEvent
	for rows.Next() {
		var evt domain.AuthSecurityEvent
		okResult(h.t, rows.Scan(
			&evt.ID, &evt.OccurredAt, &evt.ActorType, &evt.ActorID, &evt.ContextTenantID,
			&evt.Action, &evt.TargetType, &evt.TargetID, &evt.Outcome,
			&evt.IPMasked, &evt.UserAgentSummary, &evt.Reason, &evt.RequestID, &evt.TraceID,
		))
		out = append(out, evt)
	}
	okResult(h.t, rows.Err())
	return out
}

func (h *iamServiceHarness) hasSecurityAlert(kind public.SecurityAlertKind) bool {
	return slices.ContainsFunc(h.pub.Snapshot(), func(env events.Envelope) bool {
		alert, ok := env.Data.(public.SecurityAlertV1)
		return env.Type == public.EventSecurityAlertV1 && ok && alert.AlertKind == kind
	})
}

func (h *iamServiceHarness) hasSecurityAudit(action string) bool {
	return slices.ContainsFunc(h.securityEvents(), func(evt domain.AuthSecurityEvent) bool {
		return evt.Action == action
	})
}

func (h *iamServiceHarness) enqueuedAvatarDeleteKeys() []string {
	var out []string
	for _, item := range h.enq.Enqueued() {
		if args, ok := item.Args.(shared.AvatarDeleteJobArgs); ok {
			out = append(out, args.ObjectKey)
		}
	}
	return out
}

func (h *iamServiceHarness) enqueuedAvatarDeleteJob(key string) (jobstest.Enqueued, bool) {
	for _, item := range h.enq.Enqueued() {
		if args, ok := item.Args.(shared.AvatarDeleteJobArgs); ok && args.ObjectKey == key {
			return item, true
		}
	}
	return jobstest.Enqueued{}, false
}

func (h *iamServiceHarness) drainAvatarDeleteJobs() {
	h.t.Helper()
	reg := jobs.NewRegistry()
	iamjobs.Register(reg, nil, nil, iamjobs.Options{Avatars: h.avatars})
	for _, item := range h.enq.Enqueued() {
		if args, ok := item.Args.(shared.AvatarDeleteJobArgs); ok {
			okResult(h.t, reg.Execute(h.t.Context(), args, jobs.ExecMeta{}))
		}
	}
}

func (h *iamServiceHarness) bumpUserCredentialsRevokedAt(userID public.UserID, ts time.Time) {
	h.t.Helper()
	okResult(h.t, h.appPool.WithinGlobalTx(h.t.Context(), nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return h.store.BumpUserCredentialsRevokedAt(txCtx, tx, userID, ts)
	}))
}

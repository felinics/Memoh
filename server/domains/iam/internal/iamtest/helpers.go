package iamtest

import (
	"context"
	"net/http"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const defaultAuthorizeOrigin = "https://idp.example.com"

var (
	_ public.NegativeCache         = (*FakeNegativeCache)(nil)
	_ ports.WebAuthnProvider       = (*FakeWebAuthnProvider)(nil)
	_ iamspi.IdentityProvider      = (*StubIdentityProvider)(nil)
	_ iamspi.OutboundMailer        = (*FakeOutboundMailer)(nil)
	_ iamspi.SignupAdmissionHook   = (*FakeSignupAdmissionHook)(nil)
	_ iamspi.AdmissionTicketIssuer = (*FakeSignupAdmissionHook)(nil)
)

// FakeNegativeCache is a thread-safe in-memory NegativeCache tracking cache hits.
type FakeNegativeCache struct {
	mu      sync.Mutex
	missing map[string]bool
	hits    int
}

// FakeWebAuthnProvider implements ports.WebAuthnProvider without nil-interface panics.
type FakeWebAuthnProvider struct {
	OptionsJSON        string
	StateJSON          []byte
	RegistrationResult ports.WebAuthnRegistrationResult
	AssertionResult    ports.WebAuthnAssertionResult
	RawCredentialID    []byte
	Err                error
}

// StubIdentityProvider is a configurable iamspi.IdentityProvider fake for customer and staff OAuth tests.
type StubIdentityProvider struct {
	ProviderName        string
	ProviderDisplayName string
	IdentityPlane       iamspi.IdentityPlane
	Method              string
	CrossSitePost       bool
	AuthEmail           bool
	AutoLink            bool
	Origins             []string
	HintsFn             func(params map[string]string) map[string]string
	AuthURLFn           func(ctx context.Context, state, codeChallenge, nonce string) (string, error)
	ExchangeIdentity    iamspi.ExternalAuthIdentity
	ExchangeErr         error
}

// FakeOutboundMailJobArgs is a test-only jobs.JobArgs returned by FakeOutboundMailer.
type FakeOutboundMailJobArgs struct {
	MailKind string `json:"mail_kind"`
	DedupKey string `json:"dedup_key"`
}

// FakeOutboundMailer implements iamspi.OutboundMailer in memory for unit and integration tests.
type FakeOutboundMailer struct {
	mu                  sync.Mutex
	Err                 error
	ReturnNilArgs       bool
	authOTPs            []iamspi.AuthOTPMail
	emailChangeConfirms []iamspi.EmailChangeConfirmMail
	securityAlerts      []iamspi.SecurityAlertMail
	tenantInvitations   []iamspi.TenantInvitationMail
}

// FakeSignupAdmissionHook is a thread-safe configurable iamspi.SignupAdmissionHook for unit tests.
type FakeSignupAdmissionHook struct {
	mu                     sync.Mutex
	policyOverride         *public.AdmissionPolicy
	redirectPath           string
	approvedEmails         map[string]iamspi.TenantSignupPrepared
	validInviteCodes       map[string]uuid.UUID
	enqueuedEmails         []string
	enqueuedInputs         []iamspi.RestrictedSignupInput
	convertedEmails        []string
	erasedEmails           []string
	admissionTicket        string
	admissionTicketErr     error
	issuedAdmissionTickets []iamspi.AdmissionTicketInput
}

// NewFakeNegativeCache constructs an initialized FakeNegativeCache.
func NewFakeNegativeCache() *FakeNegativeCache {
	return &FakeNegativeCache{missing: make(map[string]bool)}
}

func (f *FakeNegativeCache) IsMissing(_ context.Context, key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missing[key] {
		f.hits++
		return true
	}
	return false
}

func (f *FakeNegativeCache) MarkMissing(_ context.Context, key string, _ time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missing == nil {
		f.missing = make(map[string]bool)
	}
	f.missing[key] = true
}

func (f *FakeNegativeCache) Hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

func (f *FakeWebAuthnProvider) BeginRegistration(public.User, []ports.Passkey, *uuid.UUID) (string, []byte, error) {
	return f.beginOutputs()
}

func (f *FakeWebAuthnProvider) FinishRegistration(public.User, []ports.Passkey, []byte, *uuid.UUID, string) (ports.WebAuthnRegistrationResult, error) {
	if f.Err != nil {
		return ports.WebAuthnRegistrationResult{}, f.Err
	}
	return f.RegistrationResult, nil
}

func (f *FakeWebAuthnProvider) BeginDiscoverableLogin() (string, []byte, error) {
	return f.beginOutputs()
}

func (f *FakeWebAuthnProvider) ParseAssertionRawID(string) ([]byte, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	return append([]byte(nil), f.RawCredentialID...), nil
}

func (f *FakeWebAuthnProvider) FinishDiscoverableLogin(public.User, []ports.Passkey, []byte, string) (ports.WebAuthnAssertionResult, error) {
	if f.Err != nil {
		return ports.WebAuthnAssertionResult{}, f.Err
	}
	return f.AssertionResult, nil
}

func (f *FakeWebAuthnProvider) BeginUserLogin(public.User, []ports.Passkey, *uuid.UUID) (string, []byte, error) {
	return f.beginOutputs()
}

func (f *FakeWebAuthnProvider) FinishUserLogin(public.User, []ports.Passkey, []byte, *uuid.UUID, string) (ports.WebAuthnAssertionResult, error) {
	if f.Err != nil {
		return ports.WebAuthnAssertionResult{}, f.Err
	}
	return f.AssertionResult, nil
}

func (f *FakeWebAuthnProvider) beginOutputs() (string, []byte, error) {
	if f.Err != nil {
		return "", nil, f.Err
	}
	opts := f.OptionsJSON
	if opts == "" {
		opts = "{}"
	}
	state := f.StateJSON
	if len(state) == 0 {
		state = []byte("{}")
	}
	return opts, append([]byte(nil), state...), nil
}

func (p *StubIdentityProvider) Name() string                { return p.ProviderName }
func (p *StubIdentityProvider) DisplayName() string         { return p.ProviderDisplayName }
func (p *StubIdentityProvider) Plane() iamspi.IdentityPlane { return p.IdentityPlane }

func (p *StubIdentityProvider) CallbackMethod() string {
	if p.Method != "" {
		return p.Method
	}
	return http.MethodGet
}

func (p *StubIdentityProvider) AllowsCrossSitePost() bool { return p.CrossSitePost }
func (p *StubIdentityProvider) AuthoritativeEmail() bool  { return p.AuthEmail }
func (p *StubIdentityProvider) AllowsAutoLink() bool      { return p.AutoLink }

func (p *StubIdentityProvider) AllowedAuthorizeOrigins() []string {
	if len(p.Origins) > 0 {
		return append([]string(nil), p.Origins...)
	}
	return []string{defaultAuthorizeOrigin}
}

func (p *StubIdentityProvider) ExtractCallbackHints(params map[string]string) map[string]string {
	if p.HintsFn != nil {
		return p.HintsFn(params)
	}
	return nil
}

func (p *StubIdentityProvider) AuthURL(ctx context.Context, state, codeChallenge, nonce string) (string, error) {
	if p.AuthURLFn != nil {
		return p.AuthURLFn(ctx, state, codeChallenge, nonce)
	}
	origin := defaultAuthorizeOrigin
	if len(p.Origins) > 0 && p.Origins[0] != "" {
		origin = p.Origins[0]
	}
	return origin + "/authorize?state=" + state, nil
}

func (p *StubIdentityProvider) Exchange(context.Context, string, string, string) (iamspi.ExternalAuthIdentity, error) {
	if p.ExchangeErr != nil {
		return iamspi.ExternalAuthIdentity{}, p.ExchangeErr
	}
	return p.ExchangeIdentity, nil
}

// Kind implements jobs.JobArgs.
func (FakeOutboundMailJobArgs) Kind() string { return "iam.test.outbound_mail" }

// InsertPolicy implements jobs.JobArgs.
func (FakeOutboundMailJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 1}
}

func (m *FakeOutboundMailer) PrepareAuthOTP(_ context.Context, mail iamspi.AuthOTPMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, err := m.batchItem("auth_otp", mail.DedupKey)
	if err != nil {
		return jobs.BatchItem{}, err
	}
	m.authOTPs = append(m.authOTPs, mail)
	return item, nil
}

func (m *FakeOutboundMailer) PrepareEmailChangeConfirm(_ context.Context, mail iamspi.EmailChangeConfirmMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, err := m.batchItem("email_change_confirm", mail.DedupKey)
	if err != nil {
		return jobs.BatchItem{}, err
	}
	m.emailChangeConfirms = append(m.emailChangeConfirms, mail)
	return item, nil
}

func (m *FakeOutboundMailer) PrepareSecurityAlert(_ context.Context, mail iamspi.SecurityAlertMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, err := m.batchItem("security_alert", mail.DedupKey)
	if err != nil {
		return jobs.BatchItem{}, err
	}
	m.securityAlerts = append(m.securityAlerts, mail)
	return item, nil
}

func (m *FakeOutboundMailer) PrepareTenantInvitation(_ context.Context, mail iamspi.TenantInvitationMail) (jobs.BatchItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, err := m.batchItem("tenant_invitation", mail.DedupKey)
	if err != nil {
		return jobs.BatchItem{}, err
	}
	m.tenantInvitations = append(m.tenantInvitations, mail)
	return item, nil
}

// AuthOTPs returns a snapshot of prepared AuthOTPMail payloads.
func (m *FakeOutboundMailer) AuthOTPs() []iamspi.AuthOTPMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]iamspi.AuthOTPMail(nil), m.authOTPs...)
}

// EmailChangeConfirms returns a snapshot of prepared EmailChangeConfirmMail payloads.
func (m *FakeOutboundMailer) EmailChangeConfirms() []iamspi.EmailChangeConfirmMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]iamspi.EmailChangeConfirmMail(nil), m.emailChangeConfirms...)
}

// SecurityAlerts returns a snapshot of prepared SecurityAlertMail payloads.
func (m *FakeOutboundMailer) SecurityAlerts() []iamspi.SecurityAlertMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]iamspi.SecurityAlertMail(nil), m.securityAlerts...)
}

// TenantInvitations returns a snapshot of prepared TenantInvitationMail payloads.
func (m *FakeOutboundMailer) TenantInvitations() []iamspi.TenantInvitationMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]iamspi.TenantInvitationMail(nil), m.tenantInvitations...)
}

func (m *FakeOutboundMailer) batchItem(kind, dedupKey string) (jobs.BatchItem, error) {
	if m.Err != nil {
		return jobs.BatchItem{}, m.Err
	}
	if m.ReturnNilArgs {
		return jobs.BatchItem{}, nil
	}
	return jobs.BatchItem{
		Args: FakeOutboundMailJobArgs{MailKind: kind, DedupKey: dedupKey},
	}, nil
}

// NewFakeSignupAdmissionHook constructs an initialized FakeSignupAdmissionHook.
func NewFakeSignupAdmissionHook() *FakeSignupAdmissionHook {
	return &FakeSignupAdmissionHook{
		redirectPath:     "/waitlist",
		approvedEmails:   make(map[string]iamspi.TenantSignupPrepared),
		validInviteCodes: make(map[string]uuid.UUID),
	}
}

// SetPolicyOverride sets or clears an admission policy override returned by EffectivePolicy / EffectivePolicyTx.
func (h *FakeSignupAdmissionHook) SetPolicyOverride(policy *public.AdmissionPolicy) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if policy == nil {
		h.policyOverride = nil
		return
	}
	cp := *policy
	h.policyOverride = &cp
}

// ApproveEmail marks normalizedEmail as pre-approved with optional fallback display name and locale.
func (h *FakeSignupAdmissionHook) ApproveEmail(normalizedEmail, fallbackName, fallbackLocale string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.approvedEmails[normalizedEmail] = iamspi.TenantSignupPrepared{
		FallbackDisplayName: fallbackName,
		FallbackLocale:      fallbackLocale,
	}
}

// SeedInviteCode registers code as a valid one-time signup invitation grant.
func (h *FakeSignupAdmissionHook) SeedInviteCode(code string, id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if id == uuid.Nil() {
		id = uuid.NewV7()
	}
	h.validInviteCodes[code] = id
}

// EnqueuedEmails returns all emails enqueued via DecideRestrictedSignupTx under waitlist_enabled.
func (h *FakeSignupAdmissionHook) EnqueuedEmails() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.enqueuedEmails...)
}

// EnqueuedInputs returns all RestrictedSignupInput payloads recorded via DecideRestrictedSignupTx under waitlist_enabled.
func (h *FakeSignupAdmissionHook) EnqueuedInputs() []iamspi.RestrictedSignupInput {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]iamspi.RestrictedSignupInput(nil), h.enqueuedInputs...)
}

// SetAdmissionTicket configures the raw ticket (and optional error) returned by IssueAdmissionTicket.
func (h *FakeSignupAdmissionHook) SetAdmissionTicket(ticket string, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.admissionTicket = ticket
	h.admissionTicketErr = err
}

// IssuedAdmissionTickets returns all AdmissionTicketInput payloads passed to IssueAdmissionTicket.
func (h *FakeSignupAdmissionHook) IssuedAdmissionTickets() []iamspi.AdmissionTicketInput {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]iamspi.AdmissionTicketInput(nil), h.issuedAdmissionTickets...)
}

// ConvertedEmails returns all emails finalized via FinalizeSignupInTenantTx.
func (h *FakeSignupAdmissionHook) ConvertedEmails() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.convertedEmails...)
}

// ErasedEmails returns all emails erased via EraseCustomerAdmissionTx.
func (h *FakeSignupAdmissionHook) ErasedEmails() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.erasedEmails...)
}

func (h *FakeSignupAdmissionHook) EffectivePolicy(_ context.Context, fallback public.AdmissionPolicy) public.AdmissionPolicy {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.policyOverride != nil {
		return *h.policyOverride
	}
	return fallback
}

func (h *FakeSignupAdmissionHook) RestrictedSignupRedirectPath(defaultPath string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.redirectPath != "" {
		return h.redirectPath
	}
	return defaultPath
}

func (h *FakeSignupAdmissionHook) EffectivePolicyTx(ctx context.Context, _ db.GlobalReader, fallback public.AdmissionPolicy) (public.AdmissionPolicy, error) {
	return h.EffectivePolicy(ctx, fallback), nil
}

func (h *FakeSignupAdmissionHook) HasRestrictedSignupGrantTx(_ context.Context, _ db.GlobalTx, normalizedEmail, signupInviteCode string, _ time.Time) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.approvedEmails[normalizedEmail]; ok {
		return true, nil
	}
	if signupInviteCode != "" {
		_, ok := h.validInviteCodes[signupInviteCode]
		return ok, nil
	}
	return false, nil
}

func (h *FakeSignupAdmissionHook) ValidateSignupInviteForKnownEmailTx(_ context.Context, _ db.GlobalTx, _, signupInviteCode string, _ time.Time) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.validInviteCodes[signupInviteCode]
	return ok, nil
}

func (h *FakeSignupAdmissionHook) DecideRestrictedSignupTx(_ context.Context, _ db.GlobalTx, in iamspi.RestrictedSignupInput) (iamspi.RestrictedSignupDecision, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.approvedEmails[in.EmailNormalized]; ok {
		return iamspi.RestrictedSignupDecision{Allowed: true}, nil
	}
	if in.SignupInviteCode != "" {
		id, ok := h.validInviteCodes[in.SignupInviteCode]
		if !ok {
			return iamspi.RestrictedSignupDecision{}, apperr.FieldError(public.CodeSignupInvitationInvalid, "invalid or expired signup invitation code", "signup_invite_code", apperr.ViolationNotAllowed, "invalid or expired signup invitation code")
		}
		return iamspi.RestrictedSignupDecision{Allowed: true, GrantID: id}, nil
	}
	if in.TenantInvitationMatched && !in.Policy.AllowTenantInviteSignup {
		return iamspi.RestrictedSignupDecision{}, apperr.New(apperr.KindPrecondition, public.CodeTenantInviteSignupDisabled, "tenant invitations cannot register new accounts right now")
	}
	if in.Policy.WaitlistEnabled {
		h.enqueuedEmails = append(h.enqueuedEmails, in.EmailNormalized)
		h.enqueuedInputs = append(h.enqueuedInputs, in)
		return iamspi.RestrictedSignupDecision{Outcome: public.AuthOutcomeWaitlistRequired}, nil
	}
	return iamspi.RestrictedSignupDecision{Outcome: public.AuthOutcomeInviteRequired}, nil
}

func (h *FakeSignupAdmissionHook) PrepareSignupInTenantTx(_ context.Context, _ db.Tx, in iamspi.TenantSignupPrepareInput) (iamspi.TenantSignupPrepared, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	prep, approved := h.approvedEmails[in.EmailNormalized]
	if !in.GrantRequired || approved {
		return prep, nil
	}
	if in.GrantID != uuid.Nil() && in.SignupInviteCode != "" {
		if id, ok := h.validInviteCodes[in.SignupInviteCode]; ok && id == in.GrantID {
			delete(h.validInviteCodes, in.SignupInviteCode)
			return prep, nil
		}
	}
	return iamspi.TenantSignupPrepared{}, iamspi.ErrSignupAdmissionChanged
}

func (h *FakeSignupAdmissionHook) FinalizeSignupInTenantTx(_ context.Context, _ db.Tx, emailNormalized string, _ time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.convertedEmails = append(h.convertedEmails, emailNormalized)
	return nil
}

func (h *FakeSignupAdmissionHook) EraseCustomerAdmissionTx(_ context.Context, _ db.GlobalTx, _ public.UserID, emailNormalized string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.approvedEmails, emailNormalized)
	h.erasedEmails = append(h.erasedEmails, emailNormalized)
	return nil
}

// IssueAdmissionTicket records the verified admission ticket request and returns the configured ticket.
func (h *FakeSignupAdmissionHook) IssueAdmissionTicket(_ context.Context, in iamspi.AdmissionTicketInput) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.issuedAdmissionTickets = append(h.issuedAdmissionTickets, in)
	if h.admissionTicketErr != nil {
		return "", h.admissionTicketErr
	}
	if in.Outcome != public.AuthOutcomeWaitlistRequired {
		return "", nil
	}
	return h.admissionTicket, nil
}

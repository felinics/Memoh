package iamtest

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const defaultAuthorizeOrigin = "https://idp.example.com"

var (
	_ shared.NegativeCache           = (*FakeNegativeCache)(nil)
	_ iamspi.IdentityProvider        = (*StubIdentityProvider)(nil)
	_ iamspi.OutboundMailer          = (*FakeOutboundMailer)(nil)
	_ iamspi.SignupAdmissionProvider = (*FakeSignupAdmissionProvider)(nil)
)

// FakeNegativeCache is a thread-safe in-memory NegativeCache tracking cache hits.
type FakeNegativeCache struct {
	mu      sync.Mutex
	missing map[string]bool
	hits    int
}

// FakeWebAuthnProvider stubs passkey ceremonies in unit and integration tests without nil-interface panics.
type FakeWebAuthnProvider struct {
	OptionsJSON        string
	StateJSON          []byte
	RegistrationResult domain.WebAuthnRegistrationResult
	AssertionResult    domain.WebAuthnAssertionResult
	RawCredentialID    []byte
	Err                error
}

// StubIdentityProvider is a configurable iamspi.IdentityProvider fake for customer OAuth tests.
type StubIdentityProvider struct {
	ProviderName        string
	ProviderDisplayName string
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

type fakeOutboundMailJobArgs struct {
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

// FakeSignupAdmissionProvider is a thread-safe configurable iamspi.SignupAdmissionProvider for unit tests.
type FakeSignupAdmissionProvider struct {
	mu                     sync.Mutex
	policyOverride         *public.AdmissionPolicy
	approvedEmails         map[string]iamspi.SignupAdmissionProfile
	validInviteCodes       map[string]uuid.UUID
	enqueuedEmails         []string
	enqueuedInputs         []iamspi.RestrictedSignupInput
	convertedEmails        []string
	erasedEmails           []string
	admissionTicket        string
	admissionTicketTTL     time.Duration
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

func (f *FakeWebAuthnProvider) BeginRegistration(public.User, []domain.Passkey, *uuid.UUID) (string, []byte, error) {
	return f.beginOutputs()
}

func (f *FakeWebAuthnProvider) FinishRegistration(public.User, []domain.Passkey, []byte, *uuid.UUID, string) (domain.WebAuthnRegistrationResult, error) {
	if f.Err != nil {
		return domain.WebAuthnRegistrationResult{}, f.Err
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

func (f *FakeWebAuthnProvider) FinishDiscoverableLogin(public.User, []domain.Passkey, []byte, string) (domain.WebAuthnAssertionResult, error) {
	if f.Err != nil {
		return domain.WebAuthnAssertionResult{}, f.Err
	}
	return f.AssertionResult, nil
}

func (f *FakeWebAuthnProvider) BeginUserLogin(public.User, []domain.Passkey, *uuid.UUID) (string, []byte, error) {
	return f.beginOutputs()
}

func (f *FakeWebAuthnProvider) FinishUserLogin(public.User, []domain.Passkey, []byte, *uuid.UUID, string) (domain.WebAuthnAssertionResult, error) {
	if f.Err != nil {
		return domain.WebAuthnAssertionResult{}, f.Err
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

func (p *StubIdentityProvider) Name() string        { return p.ProviderName }
func (p *StubIdentityProvider) DisplayName() string { return p.ProviderDisplayName }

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

func (fakeOutboundMailJobArgs) Kind() string { return "iam.test.outbound_mail" }

func (fakeOutboundMailJobArgs) InsertPolicy() jobs.InsertOpts {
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
		Args: fakeOutboundMailJobArgs{MailKind: kind, DedupKey: dedupKey},
	}, nil
}

// NewFakeSignupAdmissionProvider constructs an initialized FakeSignupAdmissionProvider.
func NewFakeSignupAdmissionProvider() *FakeSignupAdmissionProvider {
	return &FakeSignupAdmissionProvider{
		approvedEmails:   make(map[string]iamspi.SignupAdmissionProfile),
		validInviteCodes: make(map[string]uuid.UUID),
	}
}

// SetPolicyOverride sets or clears an admission policy override returned by EffectivePolicy / EffectivePolicyTx.
func (h *FakeSignupAdmissionProvider) SetPolicyOverride(policy *public.AdmissionPolicy) {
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
func (h *FakeSignupAdmissionProvider) ApproveEmail(normalizedEmail, fallbackName, fallbackLocale string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.approvedEmails[normalizedEmail] = iamspi.SignupAdmissionProfile{
		FallbackDisplayName: fallbackName,
		FallbackLocale:      fallbackLocale,
	}
}

// SeedInviteCode registers code as a valid one-time signup invitation grant.
func (h *FakeSignupAdmissionProvider) SeedInviteCode(code string, id uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if id == uuid.Nil() {
		id = uuid.NewV7()
	}
	h.validInviteCodes[code] = id
}

// EnqueuedEmails returns all emails enqueued via DecideRestrictedSignupTx under waitlist_enabled.
func (h *FakeSignupAdmissionProvider) EnqueuedEmails() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.enqueuedEmails...)
}

// EnqueuedInputs returns all RestrictedSignupInput payloads recorded via DecideRestrictedSignupTx under waitlist_enabled.
func (h *FakeSignupAdmissionProvider) EnqueuedInputs() []iamspi.RestrictedSignupInput {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]iamspi.RestrictedSignupInput(nil), h.enqueuedInputs...)
}

// SetAdmissionTicket configures the raw ticket (and optional error) returned by IssueAdmissionTicket.
func (h *FakeSignupAdmissionProvider) SetAdmissionTicket(ticket string, err error) {
	h.SetAdmissionTicketWithTTL(ticket, 0, err)
}

// SetAdmissionTicketWithTTL configures the raw ticket, lifetime, and optional error returned by IssueAdmissionTicket.
func (h *FakeSignupAdmissionProvider) SetAdmissionTicketWithTTL(ticket string, ttl time.Duration, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.admissionTicket = ticket
	h.admissionTicketTTL = ttl
	h.admissionTicketErr = err
}

// IssuedAdmissionTickets returns all AdmissionTicketInput payloads passed to IssueAdmissionTicket.
func (h *FakeSignupAdmissionProvider) IssuedAdmissionTickets() []iamspi.AdmissionTicketInput {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]iamspi.AdmissionTicketInput(nil), h.issuedAdmissionTickets...)
}

// ConvertedEmails returns all emails converted via ConsumeSignupAdmissionTx.
func (h *FakeSignupAdmissionProvider) ConvertedEmails() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.convertedEmails...)
}

// ErasedEmails returns all emails erased via EraseCustomerAdmissionTx.
func (h *FakeSignupAdmissionProvider) ErasedEmails() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.erasedEmails...)
}

func (h *FakeSignupAdmissionProvider) EffectivePolicy(_ context.Context, fallback public.AdmissionPolicy) public.AdmissionPolicy {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.policyOverride != nil {
		return *h.policyOverride
	}
	return fallback
}

func (h *FakeSignupAdmissionProvider) EffectivePolicyTx(ctx context.Context, _ db.GlobalReader, fallback public.AdmissionPolicy) (public.AdmissionPolicy, error) {
	return h.EffectivePolicy(ctx, fallback), nil
}

func (h *FakeSignupAdmissionProvider) CheckSignupGrantTx(_ context.Context, _ db.WriteTx, in iamspi.SignupGrantCheckInput) (iamspi.SignupGrantCheck, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out iamspi.SignupGrantCheck
	if in.SignupInviteCode != "" {
		_, out.InviteCodeValid = h.validInviteCodes[in.SignupInviteCode]
	}
	_, out.Preapproved = h.approvedEmails[in.EmailNormalized]
	return out, nil
}

func (h *FakeSignupAdmissionProvider) DecideRestrictedSignupTx(_ context.Context, _ db.WriteTx, in iamspi.RestrictedSignupInput) (iamspi.RestrictedSignupDecision, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if in.SignupInviteCode != "" {
		id, ok := h.validInviteCodes[in.SignupInviteCode]
		if !ok {
			return iamspi.RestrictedSignupDecision{}, apperr.FieldError(public.CodeSignupInvitationInvalid, "invalid or expired signup invitation code", "signup_invite_code", apperr.ViolationNotAllowed, "invalid or expired signup invitation code")
		}
		return iamspi.RestrictedSignupDecision{Allowed: true, GrantID: id}, nil
	}
	if profile, ok := h.approvedEmails[in.EmailNormalized]; ok {
		return iamspi.RestrictedSignupDecision{Allowed: true, FallbackDisplayName: profile.FallbackDisplayName}, nil
	}
	if in.AllowWaitlistEnqueue {
		h.enqueuedEmails = append(h.enqueuedEmails, in.EmailNormalized)
		h.enqueuedInputs = append(h.enqueuedInputs, in)
		return iamspi.RestrictedSignupDecision{Outcome: public.AuthOutcomeWaitlistRequired}, nil
	}
	return iamspi.RestrictedSignupDecision{Outcome: public.AuthOutcomeInviteRequired}, nil
}

func (h *FakeSignupAdmissionProvider) ConsumeSignupAdmissionTx(_ context.Context, _ db.WriteTx, in iamspi.SignupConsumeInput) (iamspi.SignupAdmissionProfile, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	profile, approved := h.approvedEmails[in.EmailNormalized]
	if in.GrantRequired && !approved {
		if in.GrantID == uuid.Nil() || in.SignupInviteCode == "" {
			return iamspi.SignupAdmissionProfile{}, iamspi.ErrSignupAdmissionChanged
		}
		id, ok := h.validInviteCodes[in.SignupInviteCode]
		if !ok || id != in.GrantID {
			return iamspi.SignupAdmissionProfile{}, iamspi.ErrSignupAdmissionChanged
		}
		delete(h.validInviteCodes, in.SignupInviteCode)
	}
	if !slices.Contains(h.convertedEmails, in.EmailNormalized) {
		h.convertedEmails = append(h.convertedEmails, in.EmailNormalized)
	}
	return profile, nil
}

func (h *FakeSignupAdmissionProvider) EraseCustomerAdmissionTx(_ context.Context, _ db.GlobalTx, _ public.UserID, emailNormalized string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.approvedEmails, emailNormalized)
	h.erasedEmails = append(h.erasedEmails, emailNormalized)
	return nil
}

// IssueAdmissionTicket records the verified admission ticket request and returns the configured ticket and TTL.
func (h *FakeSignupAdmissionProvider) IssueAdmissionTicket(_ context.Context, in iamspi.AdmissionTicketInput) (iamspi.IssuedAdmissionTicket, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.issuedAdmissionTickets = append(h.issuedAdmissionTickets, in)
	if h.admissionTicketErr != nil {
		return iamspi.IssuedAdmissionTicket{}, h.admissionTicketErr
	}
	if in.Outcome != public.AuthOutcomeWaitlistRequired {
		return iamspi.IssuedAdmissionTicket{}, nil
	}
	return iamspi.IssuedAdmissionTicket{
		Token: h.admissionTicket,
		TTL:   h.admissionTicketTTL,
	}, nil
}

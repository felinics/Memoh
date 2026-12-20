package harness

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

const (
	capturedMailJobKind = "test.iam_mail.capture"
	capturedMailKeyID   = "test-v1"
	capturedMailTimeout = 10 * time.Second

	// MailKindAuthOTP identifies a captured authentication or step-up OTP mail.
	MailKindAuthOTP MailKind = "auth_otp"
	// MailKindEmailChangeConfirm identifies a captured email change verification mail.
	MailKindEmailChangeConfirm MailKind = "email_change_confirm"
	// MailKindSecurityAlert identifies a captured account security alert mail.
	MailKindSecurityAlert MailKind = "security_alert"
	// MailKindTenantInvitation identifies a captured tenant invitation mail.
	MailKindTenantInvitation MailKind = "tenant_invitation"
)

var _ iamspi.OutboundMailer = (*MemoryMailer)(nil)

// MailKind classifies a captured IAM transactional mail intent in MemoryMailer.
type MailKind string

// CapturedMail holds the decoded IAM transactional mail intent delivered through River
// to MemoryMailer in test stacks.
type CapturedMail struct {
	Kind           MailKind                 `json:"kind"`
	DedupKey       string                   `json:"dedup_key"`
	ToEmail        string                   `json:"to_email"`
	Locale         string                   `json:"locale"`
	ExpiresAt      time.Time                `json:"expires_at,omitzero"`
	Code           string                   `json:"code,omitempty"`
	ValidMinutes   int                      `json:"valid_minutes,omitzero"`
	VerifyCode     string                   `json:"verify_code,omitempty"`
	NewEmailMasked string                   `json:"new_email_masked,omitempty"`
	CancelURL      string                   `json:"cancel_url,omitempty"`
	AlertKind      iampub.SecurityAlertKind `json:"alert_kind,omitempty"`
	Provider       string                   `json:"provider,omitempty"`
	OccurredAtUTC  string                   `json:"occurred_at_utc,omitempty"`
	TenantName     string                   `json:"tenant_name,omitempty"`
	InviterName    string                   `json:"inviter_name,omitempty"`
	ActionPath     string                   `json:"action_path,omitempty"`
	ScopeTenantID  uuid.UUID                `json:"scope_tenant_id,omitzero"`
}

type capturedMailJobArgs struct {
	DedupKey string                    `json:"dedup_key"`
	Envelope jobs.Sealed[CapturedMail] `json:"envelope"`
}

// MemoryMailer implements iam/spi.OutboundMailer for tests by sealing mail intents
// into transactional River jobs and capturing decoded payloads when the worker runs.
type MemoryMailer struct {
	keyring *crypto.Keyring

	mu       sync.Mutex
	captured []CapturedMail
}

func (capturedMailJobArgs) Kind() string { return capturedMailJobKind }

func (capturedMailJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       jobs.QueueDefault,
		MaxAttempts: 1,
	}
}

// NewMemoryMailer constructs a test-only MemoryMailer with an ephemeral in-memory encryption keyring.
func NewMemoryMailer() *MemoryMailer {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(fmt.Sprintf("harness: generate ephemeral MemoryMailer key: %v", err))
	}
	kr, err := crypto.NewKeyring(capturedMailKeyID, key, nil)
	if err != nil {
		panic(fmt.Sprintf("harness: build MemoryMailer keyring: %v", err))
	}
	return &MemoryMailer{keyring: kr}
}

// RegisterWorker registers the test-only River task that unseals and records IAM mail jobs.
func (m *MemoryMailer) RegisterWorker(reg *jobs.Registry) {
	jobs.RegisterTask(reg, jobs.TaskSpec[capturedMailJobArgs]{
		Timeout: capturedMailTimeout,
		Recovery: jobs.Recovery{
			Kind:   jobs.RecoveryDisposable,
			Reason: "test-only in-memory IAM mail capture does not require sweeper recovery",
		},
		Handle: func(_ context.Context, job jobs.Job[capturedMailJobArgs]) error {
			mail, err := job.Args.Envelope.Open(m.keyring, job.Args.DedupKey)
			if err != nil {
				return fmt.Errorf("harness: open captured mail job: %w", err)
			}
			m.mu.Lock()
			m.captured = append(m.captured, mail)
			m.mu.Unlock()
			return nil
		},
	})
}

// PrepareAuthOTP seals an AuthOTPMail intent into a transactional River batch item.
func (m *MemoryMailer) PrepareAuthOTP(_ context.Context, mail iamspi.AuthOTPMail) (jobs.BatchItem, error) {
	return m.sealItem(CapturedMail{
		Kind:         MailKindAuthOTP,
		DedupKey:     mail.DedupKey,
		ToEmail:      mail.ToEmail,
		Locale:       mail.Locale,
		ExpiresAt:    mail.ExpiresAt,
		Code:         mail.Code.Reveal(),
		ValidMinutes: mail.ValidMinutes,
	})
}

// PrepareEmailChangeConfirm seals an EmailChangeConfirmMail intent into a transactional River batch item.
func (m *MemoryMailer) PrepareEmailChangeConfirm(_ context.Context, mail iamspi.EmailChangeConfirmMail) (jobs.BatchItem, error) {
	return m.sealItem(CapturedMail{
		Kind:           MailKindEmailChangeConfirm,
		DedupKey:       mail.DedupKey,
		ToEmail:        mail.ToEmail,
		Locale:         mail.Locale,
		ExpiresAt:      mail.ExpiresAt,
		VerifyCode:     mail.VerifyCode.Reveal(),
		NewEmailMasked: mail.NewEmailMasked,
		ValidMinutes:   mail.ValidMinutes,
	})
}

// PrepareSecurityAlert seals a SecurityAlertMail intent into a transactional River batch item.
func (m *MemoryMailer) PrepareSecurityAlert(_ context.Context, mail iamspi.SecurityAlertMail) (jobs.BatchItem, error) {
	return m.sealItem(CapturedMail{
		Kind:           MailKindSecurityAlert,
		DedupKey:       mail.DedupKey,
		ToEmail:        mail.ToEmail,
		Locale:         mail.Locale,
		ExpiresAt:      mail.ExpiresAt,
		AlertKind:      mail.AlertKind,
		Provider:       mail.Provider,
		NewEmailMasked: mail.NewEmailMasked,
		OccurredAtUTC:  mail.OccurredAtUTC,
		CancelURL:      mail.CancelURL.Reveal(),
	})
}

// PrepareTenantInvitation seals a TenantInvitationMail intent into a transactional River batch item.
func (m *MemoryMailer) PrepareTenantInvitation(_ context.Context, mail iamspi.TenantInvitationMail) (jobs.BatchItem, error) {
	return m.sealItem(CapturedMail{
		Kind:          MailKindTenantInvitation,
		DedupKey:      mail.DedupKey,
		ToEmail:       mail.ToEmail,
		Locale:        mail.Locale,
		TenantName:    mail.TenantName,
		InviterName:   mail.InviterName,
		ActionPath:    mail.ActionPath.Reveal(),
		ScopeTenantID: mail.ScopeTenantID,
	})
}

// Count returns the total number of mails captured so far.
func (m *MemoryMailer) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.captured)
}

// Snapshot returns a copy of all mails captured so far in delivery order.
func (m *MemoryMailer) Snapshot() []CapturedMail {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CapturedMail, len(m.captured))
	copy(out, m.captured)
	return out
}

// Wait polls until a captured mail at index >= after satisfies match, failing the test on timeout.
func (m *MemoryMailer) Wait(t *testing.T, after int, desc string, match func(CapturedMail) bool) CapturedMail {
	t.Helper()
	var found CapturedMail
	Eventually(t, desc, func() bool {
		all := m.Snapshot()
		for i := after; i < len(all); i++ {
			if match(all[i]) {
				found = all[i]
				return true
			}
		}
		return false
	})
	return found
}

// WaitAuthOTP waits for a captured auth or step-up OTP mail addressed to email at index >= after.
func (m *MemoryMailer) WaitAuthOTP(t *testing.T, after int, email string) CapturedMail {
	t.Helper()
	return m.Wait(t, after, "auth OTP mail to "+email, func(c CapturedMail) bool {
		return c.Kind == MailKindAuthOTP && strings.EqualFold(c.ToEmail, email) && c.Code != ""
	})
}

// WaitEmailChangeConfirm waits for a captured email-change verification mail addressed to email at index >= after.
func (m *MemoryMailer) WaitEmailChangeConfirm(t *testing.T, after int, email string) CapturedMail {
	t.Helper()
	return m.Wait(t, after, "email-change confirm mail to "+email, func(c CapturedMail) bool {
		return c.Kind == MailKindEmailChangeConfirm && strings.EqualFold(c.ToEmail, email) && c.VerifyCode != ""
	})
}

// WaitSecurityAlert waits for a captured direct security alert mail matching email and optional kind at index >= after.
func (m *MemoryMailer) WaitSecurityAlert(t *testing.T, after int, email string, kind iampub.SecurityAlertKind) CapturedMail {
	t.Helper()
	return m.Wait(t, after, fmt.Sprintf("security alert mail (%s) to %s", kind, email), func(c CapturedMail) bool {
		if c.Kind != MailKindSecurityAlert || !strings.EqualFold(c.ToEmail, email) {
			return false
		}
		return kind == "" || c.AlertKind == kind
	})
}

// WaitTenantInvitation waits for a captured tenant invitation mail addressed to email at index >= after.
func (m *MemoryMailer) WaitTenantInvitation(t *testing.T, after int, email string) CapturedMail {
	t.Helper()
	return m.Wait(t, after, "tenant invitation mail to "+email, func(c CapturedMail) bool {
		return c.Kind == MailKindTenantInvitation && strings.EqualFold(c.ToEmail, email) && c.ActionPath != ""
	})
}

func (m *MemoryMailer) sealItem(mail CapturedMail) (jobs.BatchItem, error) {
	env, err := jobs.Seal(m.keyring, mail, mail.DedupKey)
	if err != nil {
		return jobs.BatchItem{}, fmt.Errorf("harness: seal captured mail: %w", err)
	}
	return jobs.BatchItem{
		Args: capturedMailJobArgs{
			DedupKey: mail.DedupKey,
			Envelope: env,
		},
	}, nil
}

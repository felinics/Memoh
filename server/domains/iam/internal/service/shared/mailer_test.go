package shared_test

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

func TestOutboundMailerFailSafeWhenNilOrMissingJobsAndNeverLogsSecrets(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tx := dbtest.FakeWriteTx()

	// 1. Nil receiver and partially wired mailers report accurate readiness and fail closed.
	var nilMailer *shared.OutboundMailer
	if nilMailer.Configured() || nilMailer.CanEnqueue() {
		t.Fatal("nil OutboundMailer must report Configured=false and CanEnqueue=false")
	}
	nilMailer.LogUnavailable(t.Context(), "nil_op") // must not panic

	var warnBuf bytes.Buffer
	warnLogger := slog.New(slog.NewJSONHandler(&warnBuf, nil))
	unwired := shared.NewOutboundMailer(nil, jobstest.NewFakeEnqueuer(jobs.NewRegistry()), warnLogger)
	if unwired.Configured() || unwired.CanEnqueue() {
		t.Fatal("mailer with nil adapter must report Configured=false and CanEnqueue=false")
	}
	err := unwired.EnqueueAuthOTPTx(t.Context(), tx, "send_email_otp", iamspi.AuthOTPMail{
		DedupKey: "otp:1", ToEmail: "secret@example.com", Code: crypto.NewBearer("987654"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)
	if !strings.Contains(warnBuf.String(), `"msg":"outbound_mailer_unavailable"`) ||
		strings.Contains(warnBuf.String(), "secret@example.com") ||
		strings.Contains(warnBuf.String(), "987654") {
		t.Fatalf("unexpected unavailable warning log: %s", warnBuf.String())
	}

	// Mailer adapter without jobs.Enqueuer reports Configured=true (capability) but CanEnqueue=false (runtime safety).
	adapterOnly := shared.NewOutboundMailer(&iamtest.FakeOutboundMailer{}, nil, warnLogger)
	if !adapterOnly.Configured() || adapterOnly.CanEnqueue() {
		t.Fatalf("adapterOnly Configured=%v CanEnqueue=%v, want true/false", adapterOnly.Configured(), adapterOnly.CanEnqueue())
	}
	err = adapterOnly.EnqueueTeamInvitationTx(t.Context(), tx, "create_team_invitation", iamspi.TeamInvitationMail{
		DedupKey: "inv:1", ToEmail: "guest@example.com", ScopeTeamID: uuid.NewV7(), ActionPath: crypto.NewBearer("/teams/invites/secret-tok"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeEmailDeliveryUnavailable)

	// 2. Adapter returning nil BatchItem.Args fails closed and never enqueues a broken job.
	nilArgsEnq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	nilArgsMailer := shared.NewOutboundMailer(&iamtest.FakeOutboundMailer{ReturnNilArgs: true}, nilArgsEnq, warnLogger)
	err = nilArgsMailer.EnqueueAuthOTPTx(t.Context(), tx, "send_email_otp", iamspi.AuthOTPMail{
		DedupKey: "otp:nil", ToEmail: "nil@example.com", Code: crypto.NewBearer("111222"),
	})
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
	if nilArgsEnq.InsertTxCalls != 0 {
		t.Fatalf("expected 0 InsertTx calls when BatchItem.Args is nil, got %d", nilArgsEnq.InsertTxCalls)
	}

	// 3. Prepare error propagates without calling InsertTx.
	prepBoom := errors.New("encrypt payload failed")
	errEnq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	errMailer := shared.NewOutboundMailer(&iamtest.FakeOutboundMailer{Err: prepBoom}, errEnq, warnLogger)
	if gotErr := errMailer.EnqueueSecurityAlertTx(t.Context(), tx, "confirm_email_change", iamspi.SecurityAlertMail{
		DedupKey: "sec:err", ToEmail: "old@example.com", AlertKind: public.SecurityAlertEmailChanged, ExpiresAt: now.Add(time.Hour),
	}); !errors.Is(gotErr, prepBoom) {
		t.Fatalf("expected prepare error %v, got %v", prepBoom, gotErr)
	}
	if errEnq.InsertTxCalls != 0 {
		t.Fatalf("expected 0 InsertTx calls when Prepare fails, got %d", errEnq.InsertTxCalls)
	}
}

func TestOutboundMailerTransactionalBatchEnqueueAndSecurityAlertWithoutMailer(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tx := dbtest.FakeWriteTx()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	fake := &iamtest.FakeOutboundMailer{}
	enq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())
	mailer := shared.NewOutboundMailer(fake, enq, logger)

	// Single OTP enqueue -> 1 InsertTx call.
	if err := mailer.EnqueueAuthOTPTx(t.Context(), tx, "send_email_otp", iamspi.AuthOTPMail{
		DedupKey: "iam.otp:1", ToEmail: "alice@example.com", Locale: "en-US",
		ExpiresAt: now.Add(10 * time.Minute), Code: crypto.NewBearer("482910"), ValidMinutes: 10,
	}); err != nil {
		t.Fatalf("EnqueueAuthOTPTx failed: %v", err)
	}

	// Email-change bundle (double confirmation) -> single InsertManyTx call with 2 items.
	oldConfirm := iamspi.EmailChangeConfirmMail{
		DedupKey: "iam.email_change:1:old", ToEmail: "alice@example.com", Locale: "en-US",
		NewEmailMasked: "n***@example.net", ExpiresAt: now.Add(15 * time.Minute),
		VerifyCode: crypto.NewBearer("654321"), CancelURL: crypto.NewBearer("https://api.example.com/cancel#secret-cancel-token"), ValidMinutes: 15,
	}
	if err := mailer.EnqueueEmailChangeBundleTx(t.Context(), tx, "begin_email_change", iamspi.EmailChangeConfirmMail{
		DedupKey: "iam.email_change:1:new", ToEmail: "new@example.net", Locale: "en-US",
		NewEmailMasked: "n***@example.net", ExpiresAt: now.Add(15 * time.Minute),
		VerifyCode: crypto.NewBearer("123456"), ValidMinutes: 15,
	}, &oldConfirm, nil); err != nil {
		t.Fatalf("EnqueueEmailChangeBundleTx(double) failed: %v", err)
	}

	// Email-change bundle (strong AAL2 with old security alert) -> single InsertManyTx call with 2 items.
	oldAlert := iamspi.SecurityAlertMail{
		DedupKey: "iam.email_change:2:old", ToEmail: "alice@example.com", Locale: "en-US",
		AlertKind: public.SecurityAlertEmailChangeRequested, NewEmailMasked: "n***@example.net",
		OccurredAtUTC: now.Format(time.RFC3339), ExpiresAt: now.Add(15 * time.Minute),
		CancelURL: crypto.NewBearer("https://api.example.com/cancel#secret-cancel-2"),
	}
	if err := mailer.EnqueueEmailChangeBundleTx(t.Context(), tx, "begin_email_change", iamspi.EmailChangeConfirmMail{
		DedupKey: "iam.email_change:2:new", ToEmail: "new2@example.net", Locale: "en-US",
		NewEmailMasked: "n***@example.net", ExpiresAt: now.Add(15 * time.Minute),
		VerifyCode: crypto.NewBearer("777888"), ValidMinutes: 15,
	}, nil, &oldAlert); err != nil {
		t.Fatalf("EnqueueEmailChangeBundleTx(strong) failed: %v", err)
	}

	if enq.InsertTxCalls != 3 || len(enq.Enqueued()) != 5 {
		t.Fatalf("expected 3 transactional insert calls with 5 total jobs, got calls=%d jobs=%d", enq.InsertTxCalls, len(enq.Enqueued()))
	}

	// Verify structured logs NEVER leak emails, codes, or bearer tokens.
	logs := logBuf.String()
	for _, secret := range []string{"alice@example.com", "new@example.net", "482910", "654321", "123456", "777888", "secret-cancel-token", "secret-cancel-2"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("outbound mailer log leaked sensitive value %q: %s", secret, logs)
		}
	}

	// SecurityRecorder.EmitFactorAlert emits pure SecurityAlertV1 without requiring any Mailer.
	st := iamtest.NewMemStore()
	pub := &eventstest.FakePublisher{}
	rec := shared.NewSecurityRecorder(st.SecurityEvents, pub, nil, nil, shared.NewClock(func() time.Time { return now }))
	user := iamtest.NewTestUser()
	globalTx := dbtest.FakeGlobalTx()
	if err := rec.EmitFactorAlert(t.Context(), globalTx, user, shared.AuditTOTPEnable, shared.AuditTargetTOTPFactor, user.ID.String(), public.SecurityAlertTOTPEnabled, "", "", now); err != nil {
		t.Fatalf("EmitFactorAlert without mailer failed: %v", err)
	}
	if evts := st.SecurityEvents.Events(); len(evts) != 1 || evts[0].TargetID != user.ID.String() {
		t.Fatalf("unexpected security event target_id: %+v", evts)
	}
	if len(pub.Events) != 1 || pub.Events[0].Type != public.EventSecurityAlertV1 {
		t.Fatalf("expected 1 SecurityAlertV1 event, got %+v", pub.Events)
	}
	alert, ok := pub.Events[0].Data.(public.SecurityAlertV1)
	if !ok || alert.AlertKind != public.SecurityAlertTOTPEnabled || alert.UserID != user.ID.UUID() {
		t.Fatalf("unexpected SecurityAlertV1 payload: %#v", pub.Events[0].Data)
	}
}

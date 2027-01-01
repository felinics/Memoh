package pairing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	PortalNewSession   = "new_session"
	PortalReuseSession = "reuse_session"
)

type PortalExchange struct {
	Token, CodeChallenge, WorkspaceName                          string
	OwnerScope                                                   domain.OwnerScope
	AttemptID                                                    uuid.UUID
	PollProofSHA256                                              []byte
	Hostname, DeviceName, Platform, Arch, Workdir, ClientVersion string
	SessionMode                                                  string
	ReuseSessionID, OldWorkspaceID, OldCredentialID              string
	OldAccessRevision, ContextGeneration                         *int64
}

func portalFingerprint(env, scope string, snapshot store.PortalSnapshot) string {
	return portalenrollment.Fingerprint(portalenrollment.SASInput{
		Environment: env, TenantID: iampub.TenantIDFromUUID(snapshot.TenantID).String(),
		EnrollmentID: domain.EnrollmentIDFromUUID(snapshot.EnrollmentID).String(), AttemptID: snapshot.AttemptID,
		ReservedWorkspaceID: public.WorkspaceIDFromUUID(snapshot.ReservedWorkspaceID).String(),
		OwnerScope:          scope, SessionMode: snapshot.SessionMode, CodeChallengeSHA256: [sha256.Size]byte(snapshot.CodeChallengeSha256),
	})
}

func safePortalText(value string, limit int) bool {
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > limit || connectcommand.ContainsSecretMarker(value) ||
		strings.Contains(strings.ToLower(value), "mc_") {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return false
		}
	}
	return true
}

func invalidDevice() error {
	return fieldInvalid("device", apperr.ViolationInvalidFormat, "invalid portal enrollment details")
}

func validDeviceField(value string, limit int) bool {
	return strings.TrimSpace(value) != "" && safePortalText(value, limit)
}

func decodeProof(value string) ([]byte, bool) {
	if len(value) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return raw, err == nil && len(raw) == sha256.Size
}

func (in PortalExchange) snapshot() (store.PortalSnapshot, error) {
	challenge, ok := decodeProof(in.CodeChallenge)
	if !ok || len(in.PollProofSHA256) != sha256.Size || bytes.Equal(challenge, in.PollProofSHA256) ||
		in.AttemptID == uuid.Nil() || !in.OwnerScope.Valid() ||
		!in.validDevice() {
		return store.PortalSnapshot{}, invalidDevice()
	}
	snapshot := store.PortalSnapshot{
		AttemptID: in.AttemptID, CodeChallengeSha256: challenge, PollProofSha256: bytes.Clone(in.PollProofSHA256),
		Hostname: in.Hostname, DeviceName: in.DeviceName, Platform: in.Platform, Arch: in.Arch,
		Workdir: in.Workdir, ClientVersion: in.ClientVersion, SessionMode: in.SessionMode,
	}
	return in.withSession(snapshot)
}

func (in PortalExchange) validDevice() bool {
	return validDeviceField(in.Hostname, 255) && validDeviceField(in.DeviceName, 255) &&
		validDeviceField(in.Platform, 64) && validDeviceField(in.Arch, 64) &&
		validDeviceField(in.Workdir, 4096) && validDeviceField(in.ClientVersion, 128) &&
		safePortalText(in.WorkspaceName, maxConnectNameRunes)
}

func (in PortalExchange) withSession(snapshot store.PortalSnapshot) (store.PortalSnapshot, error) {
	hasOld := in.OldWorkspaceID != "" || in.OldCredentialID != "" || in.OldAccessRevision != nil
	switch in.SessionMode {
	case PortalNewSession:
		if hasOld || in.ReuseSessionID != "" || in.ContextGeneration != nil {
			return store.PortalSnapshot{}, invalidDevice()
		}
	case PortalReuseSession:
		session, err := iampub.ParseSessionUUID(in.ReuseSessionID)
		if err != nil || in.ContextGeneration == nil || *in.ContextGeneration <= 0 {
			return store.PortalSnapshot{}, invalidDevice()
		}
		snapshot.ExpectedReuseSessionID = &session
		snapshot.ExpectedContextGeneration = in.ContextGeneration
		if hasOld {
			return in.withOldBinding(snapshot)
		}
	default:
		return store.PortalSnapshot{}, invalidDevice()
	}
	return snapshot, nil
}

func (in PortalExchange) withOldBinding(snapshot store.PortalSnapshot) (store.PortalSnapshot, error) {
	ws, wsErr := public.ParseWorkspaceID(in.OldWorkspaceID)
	cred, credErr := domain.ParseCredentialID(in.OldCredentialID)
	if wsErr != nil || credErr != nil || ws.IsZero() || cred.IsZero() || in.OldAccessRevision == nil || *in.OldAccessRevision < 0 {
		return store.PortalSnapshot{}, invalidDevice()
	}
	old, binding := ws.UUID(), cred.UUID()
	snapshot.ExpectedOldWorkspaceID, snapshot.ExpectedOldCredentialID = &old, &binding
	snapshot.ExpectedOldAccessRevision = in.OldAccessRevision
	return snapshot, nil
}

func (s *Service) RedeemPortalEnrollment(ctx context.Context, in PortalExchange) (store.PortalProgress, error) {
	if err := rejectIdentified(ctx); err != nil {
		return store.PortalProgress{}, err
	}
	ip := iampub.RateIPKey(authctx.ClientMetaFromContext(ctx).ClientIP)
	if err := s.allowRate(ctx, bucketRedeemConnectIP, ip, redeemConnectIPLimit); err != nil {
		return store.PortalProgress{}, err
	}
	env, ok := portalenrollment.ParseToken(in.Token)
	if !ok || env != s.environment || s.globalRead == nil {
		return store.PortalProgress{}, invalidConnectToken()
	}
	snapshot, err := in.snapshot()
	if err != nil {
		return store.PortalProgress{}, err
	}
	digest := portalenrollment.TokenDigest(in.Token)
	var issuer store.PortalIssuer
	err = s.globalRead.WithinGlobalRead(ctx, nil, func(c context.Context, r db.GlobalReader) error {
		var findErr error
		issuer, findErr = s.Store.FindPortalEnrollment(c, r, digest[:])
		return findErr
	})
	if err != nil || issuer.Environment != s.environment || issuer.OwnerScope != string(in.OwnerScope) || issuer.InitiatorBrowserSessionID == nil {
		return store.PortalProgress{}, invalidConnectToken()
	}
	if err = s.allowRate(ctx, bucketRedeemConnectTenant, issuer.TenantID.String(), redeemConnectTenantLimit); err != nil {
		return store.PortalProgress{}, err
	}
	if !s.activeTenant(ctx, issuer.TenantID) {
		return store.PortalProgress{}, invalidConnectToken()
	}
	return s.commitPortalExchange(ctx, issuer, snapshot, digest[:])
}

func (s *Service) commitPortalExchange(ctx context.Context, issuer store.PortalIssuer, snapshot store.PortalSnapshot, digest []byte) (store.PortalProgress, error) {
	snapshot.EnrollmentID, snapshot.TenantID = issuer.ID, issuer.TenantID
	snapshot.ReservedWorkspaceID = public.NewWorkspaceID().UUID()
	snapshot.VerificationFingerprint = portalFingerprint(issuer.Environment, issuer.OwnerScope, snapshot)
	progress := store.PortalProgress{
		EnrollmentID: issuer.ID, TenantID: issuer.TenantID, ReservedWorkspaceID: snapshot.ReservedWorkspaceID,
		OwnerScope: issuer.OwnerScope, SessionMode: snapshot.SessionMode, State: awaitingApproval,
		VerificationFingerprint: snapshot.VerificationFingerprint,
	}
	caller := domain.Caller{MemberID: issuer.CreatedByActorID, Session: true, SessionID: iampub.SessionIDFromUUID(*issuer.InitiatorBrowserSessionID)}
	required := public.PermUse
	if issuer.OwnerScope == string(domain.OwnerScopeTenant) {
		required = public.PermManage
	}
	err := s.MemberPermissionTx(ctx, issuer.TenantID, caller, required, func(c context.Context, tx db.Tx) error {
		if err := s.checkExchange(c, tx, issuer, caller, snapshot); err != nil {
			return err
		}
		var redeemErr error
		progress.ApprovalExpiresAt, redeemErr = s.Store.RedeemPortalEnrollment(c, tx, digest, issuer.OwnerScope, snapshot)
		return redeemErr
	})
	if err != nil {
		return store.PortalProgress{}, invalidConnectToken()
	}
	return progress, nil
}

func (s *Service) checkExchange(ctx context.Context, tx db.Tx, issuer store.PortalIssuer, caller domain.Caller, snapshot store.PortalSnapshot) error {
	e, err := s.Store.LockPortalEnrollment(ctx, tx, issuer.TenantID, issuer.ID)
	key := store.PortalBrowser{TenantID: issuer.TenantID, EnrollmentID: issuer.ID, CreatedByActorID: caller.MemberID, InitiatorBrowserSessionID: caller.SessionID.UUID()}
	if err != nil || !matchesIssuer(e, key) || e.OwnerScope != issuer.OwnerScope || e.Environment != issuer.Environment ||
		e.PortalCanceledAt != nil || e.PortalRedeemedAt != nil || e.RedeemedAt != nil {
		return invalidConnectToken()
	}
	if err := s.requireBrowser(ctx, tx, caller); err != nil {
		return invalidConnectToken()
	}
	if snapshot.SessionMode == PortalReuseSession {
		ok, err := s.sessions.IsEnrollmentReuseSession(ctx, tx, iampub.UserIDFromUUID(caller.MemberID),
			iampub.TenantIDFromUUID(e.TenantID), iampub.SessionIDFromUUID(*snapshot.ExpectedReuseSessionID), *snapshot.ExpectedContextGeneration)
		if err != nil || !ok {
			return invalidConnectToken()
		}
	}
	return nil
}

func (s *Service) GetPortalEnrollmentProgress(ctx context.Context, attempt uuid.UUID, proof string) (store.PortalProgress, error) {
	return s.withPollProof(ctx, attempt, proof, false)
}

func (s *Service) CancelPortalEnrollmentByProof(ctx context.Context, attempt uuid.UUID, proof string) (string, error) {
	progress, err := s.withPollProof(ctx, attempt, proof, true)
	return progress.State, err
}

func (s *Service) withPollProof(ctx context.Context, attempt uuid.UUID, proof string, cancel bool) (store.PortalProgress, error) {
	if err := rejectIdentified(ctx); err != nil {
		return store.PortalProgress{}, err
	}
	ip := iampub.RateIPKey(authctx.ClientMetaFromContext(ctx).ClientIP)
	bucket, limit := "ws_portal_progress", int64(3000)
	if cancel {
		bucket, limit = "ws_portal_cancel_proof", 60
	}
	if err := s.allowRate(ctx, bucket, ip, limit); err != nil {
		return store.PortalProgress{}, err
	}
	if _, ok := decodeProof(proof); !ok || attempt == uuid.Nil() || s.globalRead == nil {
		return store.PortalProgress{}, invalidConnectToken()
	}
	digest := crypto.SHA256Sum(proof)
	var progress store.PortalProgress
	err := s.globalRead.WithinGlobalRead(ctx, nil, func(c context.Context, r db.GlobalReader) error {
		var lookupErr error
		progress, lookupErr = s.Store.PortalProgressByProof(c, r, attempt, digest[:])
		return lookupErr
	})
	if err != nil {
		return store.PortalProgress{}, err
	}
	if cancel && progress.State == awaitingApproval {
		err = s.WriteTx(ctx, progress.TenantID, func(c context.Context, tx db.Tx) error {
			var cancelErr error
			progress.State, cancelErr = s.Store.CancelPortalByProof(c, tx, progress, attempt, digest[:])
			return cancelErr
		})
	}
	return progress, err
}

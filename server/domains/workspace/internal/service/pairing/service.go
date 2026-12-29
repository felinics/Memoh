// Package pairing coordinates one-time, device-initiated workspace enrollment.
package pairing

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"strings"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	// StatusPending marks an active, unconsumed pairing request.
	StatusPending = store.PairingStatusPending
	// StatusApproved marks a consumed pairing that created a workspace and credential.
	StatusApproved = store.PairingStatusApproved
	// StatusDenied marks a pairing rejected by a tenant member.
	StatusDenied = store.PairingStatusDenied
	// StatusCancelled marks a pairing cancelled by the initiating device.
	StatusCancelled = store.PairingStatusCancelled
	// StatusExpired marks a pairing whose deadline has elapsed.
	StatusExpired = store.PairingStatusExpired

	credentialTokenPrefix = "mc_wk_"
	userCodeLen           = 12
	maxRawUserCodeLen     = 64
	tokenPreviewLen       = 6
	proofLen              = 32
	digestLen             = sha256.Size

	startIPLimit       int64 = 20
	startTenantLimit   int64 = 30
	startWindow              = 10 * time.Minute
	pollIPLimit        int64 = 120
	pollTenantLimit    int64 = 300
	pollWindow               = time.Minute
	cancelIPLimit      int64 = 30
	cancelTenantLimit  int64 = 60
	cancelWindow             = 10 * time.Minute
	ownerIPLimit       int64 = 30
	ownerTenantLimit   int64 = 60
	ownerWindow              = 10 * time.Minute
	bucketStartIP            = "ws_pair_start_ip"
	bucketStartTenant        = "ws_pair_start_tenant"
	bucketPollIP             = "ws_pair_poll_ip"
	bucketPollTenant         = "ws_pair_poll_tenant"
	bucketCancelIP           = "ws_pair_cancel_ip"
	bucketCancelTenant       = "ws_pair_cancel_tenant"
	bucketOwnerIP            = "ws_pair_owner_ip"
	bucketOwnerTenant        = "ws_pair_owner_tenant"
)

// Result summarizes a pairing request without exposing proofs, user codes, or tokens.
type Result struct {
	ID          uuid.UUID
	Status      string
	ExpiresAt   time.Time
	WorkspaceID uuid.UUID
	OwnerScope  domain.OwnerScope
}

// Started carries the initial pairing receipt alongside the one-time user code
// and deployment environment. Display UserCode only after the first Poll succeeds.
type Started struct {
	Result
	UserCode    string
	Environment string
}

// Service manages one-time workspace device pairing lifecycles.
type Service struct {
	*shared.Base
	tenants       spi.TenantReader
	environment   string
	limiter       redis.RateLimiter
	globalRead    db.GlobalReadRunner
	publicBaseURL string
}

// New constructs a pairing service using the shared workspace base, tenant reader,
// credential environment name, and Redis-backed rate limiter.
func New(base *shared.Base, tenants spi.TenantReader, environment string, limiter redis.RateLimiter) *Service {
	return &Service{
		Base:        base,
		tenants:     tenants,
		environment: environment,
		limiter:     limiter,
	}
}

// SetConnectOptions configures global token lookup and the default public server origin
// used when issuing one-line enrollment commands.
func (s *Service) SetConnectOptions(globalRead db.GlobalReadRunner, publicBaseURL string) {
	if s == nil {
		return
	}
	s.globalRead = globalRead
	s.publicBaseURL = strings.TrimSpace(publicBaseURL)
}

// Start creates a pending pairing request bound to a device proof SHA-256 digest.
// Unknown, inactive, suspended, and non-enabled tenants fail uniformly without creating rows.
func (s *Service) Start(ctx context.Context, tenant uuid.UUID, proofSHA []byte) (Started, error) {
	return s.StartScoped(ctx, tenant, proofSHA, domain.OwnerScopeUser)
}

func (s *Service) StartScoped(ctx context.Context, tenant uuid.UUID, proofSHA []byte, scope domain.OwnerScope) (Started, error) {
	if !scope.Valid() {
		return Started{}, fieldInvalid("owner_scope", apperr.ViolationInvalidEnum, "invalid ownership scope")
	}
	if err := rejectIdentified(ctx); err != nil {
		return Started{}, err
	}
	if tenant == uuid.Nil() {
		return Started{}, fieldInvalid("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if len(proofSHA) != digestLen {
		return Started{}, fieldInvalid("proof_sha256", apperr.ViolationInvalidFormat, "proof_sha256 must be 32 bytes")
	}
	if !iampub.ValidEnvironment(s.environment) {
		return Started{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing environment is not configured")
	}
	if err := s.deviceGate(ctx, tenant, bucketStartIP, bucketStartTenant, startIPLimit, startTenantLimit, startWindow); err != nil {
		return Started{}, err
	}
	userCode := rand.Text()[:userCodeLen]
	codeDigest := sha256.Sum256([]byte(userCode))
	candidate := store.Pairing{
		ID:          uuid.NewV7(),
		TenantID:    tenant,
		ProofSHA256: bytes.Clone(proofSHA), OwnerScope: scope,
		CodeSHA256:  codeDigest[:],
		Environment: s.environment,
		Status:      StatusPending,
	}
	var created store.Pairing
	err := s.WriteTx(ctx, tenant, func(txCtx context.Context, tx db.Tx) error {
		var createErr error
		created, createErr = s.Store.CreatePairing(txCtx, tx, candidate)
		return createErr
	})
	if err != nil {
		return Started{}, err
	}
	return Started{
		Result:      toResult(created),
		UserCode:    userCode,
		Environment: created.Environment,
	}, nil
}

// Poll binds the locally generated credential digest and display prefix on the first
// call for a pending request, and checks consistency read-only on subsequent calls.
func (s *Service) Poll(ctx context.Context, tenant, id uuid.UUID, proof, tokenSHA []byte, prefix string) (Result, error) {
	if err := validateDeviceTarget(ctx, tenant, id, proof); err != nil {
		return Result{}, err
	}
	if len(tokenSHA) != digestLen {
		return Result{}, fieldInvalid("token_sha256", apperr.ViolationInvalidFormat, "token_sha256 must be 32 bytes")
	}
	if !iampub.ValidEnvironment(s.environment) {
		return Result{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing environment is not configured")
	}
	if !validTokenPrefix(prefix, s.environment) {
		return Result{}, fieldInvalid("token_prefix", apperr.ViolationInvalidFormat, "invalid token_prefix format")
	}
	return s.withLockedDevicePairing(
		ctx, tenant, id, proof,
		bucketPollIP, bucketPollTenant, pollIPLimit, pollTenantLimit, pollWindow,
		func(txCtx context.Context, tx db.Tx, p store.Pairing) (Result, error) {
			if len(p.TokenSHA256) > 0 || p.TokenPrefix != "" {
				if !bindingMatches(p, tokenSHA, prefix) {
					return Result{}, apperr.New(apperr.KindConflict, public.CodeConflict, "pairing credential does not match")
				}
				return toResult(p), nil
			}
			if p.Status != StatusPending {
				return toResult(p), nil
			}
			if p.Environment != s.environment {
				return Result{}, apperr.New(apperr.KindConflict, public.CodeConflict, "pairing environment does not match")
			}
			p.TokenSHA256 = bytes.Clone(tokenSHA)
			p.TokenPrefix = prefix
			updated, bindErr := s.Store.BindPairing(txCtx, tx, p)
			if bindErr != nil {
				return Result{}, bindErr
			}
			return toResult(updated), nil
		},
	)
}

// Cancel cancels a pending pairing request verified by the device proof.
// Terminal receipts are returned read-only without resurrecting or overwriting them.
func (s *Service) Cancel(ctx context.Context, tenant, id uuid.UUID, proof []byte) (Result, error) {
	if err := validateDeviceTarget(ctx, tenant, id, proof); err != nil {
		return Result{}, err
	}
	return s.withLockedDevicePairing(
		ctx, tenant, id, proof,
		bucketCancelIP, bucketCancelTenant, cancelIPLimit, cancelTenantLimit, cancelWindow,
		func(txCtx context.Context, tx db.Tx, p store.Pairing) (Result, error) {
			if p.Status != StatusPending {
				return toResult(p), nil
			}
			p.Status = StatusCancelled
			p.WorkspaceID = uuid.Nil()
			updated, resolveErr := s.Store.ResolvePairing(txCtx, tx, p)
			if resolveErr != nil {
				return Result{}, resolveErr
			}
			return toResult(updated), nil
		},
	)
}

// Inspect looks up a pairing request by normalized user code for a matching tenant login session.
func (s *Service) Inspect(ctx context.Context, tenant uuid.UUID, code string) (Result, error) {
	return s.withOwnerPairing(ctx, tenant, uuid.Nil(), code, func(c context.Context, tx db.Tx, caller domain.Caller, p store.Pairing) (Result, error) {
		if p.Status == StatusApproved {
			if _, err := s.VisibleRegistrationTx(c, tx, tenant, public.WorkspaceIDFromUUID(p.WorkspaceID), caller); err != nil {
				return Result{}, err
			}
		}
		if p.Status == StatusPending && !isReadyForApproval(p, s.environment) {
			return Result{}, apperr.New(apperr.KindPrecondition, public.CodeConflict, "pairing is not ready for approval")
		}
		return toResult(p), nil
	})
}

// Approve consumes a ready pending pairing matching both user code and pairing ID,
// registering the workspace and its bound machine credential in one transaction.
func (s *Service) Approve(ctx context.Context, tenant, id uuid.UUID, code, name string, scope domain.OwnerScope) (Result, error) {
	if id == uuid.Nil() {
		return Result{}, fieldInvalid("pairing_id", apperr.ViolationRequired, "pairing_id is required")
	}
	if scope == "" {
		scope = domain.OwnerScopeUser
	}
	if !iampub.ValidEnvironment(s.environment) {
		return Result{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing environment is not configured")
	}
	ac, err := shared.SessionCaller(ctx, tenant)
	if err != nil {
		return Result{}, err
	}
	if _, err = shared.RequireCreateScope(ctx, ac, scope); err != nil {
		return Result{}, err
	}
	now := s.Now().UTC()
	candidate, err := domain.NewRegistration(tenant, name, scope, ac.MemberID, now)
	if err != nil {
		return Result{}, err
	}
	return s.withOwnerPairing(ctx, tenant, id, code, func(txCtx context.Context, tx db.Tx, caller domain.Caller, p store.Pairing) (Result, error) {
		if scope == domain.OwnerScopeTenant {
			if err := s.CheckMemberPermission(txCtx, tx, tenant, caller, public.PermManage); err != nil {
				return Result{}, err
			}
		}
		if p.Status != StatusPending {
			return Result{}, apperr.New(apperr.KindConflict, public.CodeConflict, "pairing is no longer pending")
		}
		if p.OwnerScope != scope {
			return Result{}, fieldInvalid("owner_scope", apperr.ViolationConflict, "scope must match device request")
		}
		if !isReadyForApproval(p, s.environment) {
			return Result{}, apperr.New(apperr.KindPrecondition, public.CodeConflict, "pairing is not ready for approval")
		}
		return s.registerPairing(txCtx, tx, caller, p, candidate)
	})
}

// Deny rejects a pending pairing matching both user code and pairing ID
// without creating a workspace or credential.
func (s *Service) Deny(ctx context.Context, tenant, id uuid.UUID, code string) (Result, error) {
	if id == uuid.Nil() {
		return Result{}, fieldInvalid("pairing_id", apperr.ViolationRequired, "pairing_id is required")
	}
	return s.withOwnerPairing(ctx, tenant, id, code, func(txCtx context.Context, tx db.Tx, _ domain.Caller, p store.Pairing) (Result, error) {
		if p.Status != StatusPending {
			return Result{}, apperr.New(apperr.KindConflict, public.CodeConflict, "pairing is no longer pending")
		}
		p.Status = StatusDenied
		p.WorkspaceID = uuid.Nil()
		updated, resolveErr := s.Store.ResolvePairing(txCtx, tx, p)
		if resolveErr != nil {
			return Result{}, resolveErr
		}
		return toResult(updated), nil
	})
}

func (s *Service) registerPairing(txCtx context.Context, tx db.Tx, caller domain.Caller, p store.Pairing, candidate domain.Registration) (Result, error) {
	workspace, wsErr := s.Store.InsertWorkspace(txCtx, tx, candidate)
	if wsErr != nil {
		return Result{}, wsErr
	}
	cred := domain.WorkspaceCredential{
		ID:          domain.NewCredentialID(),
		TenantID:    candidate.TenantID,
		WorkspaceID: workspace.ID,
		TokenPrefix: p.TokenPrefix,
		Environment: s.environment,
		CreatedBy:   caller.MemberID,
		CreatedAt:   candidate.CreatedAt,
	}
	if _, credErr := s.Store.InsertCredential(txCtx, tx, cred, bytes.Clone(p.TokenSHA256)); credErr != nil {
		return Result{}, credErr
	}
	p.Status = StatusApproved
	p.WorkspaceID = workspace.ID.UUID()
	updated, resolveErr := s.Store.ResolvePairing(txCtx, tx, p)
	if resolveErr != nil {
		return Result{}, resolveErr
	}
	return toResult(updated), nil
}

func (s *Service) deviceGate(ctx context.Context, tenant uuid.UUID, ipBucket, tenantBucket string, ipLimit, tenantLimit int64, window time.Duration) error {
	if err := s.limitPair(ctx, ipBucket, tenantBucket, tenant, ipLimit, tenantLimit, window); err != nil {
		return err
	}
	return s.checkPublicTenant(ctx, tenant)
}

func (s *Service) withLockedDevicePairing(
	ctx context.Context, tenant, id uuid.UUID, proof []byte,
	ipBucket, tenantBucket string, ipLimit, tenantLimit int64, window time.Duration,
	fn func(context.Context, db.Tx, store.Pairing) (Result, error),
) (Result, error) {
	if err := s.deviceGate(ctx, tenant, ipBucket, tenantBucket, ipLimit, tenantLimit, window); err != nil {
		return Result{}, err
	}
	proofSum := sha256.Sum256(proof)
	var out Result
	err := s.WriteTx(ctx, tenant, func(txCtx context.Context, tx db.Tx) error {
		p, lockErr := s.Store.LockPairing(txCtx, tx, tenant, id)
		if lockErr != nil {
			return normalizeDeviceLookupError(lockErr)
		}
		if p.TenantID != tenant || p.ID != id || !crypto.ConstantTimeEqual(p.ProofSHA256, proofSum[:]) {
			return pairingUnavailable()
		}
		var fnErr error
		out, fnErr = fn(txCtx, tx, p)
		return fnErr
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

func (s *Service) withOwnerPairing(
	ctx context.Context, tenant, id uuid.UUID, code string,
	fn func(context.Context, db.Tx, domain.Caller, store.Pairing) (Result, error),
) (Result, error) {
	caller, err := shared.SessionCaller(ctx, tenant)
	if err != nil {
		return Result{}, err
	}
	codeSum, err := hashUserCode(code)
	if err != nil {
		return Result{}, err
	}
	if err = s.limitPair(ctx, bucketOwnerIP, bucketOwnerTenant, tenant, ownerIPLimit, ownerTenantLimit, ownerWindow); err != nil {
		return Result{}, err
	}
	var out Result
	err = s.MemberTx(ctx, tenant, caller, func(txCtx context.Context, tx db.Tx) error {
		p, lockErr := s.Store.LockPairingByCode(txCtx, tx, tenant, codeSum[:])
		if lockErr != nil {
			return lockErr
		}
		if memberErr := s.CheckMember(txCtx, tx, tenant, caller); memberErr != nil {
			return memberErr
		}
		if p.TenantID != tenant || !crypto.ConstantTimeEqual(p.CodeSHA256, codeSum[:]) {
			return public.ErrNotFound()
		}
		if id != uuid.Nil() && p.ID != id {
			return public.ErrNotFound()
		}
		var fnErr error
		out, fnErr = fn(txCtx, tx, caller, p)
		return fnErr
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

func (s *Service) checkPublicTenant(ctx context.Context, tenant uuid.UUID) error {
	if s.tenants == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing tenant reader is not configured")
	}
	record, err := s.tenants.GetTenantByIDGlobal(ctx, iampub.TenantIDFromUUID(tenant))
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
			return pairingUnavailable()
		}
		return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "pairing service unavailable").WithRetryable(true)
	}
	if record.Status != iampub.TenantActive || record.IsSuspended() {
		return pairingUnavailable()
	}
	return nil
}

func (s *Service) limitPair(ctx context.Context, ipBucket, tenantBucket string, tenant uuid.UUID, ipLimit, tenantLimit int64, window time.Duration) error {
	ip := iampub.RateIPKey(authctx.ClientMetaFromContext(ctx).ClientIP)
	if err := s.allowRate(ctx, ipBucket, ip, ipLimit, window); err != nil {
		return err
	}
	return s.allowRate(ctx, tenantBucket, tenant.String(), tenantLimit, window)
}

func (s *Service) allowRate(ctx context.Context, bucket, subject string, limit int64, window time.Duration) error {
	if s.limiter == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "pairing rate limiter is not configured")
	}
	res, err := s.limiter.Allow(ctx, bucket+":"+crypto.SHA256Hex(subject), limit, window)
	if err != nil {
		return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "pairing rate limiter unavailable").WithRetryable(true)
	}
	if !res.Allowed {
		return apperr.New(apperr.KindRateLimited, "", "too many pairing requests").WithRetryAfter(res.RetryAfter)
	}
	return nil
}

func validateDeviceTarget(ctx context.Context, tenant, id uuid.UUID, proof []byte) error {
	if err := rejectIdentified(ctx); err != nil {
		return err
	}
	if tenant == uuid.Nil() {
		return fieldInvalid("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if id == uuid.Nil() {
		return fieldInvalid("pairing_id", apperr.ViolationRequired, "pairing_id is required")
	}
	if len(proof) != proofLen {
		return fieldInvalid("proof", apperr.ViolationInvalidFormat, "proof must be 32 bytes")
	}
	return nil
}

func rejectIdentified(ctx context.Context) error {
	if _, identified := authctx.FromContext(ctx); identified {
		return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "anonymous access required")
	}
	return nil
}

func pairingUnavailable() error {
	return apperr.New(apperr.KindNotFound, public.CodeNotFound, "pairing unavailable")
}

func normalizeDeviceLookupError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
		return pairingUnavailable()
	}
	return err
}

func fieldInvalid(field, violation, message string) error {
	return apperr.FieldError(public.CodeInvalidInput, message, field, violation, message)
}

func toResult(p store.Pairing) Result {
	res := Result{
		ID:         p.ID,
		Status:     p.Status,
		ExpiresAt:  p.ExpiresAt.UTC(),
		OwnerScope: p.OwnerScope,
	}
	if p.Status == StatusApproved {
		res.WorkspaceID = p.WorkspaceID
	}
	return res
}

func bindingMatches(p store.Pairing, tokenSHA []byte, prefix string) bool {
	return len(p.TokenSHA256) == digestLen &&
		crypto.ConstantTimeEqual(p.TokenSHA256, tokenSHA) &&
		crypto.ConstantTimeEqual([]byte(p.TokenPrefix), []byte(prefix))
}

func isReadyForApproval(p store.Pairing, env string) bool {
	return len(p.TokenSHA256) == digestLen &&
		validTokenPrefix(p.TokenPrefix, env) &&
		p.Environment == env
}

func validTokenPrefix(prefix, env string) bool {
	if env == "" {
		return false
	}
	suffix, ok := strings.CutPrefix(prefix, credentialTokenPrefix+env+"_")
	if !ok || len(suffix) != tokenPreviewLen {
		return false
	}
	for i := range len(suffix) {
		if !isBase32UpperByte(suffix[i]) {
			return false
		}
	}
	return true
}

func isBase32UpperByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= '2' && b <= '7')
}

func hashUserCode(raw string) ([sha256.Size]byte, error) {
	normalized, err := normalizeUserCode(raw)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256([]byte(normalized)), nil
}

func normalizeUserCode(raw string) (string, error) {
	if raw == "" {
		return "", fieldInvalid("user_code", apperr.ViolationRequired, "user_code is required")
	}
	if len(raw) > maxRawUserCodeLen {
		return "", fieldInvalid("user_code", apperr.ViolationInvalidFormat, "invalid user_code format")
	}
	var out strings.Builder
	out.Grow(userCodeLen)
	for i := range len(raw) {
		b := raw[i]
		switch {
		case b == ' ' || b == '-' || b == '\t':
			continue
		case b >= 'a' && b <= 'z':
			b -= 'a' - 'A'
		}
		if !isBase32UpperByte(b) {
			return "", fieldInvalid("user_code", apperr.ViolationInvalidFormat, "invalid user_code format")
		}
		out.WriteByte(b)
		if out.Len() > userCodeLen {
			return "", fieldInvalid("user_code", apperr.ViolationInvalidFormat, "invalid user_code format")
		}
	}
	if out.Len() != userCodeLen {
		return "", fieldInvalid("user_code", apperr.ViolationInvalidFormat, "invalid user_code format")
	}
	return out.String(), nil
}

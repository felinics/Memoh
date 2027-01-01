package pairing

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/portalenrollment"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	PreCutoverLegacy = "pre_cutover_legacy"
	PortalEnabled    = "portal_enabled"
	PortalPaused     = "portal_paused"
	awaitingApproval = "AWAITING_APPROVAL"
)

type IssuedPortalEnrollment struct {
	IssuedConnectToken
	Target clientdist.InstallTarget
}

type PortalView struct {
	store.PortalProjection
	InitiatorDisplay string
	TenantName       string
}

type PortalDecision struct {
	AttemptID           uuid.UUID
	ReservedWorkspaceID uuid.UUID
	OwnerScope          domain.OwnerScope
	Revision            int64
	Approve             bool
}

func (s *Service) SetEnrollmentSessionVerifier(v spi.EnrollmentSessionVerifier) {
	s.sessions = v
}

func (s *Service) isBrowser(ctx context.Context, r db.GlobalReader, caller domain.Caller) (bool, error) {
	if s.sessions == nil || caller.MemberID == uuid.Nil() || caller.SessionID.IsZero() {
		return false, shared.Forbidden()
	}
	return s.sessions.IsEnrollmentBrowserSession(ctx, r, iampub.UserIDFromUUID(caller.MemberID), caller.SessionID)
}

func (s *Service) requireBrowser(ctx context.Context, r db.GlobalReader, caller domain.Caller) error {
	ok, err := s.isBrowser(ctx, r, caller)
	if err != nil {
		return err
	}
	if !ok {
		return shared.Forbidden()
	}
	return nil
}

func (s *Service) checkLegacyIssuer(ctx context.Context, tenant uuid.UUID, caller domain.Caller) error {
	if !caller.Session || s.portalMode == "" || s.portalMode == PreCutoverLegacy {
		return nil
	}
	session, err := shared.NativeBindingCaller(ctx, tenant)
	if err != nil {
		return err
	}
	if s.globalRead == nil {
		return shared.Forbidden()
	}
	return s.globalRead.WithinGlobalRead(ctx, nil, func(c context.Context, r db.GlobalReader) error {
		browser, err := s.isBrowser(c, r, session)
		if err != nil {
			return err
		}
		if browser {
			return apperr.New(apperr.KindPrecondition, public.CodeClientUpgradeRequired, "refresh the page to use portal approval")
		}
		return nil
	})
}

func (s *Service) CreatePortalEnrollment(ctx context.Context, tenant uuid.UUID, name, workdir string, scope domain.OwnerScope) (IssuedPortalEnrollment, error) {
	caller, err := shared.NativeBindingCaller(ctx, tenant)
	if err != nil {
		return IssuedPortalEnrollment{}, err
	}
	required, err := shared.RequireCreateScope(ctx, caller, scope)
	if err != nil {
		return IssuedPortalEnrollment{}, err
	}
	if s.portalMode != PortalEnabled || s.portalMinVersion == "" || !iampub.ValidEnvironment(s.environment) {
		return IssuedPortalEnrollment{}, portalUnavailable()
	}
	if err = s.limitIssuance(ctx, tenant); err != nil {
		return IssuedPortalEnrollment{}, err
	}
	if scope == "" {
		scope = domain.OwnerScopeUser
	}
	prepared, target, err := s.portalCommands(ctx, name, workdir, scope)
	if err != nil {
		return IssuedPortalEnrollment{}, err
	}
	token, prefix, digest, err := portalenrollment.GenerateToken(s.environment)
	if err != nil {
		return IssuedPortalEnrollment{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate portal token")
	}
	candidate := s.newEnrollmentCandidate(tenant, caller.MemberID, scope, prefix, prepared.name)
	var created store.Enrollment
	err = s.MemberPermissionTx(ctx, tenant, caller, required, func(c context.Context, tx db.Tx) error {
		if verifyErr := s.requireBrowser(c, tx, caller); verifyErr != nil {
			return verifyErr
		}
		var createErr error
		created, createErr = s.Store.CreatePortalEnrollment(c, tx, candidate, digest[:], caller.SessionID.UUID())
		return createErr
	})
	if err != nil {
		return IssuedPortalEnrollment{}, err
	}
	return IssuedPortalEnrollment{IssuedConnectToken: newIssuedConnectToken(created, token, prepared), Target: target}, nil
}

func portalUnavailable() error {
	return apperr.New(apperr.KindPrecondition, public.CodeClientUpgradeRequired, "portal enrollment requires a supported client release")
}

func (s *Service) portalCommands(ctx context.Context, name, dir string, scope domain.OwnerScope) (preparedConnectCommand, clientdist.InstallTarget, error) {
	var empty clientdist.InstallTarget
	if !safePortalText(name, maxConnectNameRunes) || !safePortalText(dir, 4096) {
		return preparedConnectCommand{}, empty, invalidDevice()
	}
	name, err := normalizeOptionalWorkspaceName(name)
	if err != nil {
		return preparedConnectCommand{}, empty, err
	}
	if name == "" {
		name = domain.DefaultPortalDisplayName
	}
	dir, err = normalizeOptionalWorkdir(dir)
	if err != nil {
		return preparedConnectCommand{}, empty, err
	}
	origin, err := s.resolveConnectOrigin("")
	if err != nil {
		return preparedConnectCommand{}, empty, err
	}
	target, err := s.resolveInstallTarget(ctx)
	if err != nil {
		return preparedConnectCommand{}, empty, err
	}
	if !clientdist.SupportsPortalEnrollmentApproval(target.Version, s.portalMinVersion) {
		return preparedConnectCommand{}, empty, portalUnavailable()
	}
	cmd, err := formatConnectCommands(target, name, origin, dir, scope)
	return cmd, target, err
}

func (s *Service) GetPortalEnrollment(ctx context.Context, tenant, id uuid.UUID) (PortalView, error) {
	return s.browserProjection(ctx, tenant, id, nil, false)
}

func (s *Service) DecidePortalEnrollment(ctx context.Context, tenant, id uuid.UUID, d PortalDecision) (PortalView, error) {
	return s.browserProjection(ctx, tenant, id, &d, false)
}

func (s *Service) CancelPortalEnrollment(ctx context.Context, tenant, id uuid.UUID) (PortalView, error) {
	return s.browserProjection(ctx, tenant, id, nil, true)
}

func (s *Service) browserProjection(ctx context.Context, tenant, id uuid.UUID, decision *PortalDecision, cancel bool) (PortalView, error) {
	caller, err := shared.NativeBindingCaller(ctx, tenant)
	if err != nil {
		return PortalView{}, err
	}
	mutate := cancel || decision != nil
	if !mutate {
		if err = s.allowRate(ctx, "ws_portal_browser_poll", caller.SessionID.String(), 1200); err != nil {
			return PortalView{}, err
		}
	}
	if s.tenants == nil {
		return PortalView{}, shared.Forbidden()
	}
	team, err := s.tenants.GetTenantByIDGlobal(ctx, iampub.TenantIDFromUUID(tenant))
	if err != nil || team.ID.UUID() != tenant || team.Status != iampub.TenantActive || team.IsSuspended() {
		return PortalView{}, shared.Forbidden()
	}
	key := store.PortalBrowser{TenantID: tenant, EnrollmentID: id, CreatedByActorID: caller.MemberID, InitiatorBrowserSessionID: caller.SessionID.UUID()}
	var projection store.PortalProjection
	if mutate {
		err = s.MemberTx(ctx, tenant, caller, func(c context.Context, tx db.Tx) error {
			if changeErr := s.changePortal(c, tx, key, caller, decision); changeErr != nil {
				return changeErr
			}
			var getErr error
			projection, getErr = s.Store.GetPortalProjection(c, tx, key)
			return getErr
		})
	} else {
		projection, err = s.readPortalProjection(ctx, key, caller)
	}
	if err != nil {
		return PortalView{}, err
	}
	return PortalView{PortalProjection: projection, InitiatorDisplay: iampub.UserIDFromUUID(caller.MemberID).String(), TenantName: team.DisplayName}, nil
}

func (s *Service) readPortalProjection(ctx context.Context, key store.PortalBrowser, caller domain.Caller) (store.PortalProjection, error) {
	var projection store.PortalProjection
	err := s.ReadTx(ctx, key.TenantID, func(c context.Context, r db.Reader) error {
		if err := s.CheckMember(c, r, key.TenantID, caller); err != nil {
			return err
		}
		if err := s.requireBrowser(c, r, caller); err != nil {
			return err
		}
		row, err := s.Store.GetPortalProjection(c, r, key)
		if err != nil {
			return err
		}
		if err = s.checkPortalScope(c, r, key.TenantID, caller, row.OwnerScope); err != nil {
			return err
		}
		projection = row
		return nil
	})
	return projection, err
}

func (s *Service) checkPortalScope(ctx context.Context, r db.Reader, tenant uuid.UUID, caller domain.Caller, scope string) error {
	perm, err := shared.RequireCreateScope(ctx, caller, domain.OwnerScope(scope))
	if err != nil {
		return err
	}
	if perm == public.PermManage {
		return s.CheckMemberPermission(ctx, r, tenant, caller, perm)
	}
	return nil
}

func matchesIssuer(e store.PortalEnrollment, key store.PortalBrowser) bool {
	return e.ID == key.EnrollmentID && e.TenantID == key.TenantID && e.CreatedByActorID == key.CreatedByActorID &&
		e.InitiatorBrowserSessionID != nil && *e.InitiatorBrowserSessionID == key.InitiatorBrowserSessionID
}

// A nil decision denotes browser cancellation. Never infer a decision from a stale revision.
func (s *Service) changePortal(ctx context.Context, tx db.Tx, key store.PortalBrowser, caller domain.Caller, decision *PortalDecision) error {
	e, err := s.Store.LockPortalEnrollment(ctx, tx, key.TenantID, key.EnrollmentID)
	if err != nil {
		return err
	}
	if !matchesIssuer(e, key) {
		return public.ErrNotFound()
	}
	if err = s.checkPortalScope(ctx, tx, key.TenantID, caller, e.OwnerScope); err != nil {
		return err
	}
	if e.PortalRedeemedAt == nil {
		if decision != nil {
			return public.ErrNotFound()
		}
		if err = s.requireBrowser(ctx, tx, caller); err != nil {
			return err
		}
		return s.Store.CancelIssuedPortalEnrollment(ctx, tx, key)
	}
	a, err := s.Store.LockPortalApproval(ctx, tx, key.TenantID, key.EnrollmentID)
	if err != nil {
		return err
	}
	if a.InitiatorBrowserSessionID != key.InitiatorBrowserSessionID || a.OwnerScope != e.OwnerScope {
		return public.ErrNotFound()
	}
	if err := s.requireBrowser(ctx, tx, caller); err != nil {
		return err
	}
	if decision == nil {
		return s.Store.CancelPortalApproval(ctx, tx, key)
	}
	if !decision.matches(a) {
		return apperr.New(apperr.KindConflict, public.CodeConflict, "portal approval snapshot changed")
	}
	if a.State != awaitingApproval {
		return nil
	}
	return s.Store.DecidePortalApproval(ctx, tx, a, decision.Approve)
}

func (d PortalDecision) matches(a store.PortalApproval) bool {
	return d.AttemptID == a.AttemptID && d.ReservedWorkspaceID == a.ReservedWorkspaceID &&
		string(d.OwnerScope) == a.OwnerScope && d.Revision > 0 &&
		(d.Revision == a.Revision || (a.State != awaitingApproval && d.Revision < a.Revision))
}

// ReapExpiredPortalApprovals discovers only keys. The tenant write rechecks deadlines
// under SKIP LOCKED and excludes unconfirmed new sessions owned by IAM.
func (s *Service) ReapExpiredPortalApprovals(ctx context.Context, limit int) error {
	if limit <= 0 {
		return nil
	}
	if s.systemReader == nil || s.Base == nil || s.Store == nil {
		return errors.New("portal approval reaper is not configured")
	}
	var keys []store.PortalKey
	err := s.systemReader.WithinSystemRead(ctx, func(c context.Context, r db.GlobalReader) error {
		var listErr error
		keys, listErr = s.Store.ListExpiredPortalApprovals(c, r, min(limit, 50))
		return listErr
	})
	if err != nil {
		return err
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		err = errors.Join(err, s.WriteTx(ctx, key.TenantID, func(c context.Context, tx db.Tx) error {
			return s.Store.ExpirePortalApproval(c, tx, key)
		}))
	}
	return err
}

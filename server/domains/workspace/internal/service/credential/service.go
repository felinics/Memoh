// Package credential issues, authenticates, and revokes Workspace credentials.
package credential

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

// TenantReader returns the current tenant record.
type TenantReader interface {
	GetTenantByIDGlobal(context.Context, iampub.TenantID) (iampub.Tenant, error)
}

// Connections closes daemon connections held by this process.
type Connections interface {
	// CloseCredential closes every connection authenticated with the credential, without waiting for the daemon.
	CloseCredential(domain.CredentialID)
}

// RevocationPublisher notifies other holders after the database commits the revocation.
type RevocationPublisher interface {
	PublishRevocation(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID) error
}

// Dependencies carries the credential feature collaborators.
type Dependencies struct {
	*shared.Base
	// GlobalRead looks a credential up before its tenant is known.
	GlobalRead  db.GlobalReadRunner
	Tenants     TenantReader
	Connections Connections
	Revocations RevocationPublisher
	Events      events.Publisher
	// Environment is stamped into issued tokens; tokens of other environments are rejected.
	Environment string
}

// IssueCredentialInput identifies the Workspace that receives a credential.
type IssueCredentialInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the Workspace.
	WorkspaceID public.WorkspaceID
}

// GetCredentialInput identifies the Workspace whose active credential is read.
type GetCredentialInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the Workspace.
	WorkspaceID public.WorkspaceID
}

// RevokeCredentialInput identifies a credential to revoke.
type RevokeCredentialInput struct {
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// CredentialID identifies the credential.
	CredentialID domain.CredentialID
}

// Service manages the credentials daemons connect with.
type Service struct {
	*shared.Base
	globalRead  db.GlobalReadRunner
	tenants     TenantReader
	connections Connections
	revocations RevocationPublisher
	events      events.Publisher
	environment string
}

// New returns a credential service.
func New(deps Dependencies) *Service {
	return &Service{
		Base: deps.Base, globalRead: deps.GlobalRead, tenants: deps.Tenants,
		connections: deps.Connections, revocations: deps.Revocations, events: deps.Events, environment: deps.Environment,
	}
}

// IssueCredential creates the credential of a Workspace that has no active one.
func (s *Service) IssueCredential(ctx context.Context, in IssueCredentialInput) (domain.IssuedWorkspaceCredential, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.IssuedWorkspaceCredential{}, err
	}
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return domain.IssuedWorkspaceCredential{}, err
	}
	if ac.ActorID == uuid.Nil() {
		return domain.IssuedWorkspaceCredential{}, apperr.FieldError(public.CodeInvalidInput, "actor is required", "actor_id", apperr.ViolationRequired, "actor_id is required")
	}
	token, prefix, digest, err := crypto.GenerateStructuredToken(tokenPrefix(s.environment), 0)
	if err != nil {
		return domain.IssuedWorkspaceCredential{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate Workspace credential")
	}
	var stored domain.WorkspaceCredential
	err = s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		w, getErr := s.LockForManagement(txCtx, tx, in.TenantID, in.WorkspaceID)
		if getErr != nil {
			return getErr
		}
		if e := w.RequireActive(); e != nil {
			return e
		}
		if w.Provider != domain.UserMachine {
			return apperr.New(apperr.KindPrecondition, public.CodeProtocolUnsupported, "this workspace does not use a machine credential")
		}
		var insertErr error
		stored, insertErr = s.Store.InsertCredential(txCtx, tx, domain.WorkspaceCredential{
			ID: domain.NewCredentialID(), TenantID: in.TenantID, WorkspaceID: in.WorkspaceID, TokenPrefix: prefix,
			Environment: s.environment, CreatedBy: ac.ActorID, CreatedAt: s.Now(),
		}, digest[:])
		return insertErr
	})
	if err != nil {
		return domain.IssuedWorkspaceCredential{}, err
	}
	return domain.IssuedWorkspaceCredential{Credential: stored, Token: token}, nil
}

// GetCredential returns the active credential of a Workspace.
func (s *Service) GetCredential(ctx context.Context, in GetCredentialInput) (domain.WorkspaceCredential, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return domain.WorkspaceCredential{}, err
	}
	var credential domain.WorkspaceCredential
	err := s.AccessTx(ctx, in.TenantID, func(readCtx context.Context, r db.Tx) error {
		if _, err := s.Accessible(readCtx, r, in.TenantID, in.WorkspaceID, public.PermManage); err != nil {
			return err
		}
		var getErr error
		credential, getErr = s.Store.GetActiveCredential(readCtx, r, in.TenantID, in.WorkspaceID)
		return getErr
	})
	return credential, err
}

// RevokeCredential closes access in the credential transaction. A disconnected
// process can keep running. Only the machine can confirm termination.
func (s *Service) RevokeCredential(ctx context.Context, in RevokeCredentialInput) (domain.WorkspaceCredential, error) {
	var revoked domain.WorkspaceCredential
	var interrupted int64
	var revokedNow bool
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		id, err := s.Store.CredentialWorkspace(txCtx, tx, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		if _, err = s.LockForManagement(txCtx, tx, in.TenantID, id); err != nil {
			return err
		}
		now := s.Now()
		credential, changed, err := s.Store.RevokeCredential(txCtx, tx, in.TenantID, in.CredentialID, now)
		if err != nil {
			return err
		}
		revoked, revokedNow = credential, changed
		if !changed {
			return nil
		}
		interrupted, err = s.interrupt(txCtx, tx, in.TenantID, credential.WorkspaceID, now)
		return err
	})
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}

	if revokedNow {
		s.Logger.InfoContext(ctx, "workspace_credential_revoked",
			slog.String("credential_id", revoked.ID.String()), slog.String("workspace_id", revoked.WorkspaceID.String()),
			slog.Int64("process_access_revoked", interrupted))
	}
	return revoked, s.NotifyRevocation(ctx, revoked)
}

// NotifyRevocation closes the exact credential only after the caller commits.
func (s *Service) NotifyRevocation(ctx context.Context, revoked domain.WorkspaceCredential) error {
	if s.connections != nil {
		s.connections.CloseCredential(revoked.ID)
	}
	if s.revocations != nil {
		// A caller can disconnect after commit. Repeating a committed request
		// must also retry a missed notification without duplicating the access event.
		notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if notifyErr := s.revocations.PublishRevocation(notifyCtx, revoked.TenantID, revoked.WorkspaceID, revoked.ID); notifyErr != nil {
			return apperr.Wrap(notifyErr, apperr.KindDependency, public.CodeDaemonFailed, "credential revoked, retry to notify other connections").WithRetryable(true)
		}
	}
	return nil
}

// RevokeForDeletionTx invalidates the current credential and requests termination. The
// caller holds the tenant lock and must not close a connection before commit.
func (s *Service) RevokeForDeletionTx(ctx context.Context, tx db.Tx, w domain.Registration) (domain.WorkspaceCredential, error) {
	var revoked domain.WorkspaceCredential
	current, err := s.Store.GetActiveCredential(ctx, tx, w.TenantID, w.ID)
	now := s.Now()
	if err == nil {
		revoked, _, err = s.Store.RevokeCredential(ctx, tx, w.TenantID, current.ID, now)
		if err != nil {
			return revoked, err
		}
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeNotFound {
		return revoked, err
	}
	_, err = s.interrupt(ctx, tx, w.TenantID, w.ID, now)
	return revoked, err
}

// AuthenticateCredential resolves the connecting daemon. Only the
// holder of a revoked token is told that it was revoked; every other rejection
// is reported as an invalid token.
func (s *Service) AuthenticateCredential(ctx context.Context, token string) (authctx.AuthContext, error) {
	if environment, ok := TokenEnvironment(token); !ok || environment != s.environment {
		return authctx.AuthContext{}, invalidCredential()
	}
	if s.globalRead == nil || s.Store == nil || s.tenants == nil {
		return authctx.AuthContext{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace credential authentication is not configured")
	}
	digest := crypto.SHA256Sum(token)
	var credential domain.WorkspaceCredential
	err := s.globalRead.WithinGlobalRead(ctx, nil, func(readCtx context.Context, r db.GlobalReader) error {
		var findErr error
		credential, findErr = s.Store.FindCredential(readCtx, r, digest[:])
		return findErr
	})
	if err != nil {
		return authctx.AuthContext{}, lookupError(err)
	}
	if credential.RevokedAt != nil {
		return authctx.AuthContext{}, public.ErrCredentialRevoked()
	}
	tenant, err := s.tenants.GetTenantByIDGlobal(ctx, iampub.TenantIDFromUUID(credential.TenantID))
	if err != nil {
		return authctx.AuthContext{}, lookupError(err)
	}
	if tenant.Status != iampub.TenantActive || tenant.IsSuspended() {
		return authctx.AuthContext{}, invalidCredential()
	}
	return authctx.AuthContext{
		Plane: authctx.PlaneMachine, CredentialKind: authctx.CredentialMachine,
		CredentialID: credential.ID.String(), ActorID: credential.ID.UUID(), TenantID: credential.TenantID,
		Permissions: []authctx.Permission{public.PermConnect},
	}, nil
}

func lookupError(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
		return invalidCredential()
	}
	return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "credential store unavailable").WithRetryable(true)
}

func invalidCredential() error {
	return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
}

// RemoveMemberTx runs under the tenant lock. Holders observe committed
// revocations through their periodic credential checks, never before commit.
func (s *Service) RemoveMemberTx(ctx context.Context, tx db.Tx, tenant iampub.TenantID, user iampub.UserID) error {
	now := s.Now()
	ids, err := s.Store.RemoveMemberAccess(ctx, tx, tenant.UUID(), user.UUID(), now)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, e := s.interrupt(ctx, tx, tenant.UUID(), public.WorkspaceIDFromUUID(id), now); e != nil {
			return e
		}
	}
	return nil
}

func (s *Service) interrupt(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, now time.Time) (int64, error) {
	n, err := s.Store.RevokeProcessAccess(ctx, tx, tenant, id, now)
	if err != nil || n == 0 {
		return n, err
	}
	if s.events == nil {
		return 0, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "transactional event publisher is not configured")
	}
	return n, s.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventAccessRevokedV1, Subject: id.String(), Scope: events.ScopeTenant, TenantID: tenant, Time: now,
		Data: public.AccessRevokedV1{TenantID: tenant, WorkspaceID: id.UUID(), RevokedAt: now},
	})
}

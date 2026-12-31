// Package credential manages workspace bindings to native IAM sessions.
package credential

import (
	"cmp"
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

var _ spi.NativeBindingRevoker = (*Service)(nil)

type Connections interface {
	CloseCredential(domain.CredentialID)
}

type RevocationPublisher interface {
	PublishRevocation(context.Context, uuid.UUID, public.WorkspaceID, domain.CredentialID) error
}

type NativeBindingStore interface {
	LockRegistration(context.Context, db.Tx, uuid.UUID, public.WorkspaceID) (domain.Registration, error)
	GetActiveCredential(context.Context, db.Reader, uuid.UUID, public.WorkspaceID) (domain.WorkspaceCredential, error)
	GetActiveCredentialByNativeSession(context.Context, db.Reader, uuid.UUID, uuid.UUID) (domain.WorkspaceCredential, error)
	InsertNativeBindingCredential(context.Context, db.Tx, domain.WorkspaceCredential, uuid.UUID) (domain.WorkspaceCredential, error)
	RevokeCredential(context.Context, db.Tx, uuid.UUID, domain.CredentialID, time.Time) (domain.WorkspaceCredential, bool, error)
	RevokeActiveCredentialByNativeSession(context.Context, db.Tx, uuid.UUID, uuid.UUID, time.Time) (domain.WorkspaceCredential, bool, error)
	RevokeActiveCredentialByWorkspace(context.Context, db.Tx, uuid.UUID, public.WorkspaceID, time.Time) (domain.WorkspaceCredential, bool, error)
	RevokeActiveCredentialsByCreator(context.Context, db.Tx, uuid.UUID, uuid.UUID, bool, time.Time) ([]domain.WorkspaceCredential, error)
	RevokeLegacyStaticActiveCredentialByWorkspace(context.Context, db.Tx, uuid.UUID, public.WorkspaceID, time.Time) error
}

type Dependencies struct {
	*shared.Base
	GlobalTx    db.GlobalTransactor
	NativeStore NativeBindingStore
	Connections Connections
	Revocations RevocationPublisher
	Events      events.Publisher
	Environment string
}

type Service struct {
	*shared.Base
	globalTx    db.GlobalTransactor
	nativeStore NativeBindingStore
	connections Connections
	revocations RevocationPublisher
	events      events.Publisher
	environment string
}

func New(deps Dependencies) *Service {
	if deps.NativeStore == nil && deps.Base != nil && deps.Store != nil {
		deps.NativeStore = deps.Store
	}
	return &Service{
		Base: deps.Base, globalTx: deps.GlobalTx, nativeStore: deps.NativeStore,
		connections: deps.Connections, revocations: deps.Revocations, events: deps.Events,
		environment: cmp.Or(deps.Environment, iampub.EnvLive),
	}
}

// NotifyRevocation closes only the committed binding, even if the request was canceled.
func (s *Service) NotifyRevocation(ctx context.Context, revoked domain.WorkspaceCredential) error {
	if s.connections != nil {
		s.connections.CloseCredential(revoked.ID)
	}
	if s.revocations != nil {
		notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := s.revocations.PublishRevocation(notifyCtx, revoked.TenantID, revoked.WorkspaceID, revoked.ID); err != nil {
			return apperr.Wrap(err, apperr.KindDependency, public.CodeDaemonFailed, "binding revoked, failed to notify other connections").WithRetryable(true)
		}
	}
	return nil
}

func (s *Service) RevokeForWorkspaceChangeTx(ctx context.Context, tx db.Tx, w domain.Registration) (domain.WorkspaceCredential, error) {
	now := s.Now()
	revoked, _, err := s.nativeStore.RevokeActiveCredentialByWorkspace(ctx, tx, w.TenantID, w.ID, now)
	if err != nil {
		return domain.WorkspaceCredential{}, err
	}
	return revoked, s.publishAccessRevoked(ctx, tx, w.TenantID, w.ID, now)
}

func (s *Service) RevokeNativeBindingTx(ctx context.Context, tx db.Tx, tenantID iampub.TenantID, sessionID iampub.SessionID, at time.Time) (spi.RevokedNativeBinding, error) {
	if s == nil || s.nativeStore == nil {
		return spi.RevokedNativeBinding{}, notConfigured()
	}
	if tenantID.IsZero() || sessionID.IsZero() {
		return spi.RevokedNativeBinding{}, nil
	}
	if at.IsZero() {
		at = s.Now()
	}
	revoked, changed, err := s.nativeStore.RevokeActiveCredentialByNativeSession(ctx, tx, tenantID.UUID(), sessionID.UUID(), at)
	if err != nil || !changed {
		return spi.RevokedNativeBinding{}, err
	}
	return s.recordRevocation(ctx, tx, revoked)
}

func (s *Service) RevokeMemberBindingsTx(ctx context.Context, tx db.Tx, tenant iampub.TenantID, user iampub.UserID, sharedOnly bool) ([]spi.RevokedNativeBinding, error) {
	if s == nil || s.nativeStore == nil || tenant.IsZero() || user.IsZero() {
		return nil, notConfigured()
	}
	rows, err := s.nativeStore.RevokeActiveCredentialsByCreator(ctx, tx, tenant.UUID(), user.UUID(), sharedOnly, s.Now())
	if err != nil {
		return nil, err
	}
	out := make([]spi.RevokedNativeBinding, len(rows))
	for i, row := range rows {
		out[i], err = s.recordRevocation(ctx, tx, row)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) NotifyNativeBindingRevoked(ctx context.Context, binding spi.RevokedNativeBinding) error {
	if !binding.Revoked || binding.CredentialID == uuid.Nil() {
		return nil
	}
	return s.NotifyRevocation(ctx, domain.WorkspaceCredential{
		ID: domain.CredentialIDFromUUID(binding.CredentialID), TenantID: binding.TenantID.UUID(), WorkspaceID: binding.WorkspaceID,
		NativeSessionID: new(binding.NativeSessionID.UUID()), RevokedAt: &binding.RevokedAt,
	})
}

func (s *Service) recordRevocation(ctx context.Context, tx db.Tx, row domain.WorkspaceCredential) (spi.RevokedNativeBinding, error) {
	if !row.IsNativeBinding() || row.RevokedAt == nil {
		return spi.RevokedNativeBinding{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "missing revoked binding metadata")
	}
	if err := s.publishAccessRevoked(ctx, tx, row.TenantID, row.WorkspaceID, *row.RevokedAt); err != nil {
		return spi.RevokedNativeBinding{}, err
	}
	return spi.RevokedNativeBinding{
		Revoked: true, TenantID: iampub.TenantIDFromUUID(row.TenantID), WorkspaceID: row.WorkspaceID,
		CredentialID: row.ID.UUID(), NativeSessionID: iampub.SessionIDFromUUID(*row.NativeSessionID), RevokedAt: *row.RevokedAt,
	}, nil
}

func (s *Service) publishAccessRevoked(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID, now time.Time) error {
	if s.events == nil {
		return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "transactional event publisher is not configured")
	}
	return s.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventAccessRevokedV1, Subject: id.String(), Scope: events.ScopeTenant, TenantID: tenant, Time: now,
		Data: public.AccessRevokedV1{TenantID: tenant, WorkspaceID: id.UUID(), RevokedAt: now},
	})
}

func notConfigured() error {
	return apperr.New(apperr.KindInternal, public.CodeStoreFailed, "workspace native session binding is not configured")
}

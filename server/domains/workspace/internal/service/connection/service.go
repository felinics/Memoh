// Package connection manages accepted daemon connections of a Workspace.
package connection

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

// ActivateInput is the Hello of one daemon connection.
type ActivateInput struct {
	TenantID     uuid.UUID
	CredentialID domain.CredentialID
	Epoch        uint64
}

// AllocateInput is the handshake of one daemon connection.
type AllocateInput struct {
	TenantID     uuid.UUID
	CredentialID domain.CredentialID
	WorkspaceID  public.WorkspaceID
	InstanceID   string
}

// Assignment identifies one accepted daemon connection.
type Assignment struct {
	StartSequence uint64
	Epoch         uint64
	Identity      Identity
}

// Identity is what a daemon binds its state directory to.
type Identity struct {
	InstallationID uuid.UUID
	TenantID       uuid.UUID
	WorkspaceID    public.WorkspaceID
}

// Service accepts daemon connections.
type Service struct {
	*shared.Base
	events events.Publisher
}

// New returns a connection service for handshake and revocation checks.
func New(base *shared.Base, publisher events.Publisher) *Service {
	return &Service{Base: base, events: publisher}
}

// LockDaemon orders incoming daemon evidence with credential revocation before
// locking runtime or execution records.
func LockDaemon(ctx context.Context, tx db.Tx, base *shared.Base, tenant uuid.UUID, credential domain.CredentialID) (public.WorkspaceID, error) {
	if tenant == uuid.Nil() || credential.IsZero() {
		return public.WorkspaceID{}, shared.Forbidden()
	}
	return base.Store.LockCredential(ctx, tx, tenant, credential)
}

// Allocate returns the stable start sequence of a daemon instance and a new
// epoch for the connection, both assigned in one tenant transaction. The
// source must be active and bound to the claimed Workspace.
func (s *Service) Allocate(ctx context.Context, in AllocateInput) (Assignment, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return Assignment{}, err
	}
	var allocated store.DaemonAssignment
	identity := Identity{TenantID: in.TenantID, WorkspaceID: in.WorkspaceID}
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		instance, err := s.lockMachine(txCtx, tx, in)
		if err != nil {
			return err
		}
		allocated, err = s.Store.AllocateDaemon(txCtx, tx, instance)
		if err != nil {
			return err
		}
		identity.WorkspaceID = instance.WorkspaceID
		identity.InstallationID, err = s.Store.GetInstallationID(txCtx, tx)
		return err
	})
	if err != nil {
		return Assignment{}, err
	}
	return Assignment{StartSequence: allocated.StartSequence, Epoch: allocated.Epoch, Identity: identity}, nil
}

// Identify returns the identity of the verified connection source.
func (s *Service) Identify(ctx context.Context, tenantID uuid.UUID, credentialID domain.CredentialID) (Identity, error) {
	if err := s.Enabled(ctx, tenantID); err != nil {
		return Identity{}, err
	}
	identity := Identity{TenantID: tenantID}
	err := s.WriteTx(ctx, tenantID, func(txCtx context.Context, tx db.Tx) error {
		var err error
		if identity.WorkspaceID, err = LockDaemon(txCtx, tx, s.Base, tenantID, credentialID); err != nil {
			return err
		}
		identity.InstallationID, err = s.Store.GetInstallationID(txCtx, tx)
		return err
	})
	if err != nil {
		return Identity{}, err
	}
	return identity, nil
}

// CredentialRevoked checks a signal under the tenant of the authenticated connection.
// Revocation remains effective while the Workspace feature is disabled.
func (s *Service) CredentialRevoked(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (bool, error) {
	if id.IsZero() || tenant == uuid.Nil() || workspace.IsZero() {
		return false, shared.Forbidden()
	}
	var revoked bool
	err := s.ReadTx(ctx, tenant, func(readCtx context.Context, r db.Reader) error {
		var err error
		revoked, err = s.Store.CredentialRevoked(readCtx, r, tenant, workspace, id)
		return err
	})
	return revoked, err
}

// Activate advances the accepted connection generation in PostgreSQL.
func (s *Service) Activate(ctx context.Context, in ActivateInput) (bool, error) {
	var activated bool
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspaceID, err := LockDaemon(txCtx, tx, s.Base, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		activated, err = s.Store.AdvanceGeneration(txCtx, tx, in.TenantID, workspaceID, in.Epoch)
		return err
	})
	return activated && err == nil, err
}

// CheckMachineInput authorizes a local write on a shared user machine route.
// Allocate changes the current boot, but only Hello changes the active epoch.
func (s *Service) CheckMachineInput(ctx context.Context, assignment Assignment, credential domain.CredentialID) error {
	if credential.IsZero() {
		return shared.Forbidden()
	}
	id := assignment.Identity
	return s.WriteTx(ctx, id.TenantID, func(c context.Context, tx db.Tx) error {
		if err := s.Store.LockSource(c, tx, id.TenantID, id.WorkspaceID, credential); err != nil {
			return err
		}
		current, err := s.Store.LockSpawnTarget(c, tx, id.TenantID, id.WorkspaceID, assignment.StartSequence, assignment.Epoch)
		if err != nil || current {
			return err
		}
		// A stale connection alone does not mean the daemon restarted.
		if err = s.Store.CheckCurrentBoot(c, tx, id.TenantID, id.WorkspaceID, assignment.StartSequence); err != nil {
			return err
		}
		return public.ErrWorkspaceOffline
	})
}

// AdoptCurrent serializes local adoption with revocation and newer Hellos.
// The caller must finish all route table I/O first. Adopt only updates local
// memory. A failed transaction requires closing the candidate connection.
func (s *Service) AdoptCurrent(ctx context.Context, assignment Assignment, credential domain.CredentialID, adopt func() bool) (bool, error) {
	identity := assignment.Identity
	var adopted bool
	err := s.WriteTx(ctx, identity.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspace, err := LockDaemon(txCtx, tx, s.Base, identity.TenantID, credential)
		if err != nil || workspace != identity.WorkspaceID {
			return err
		}
		current, err := s.Store.LockGeneration(txCtx, tx, identity.TenantID, workspace, assignment.Epoch)
		if err != nil || !current {
			return err
		}
		if err = s.Store.CheckCurrentBoot(txCtx, tx, identity.TenantID, workspace, assignment.StartSequence); err != nil {
			return err
		}
		adopted = adopt()
		return nil
	})
	return adopted && err == nil, err
}

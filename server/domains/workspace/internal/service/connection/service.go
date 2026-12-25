// Package connection manages accepted daemon connections of a Workspace.
package connection

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

// ActivateInput is the Hello of one daemon connection.
type ActivateInput struct {
	TenantID     uuid.UUID
	CredentialID domain.CredentialID
	Epoch        uint64

	// Unresolved names the terminals whose result the daemon holds but could not deliver.
	Unresolved []domain.TerminalID
}

// AllocateInput is the handshake of one daemon connection.
type AllocateInput struct {
	// TenantID and CredentialID come from the authenticated connection.
	TenantID     uuid.UUID
	CredentialID domain.CredentialID
	// WorkspaceID and InstanceID are what the daemon claims.
	WorkspaceID public.WorkspaceID
	InstanceID  string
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

// ReportUnresolvedInput names terminals whose result the daemon holds but
// could not deliver.
type ReportUnresolvedInput struct {
	TenantID     uuid.UUID
	CredentialID domain.CredentialID
	TerminalIDs  []domain.TerminalID
}

// Service accepts daemon connections.
type Service struct {
	*shared.Base
	events events.Publisher
}

// New returns a connection service for handshake, reconciliation and revocation.
func New(base *shared.Base, publisher events.Publisher) *Service {
	return &Service{Base: base, events: publisher}
}

// CheckOutputSource authorizes one chunk, not the lifetime of the connection.
func (s *Service) CheckOutputSource(ctx context.Context, source domain.Terminal) error {
	if err := s.Enabled(ctx, source.TenantID); err != nil {
		return err
	}
	return s.ReadTx(ctx, source.TenantID, func(readCtx context.Context, r db.Reader) error {
		return s.Store.CheckOutputSource(readCtx, r, source)
	})
}

// Allocate returns the stable start sequence of a daemon instance and a new
// epoch for the connection, both assigned in one tenant transaction. The
// credential must be active and bound to the claimed Workspace. Disabled
// machines can still reconnect and report the outcome of earlier commands.
func (s *Service) Allocate(ctx context.Context, in AllocateInput) (Assignment, error) {
	if err := s.Enabled(ctx, in.TenantID); err != nil {
		return Assignment{}, err
	}
	var allocated store.DaemonAssignment
	identity := Identity{TenantID: in.TenantID, WorkspaceID: in.WorkspaceID}
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		bound, err := s.Store.LockCredential(txCtx, tx, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		if bound != in.WorkspaceID {
			return apperr.New(apperr.KindPermissionDenied, public.CodeWorkspaceMismatch, "credential is not bound to this Workspace")
		}
		record, err := s.Store.GetWorkspace(txCtx, tx, in.TenantID, bound)
		if err != nil {
			return err
		}
		if record.Provider != domain.UserMachine {
			return public.ErrCredentialRevoked()
		}
		allocated, err = s.Store.AllocateDaemon(txCtx, tx, store.AllocateDaemonInput{
			TenantID: in.TenantID, WorkspaceID: bound, InstanceID: in.InstanceID, Now: s.Now(),
		})
		if err != nil {
			return err
		}
		identity.InstallationID, err = s.Store.GetInstallationID(txCtx, tx)
		return err
	})
	if err != nil {
		return Assignment{}, err
	}
	return Assignment{StartSequence: allocated.StartSequence, Epoch: allocated.Epoch, Identity: identity}, nil
}

// Identify returns the identity an active credential stands for.
func (s *Service) Identify(ctx context.Context, tenantID uuid.UUID, credentialID domain.CredentialID) (Identity, error) {
	if err := s.Enabled(ctx, tenantID); err != nil {
		return Identity{}, err
	}
	identity := Identity{TenantID: tenantID}
	err := s.WriteTx(ctx, tenantID, func(txCtx context.Context, tx db.Tx) error {
		var err error
		if identity.WorkspaceID, err = s.Store.LockCredential(txCtx, tx, tenantID, credentialID); err != nil {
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

// ReportUnresolved records which unfinished terminals of the credential's
// Workspace have a result that could not be stored. Other terminals are
// ignored without telling the daemon.
func (s *Service) ReportUnresolved(ctx context.Context, in ReportUnresolvedInput) error {
	if len(in.TerminalIDs) == 0 {
		return nil
	}
	return s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspaceID, err := s.Store.LockCredential(txCtx, tx, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		return s.Store.MarkTerminalsUnresolved(txCtx, tx, in.TenantID, workspaceID, in.TerminalIDs, s.Now())
	})
}

// CredentialRevoked checks a signal under the tenant of the authenticated connection.
// Revocation remains effective while the Workspace feature is disabled.
func (s *Service) CredentialRevoked(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID, id domain.CredentialID) (bool, error) {
	var revoked bool
	err := s.ReadTx(ctx, tenant, func(readCtx context.Context, r db.Reader) error {
		var err error
		revoked, err = s.Store.CredentialRevoked(readCtx, r, tenant, workspace, id)
		return err
	})
	return revoked, err
}

func (s *Service) Activate(ctx context.Context, in ActivateInput) (bool, error) {
	var activated bool
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspaceID, err := s.Store.LockCredential(txCtx, tx, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		if activated, err = s.Store.AdvanceGeneration(txCtx, tx, in.TenantID, workspaceID, in.Epoch); err != nil || !activated {
			return err
		}
		if len(in.Unresolved) > 0 {
			if err = s.Store.MarkTerminalsUnresolved(txCtx, tx, in.TenantID, workspaceID, in.Unresolved, s.Now()); err != nil {
				return err
			}
		}
		return nil
	})
	return activated, err
}

// AdoptCurrent serializes local adoption with revocation and newer Hellos.
// The caller must finish all directory I/O first. Adopt only updates local
// memory. A failed transaction requires closing the candidate connection.
func (s *Service) AdoptCurrent(ctx context.Context, assignment Assignment, credential domain.CredentialID, adopt func() bool) (bool, error) {
	identity := assignment.Identity
	var adopted bool
	err := s.WriteTx(ctx, identity.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspace, err := s.Store.LockCredential(txCtx, tx, identity.TenantID, credential)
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

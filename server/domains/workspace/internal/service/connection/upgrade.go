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
)

// CheckMachineUpgrade holds the registration and credential locks through the
// instance check. An outdated handshake must not displace a working daemon.
func (s *Service) CheckMachineUpgrade(ctx context.Context, in AllocateInput) error {
	if in.CredentialID.IsZero() {
		return shared.Forbidden()
	}
	return s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		instance, err := s.lockMachine(txCtx, tx, in)
		if err != nil {
			return err
		}
		if err = s.Store.CheckDaemonInstance(txCtx, tx, instance); err != nil {
			return err
		}
		_, err = s.Store.GetInstallationID(txCtx, tx)
		return err
	})
}

// lockMachine requires an authorized binding for the claimed workspace before
// either allocating an epoch or checking an outdated handshake.
func (s *Service) lockMachine(ctx context.Context, tx db.Tx, in AllocateInput) (store.AllocateDaemonInput, error) {
	instance, err := in.machineInstance()
	if err != nil {
		return store.AllocateDaemonInput{}, err
	}
	locked, err := LockDaemon(ctx, tx, s.Base, in.TenantID, in.CredentialID)
	if err != nil {
		return store.AllocateDaemonInput{}, err
	}
	if locked != in.WorkspaceID {
		return store.AllocateDaemonInput{}, apperr.New(apperr.KindPermissionDenied, public.CodeWorkspaceMismatch, "connection is not bound to this Workspace")
	}
	return instance, nil
}

func (in AllocateInput) machineInstance() (store.AllocateDaemonInput, error) {
	if in.TenantID == uuid.Nil() || in.CredentialID.IsZero() {
		return store.AllocateDaemonInput{}, shared.Forbidden()
	}
	id, err := domain.NormalizeDaemonInstanceID(in.InstanceID)
	if err != nil {
		return store.AllocateDaemonInput{}, err
	}
	return store.AllocateDaemonInput{TenantID: in.TenantID, WorkspaceID: in.WorkspaceID, InstanceID: id}, nil
}

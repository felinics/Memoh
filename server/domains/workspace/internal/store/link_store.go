package store

import (
	"context"
	"errors"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// DaemonAssignment is the allocated daemon boot and connection epoch.
type DaemonAssignment struct {
	StartSequence uint64
	Epoch         uint64
}

// AllocateDaemonInput identifies one accepted connection of a daemon instance.
type AllocateDaemonInput struct {
	TenantID    uuid.UUID
	WorkspaceID public.WorkspaceID
	InstanceID  string
}

// AllocateDaemon allocates a stable boot for instanceID and advances the
// Workspace epoch. The Workspace runtime row is locked for the whole read and
// write sequence, so concurrent handshakes cannot allocate the same boot.
//
// A new instance becomes the current one. An instance that was replaced is
// refused with public.CodeSuperseded: it must not become current again.
func (s *Store) AllocateDaemon(ctx context.Context, tx db.Tx, input AllocateDaemonInput) (DaemonAssignment, error) {
	instanceID, err := domain.NormalizeDaemonInstanceID(input.InstanceID)
	if err != nil {
		return DaemonAssignment{}, err
	}
	conn := raw.UnwrapTx(tx)
	workspace := sqlcgen.EnsureWorkspaceRuntimeParams{TenantID: input.TenantID, WorkspaceID: input.WorkspaceID.UUID()}
	if err = s.q.EnsureWorkspaceRuntime(ctx, conn, workspace); err != nil {
		return DaemonAssignment{}, translateError(err)
	}
	runtime, err := s.q.LockWorkspaceRuntime(ctx, conn, sqlcgen.LockWorkspaceRuntimeParams(workspace))
	if err != nil {
		return DaemonAssignment{}, translateError(err)
	}
	seq, err := s.q.GetDaemonBootSequence(ctx, conn, sqlcgen.GetDaemonBootSequenceParams{
		TenantID: input.TenantID, WorkspaceID: input.WorkspaceID.UUID(), InstanceID: instanceID,
	})
	if err == nil && (runtime.CurrentInstanceID == nil || *runtime.CurrentInstanceID != instanceID) {
		return DaemonAssignment{}, public.ErrSuperseded()
	}
	if errors.Is(err, pgx.ErrNoRows) {
		seq, err = s.q.NextDaemonBootSequence(ctx, conn, sqlcgen.NextDaemonBootSequenceParams(workspace))
		if err == nil {
			err = s.q.InsertDaemonInstance(ctx, conn, sqlcgen.InsertDaemonInstanceParams{
				TenantID: input.TenantID, WorkspaceID: input.WorkspaceID.UUID(), InstanceID: instanceID,
				BootSequence: seq,
			})
		}
	}
	if err != nil {
		return DaemonAssignment{}, translateError(err)
	}
	epoch, err := s.q.AdoptDaemonInstance(ctx, conn, sqlcgen.AdoptDaemonInstanceParams{
		TenantID: input.TenantID, WorkspaceID: input.WorkspaceID.UUID(), CurrentInstanceID: &instanceID,
	})
	if err != nil {
		return DaemonAssignment{}, translateError(err)
	}
	if seq <= 0 || epoch <= 0 {
		return DaemonAssignment{}, apperr.New(apperr.KindInternal, public.CodeStoreFailed, "database returned an invalid daemon assignment")
	}
	return DaemonAssignment{StartSequence: uint64(seq), Epoch: uint64(epoch)}, nil
}

// CheckCurrentBoot fails with public.CodeSuperseded if a daemon run later than
// bootSequence has connected, and keeps one from connecting until tx ends.
func (s *Store) CheckCurrentBoot(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, bootSequence uint64) error {
	conn := raw.UnwrapTx(tx)
	instanceID, err := s.q.ShareLockCurrentInstance(ctx, conn, sqlcgen.ShareLockCurrentInstanceParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID()})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && instanceID == nil) {
		return nil
	}
	if err != nil {
		return translateError(err)
	}
	current, err := s.q.GetDaemonBootSequence(ctx, conn, sqlcgen.GetDaemonBootSequenceParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID(), InstanceID: *instanceID})
	if err != nil {
		return translateError(err)
	}
	if current > 0 && uint64(current) > bootSequence {
		return public.ErrSuperseded()
	}
	return nil
}

// LockGeneration locks the runtime row of a Workspace and reports whether
// epoch belongs to the latest connection that sent its Hello. A later
// handshake without a Hello does not count, because it may never be completed.
func (s *Store) LockGeneration(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, epoch uint64) (bool, error) {
	runtime, err := s.q.LockWorkspaceRuntime(ctx, raw.UnwrapTx(tx), sqlcgen.LockWorkspaceRuntimeParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID()})
	if err != nil {
		return false, translateError(err)
	}
	return runtime.ConnectionGeneration > 0 && uint64(runtime.ConnectionGeneration) == epoch, nil
}

// GetInstallationID returns the ID generated once for this database.
func (s *Store) GetInstallationID(ctx context.Context, tx db.Tx) (uuid.UUID, error) {
	id, err := s.q.GetInstallationID(ctx, raw.UnwrapTx(tx))
	if err != nil {
		return uuid.Nil(), apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to read the installation ID")
	}
	return id, nil
}

// AdvanceGeneration makes epoch the connection generation of a Workspace. It returns false if a later connection has
// been activated.
func (s *Store) AdvanceGeneration(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, epoch uint64) (bool, error) {
	if epoch > domain.MaxBootSequence {
		return false, apperr.FieldError(public.CodeInvalidInput, "invalid connection epoch", "epoch", apperr.ViolationInvalidFormat, "epoch must fit PostgreSQL BIGINT")
	}
	advanced, err := s.q.AdvanceConnectionGeneration(ctx, raw.UnwrapTx(tx), sqlcgen.AdvanceConnectionGenerationParams{
		TenantID: tenantID, WorkspaceID: workspaceID.UUID(), Generation: int64(epoch),
	})
	return advanced > 0, translateError(err)
}

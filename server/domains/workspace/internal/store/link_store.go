package store

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// killPageSize is how many terminals one query of ListTerminalsToKill reads.
const killPageSize = 500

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
	Now         time.Time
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
	now := input.Now
	if now.IsZero() {
		now = time.Now().UTC()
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
				BootSequence: seq, CreatedAt: now,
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

// LoseUnreportedTerminals ends the unfinished terminals bound to a boot before
// bootSequence as lost and returns them. It leaves out the terminals in
// reported, those with an undelivered result, and those whose spawn was never
// sent. All conditions are part of one update, so a terminal that changes at
// the same time is judged by its new state.
func (s *Store) LoseUnreportedTerminals(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, bootSequence uint64, reported []domain.TerminalID, now time.Time) ([]domain.Terminal, error) {
	if bootSequence == 0 || bootSequence > domain.MaxBootSequence {
		return nil, invalidBootSequence()
	}
	rows, err := s.q.LoseUnreportedTerminals(ctx, raw.UnwrapTx(tx), sqlcgen.LoseUnreportedTerminalsParams{
		TenantID: tenantID, WorkspaceID: workspaceID.UUID(), BootSequence: int64(bootSequence), ReportedIds: terminalUUIDs(reported), FinishedAt: &now,
	})
	if err != nil {
		return nil, translateError(err)
	}
	return toTerminals(rows, nil)
}

// ListTerminalsToKill returns the unfinished terminals with a kill request
// whose command may have been sent.
func (s *Store) ListTerminalsToKill(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, sequence uint64, live []domain.TerminalID) ([]domain.Terminal, error) {
	if sequence == 0 || sequence > domain.MaxBootSequence {
		return nil, invalidBootSequence()
	}
	params := sqlcgen.ListTerminalsToKillParams{StartSequence: int64(sequence), LiveIds: terminalUUIDs(live), TenantID: tenantID, WorkspaceID: workspaceID.UUID(), PageSize: killPageSize}
	var terminals []domain.Terminal
	for {
		page, err := toTerminals(s.q.ListTerminalsToKill(ctx, raw.UnwrapTx(tx), params))
		if err != nil {
			return nil, err
		}
		terminals = append(terminals, page...)
		if len(page) < killPageSize {
			return terminals, nil
		}
		params.AfterID = page[len(page)-1].ID.UUID()
	}
}

// ListFinishedAmong returns the terminals in ids that have a result.
func (s *Store) ListFinishedAmong(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, ids []domain.TerminalID) ([]domain.Terminal, error) {
	rows, err := s.q.ListFinishedAmong(ctx, raw.UnwrapTx(tx), sqlcgen.ListFinishedAmongParams{TenantID: tenantID, WorkspaceID: workspaceID.UUID(), TerminalIds: terminalUUIDs(ids)})
	return toTerminals(rows, err)
}

// GetInstallationID returns the ID generated once for this database.
func (s *Store) GetInstallationID(ctx context.Context, tx db.Tx) (uuid.UUID, error) {
	id, err := s.q.GetInstallationID(ctx, raw.UnwrapTx(tx))
	if err != nil {
		return uuid.Nil(), apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to read the installation ID")
	}
	return id, nil
}

// MarkTerminalsUnresolved records that the daemon holds an undelivered result
// of the unfinished terminals in ids that belong to workspaceID.
func (s *Store) MarkTerminalsUnresolved(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, ids []domain.TerminalID, now time.Time) error {
	return translateError(s.q.MarkTerminalsUnresolved(ctx, raw.UnwrapTx(tx), sqlcgen.MarkTerminalsUnresolvedParams{
		TenantID: tenantID, WorkspaceID: workspaceID.UUID(), TerminalIds: terminalUUIDs(ids), ReportedAt: &now,
	}))
}

// terminalUUIDs never returns nil, which PostgreSQL would read as NULL and
// match nothing against.
func terminalUUIDs(ids []domain.TerminalID) []uuid.UUID {
	raws := make([]uuid.UUID, len(ids))
	for i, id := range ids {
		raws[i] = id.UUID()
	}
	return raws
}

func toTerminals(rows []sqlcgen.WsTerminal, err error) ([]domain.Terminal, error) {
	if err != nil {
		return nil, translateError(err)
	}
	terminals := make([]domain.Terminal, len(rows))
	for i, row := range rows {
		terminals[i] = toTerminal(row)
	}
	return terminals, nil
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

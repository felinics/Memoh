// Package store is the terminal PostgreSQL persistence boundary.
package store

import (
	"context"
	"errors"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// Store persists Workspaces, terminal records, and daemon connection state.
type Store struct{ q *sqlcgen.Queries }

// SetWorkspaceAccessInput carries the resolved grant mutation written for one member on a workspace.
type SetWorkspaceAccessInput struct {
	RestrictTeam bool
	WorkspaceID  public.WorkspaceID
	User         uuid.UUID
	Access       string
}

func New() *Store { return &Store{q: sqlcgen.New()} }

func (s *Store) InsertWorkspace(ctx context.Context, tx db.Tx, workspace domain.Registration) (domain.Registration, error) {
	row, err := s.q.InsertWorkspace(ctx, raw.UnwrapTx(tx), sqlcgen.InsertWorkspaceParams{
		ID: workspace.ID.UUID(), TenantID: workspace.TenantID, Name: workspace.Name, CreatedAt: workspace.CreatedAt, OwnerUserID: workspace.Owner, Provider: string(workspace.Provider),
	})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

func (s *Store) GetWorkspace(ctx context.Context, r db.Reader, tenantID uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	row, err := s.q.GetWorkspace(ctx, raw.UnwrapReader(r), sqlcgen.GetWorkspaceParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

// LockRegistration serializes management writes without blocking the key
// share locks taken by new process records on their parent registration.
func (s *Store) LockRegistration(ctx context.Context, tx db.Tx, tenant uuid.UUID, id public.WorkspaceID) (domain.Registration, error) {
	row, err := s.q.LockRegistration(ctx, raw.UnwrapTx(tx), sqlcgen.LockRegistrationParams{TenantID: tenant, ID: id.UUID()})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	return toRegistration(row), nil
}

// UpdateRegistration writes a change under the registration lock.
func (s *Store) UpdateRegistration(ctx context.Context, tx db.Tx, w domain.Registration) (domain.Registration, error) {
	conn := raw.UnwrapTx(tx)
	row, err := s.q.UpdateRegistration(ctx, conn, sqlcgen.UpdateRegistrationParams{ID: w.ID.UUID(), TenantID: w.TenantID, Name: w.Name, Lifecycle: string(w.Lifecycle), AccessRevision: w.AccessRevision})
	if err != nil {
		return domain.Registration{}, translateError(err)
	}
	if w.Lifecycle == domain.Deleted {
		if err = s.q.DeleteWorkspaceGrants(ctx, conn, sqlcgen.DeleteWorkspaceGrantsParams{TenantID: w.TenantID, WorkspaceID: w.ID.UUID()}); err != nil {
			return domain.Registration{}, translateError(err)
		}
	}
	return toRegistration(row), nil
}

func (s *Store) ListWorkspaces(ctx context.Context, r db.Reader, tenantID uuid.UUID, v domain.Visibility, cursor *uuid.UUID, backward bool, limit int32) ([]domain.Registration, error) {
	conn := raw.UnwrapReader(r)
	var rows []sqlcgen.WsWorkspace
	var err error
	switch {
	case cursor == nil:
		rows, err = s.q.ListWorkspacesFirst(ctx, conn, sqlcgen.ListWorkspacesFirstParams{TenantID: tenantID, PageLimit: limit, Team: v.Team, Viewer: v.Viewer, TeamSubject: v.TeamSubject})
	case backward:
		rows, err = s.q.ListWorkspacesAscSeek(ctx, conn, sqlcgen.ListWorkspacesAscSeekParams{TenantID: tenantID, ID: *cursor, PageLimit: limit, Team: v.Team, Viewer: v.Viewer, TeamSubject: v.TeamSubject})
	default:
		rows, err = s.q.ListWorkspacesDescSeek(ctx, conn, sqlcgen.ListWorkspacesDescSeekParams{TenantID: tenantID, ID: *cursor, PageLimit: limit, Team: v.Team, Viewer: v.Viewer, TeamSubject: v.TeamSubject})
	}
	if err != nil {
		return nil, translateError(err)
	}
	items := make([]domain.Registration, len(rows))
	for i, row := range rows {
		items[i] = toRegistration(row)
	}
	return items, nil
}

// InsertTerminal refuses collisions. It never returns another execution to the caller.
func (s *Store) InsertTerminal(ctx context.Context, tx db.Tx, terminal domain.Terminal) (domain.Terminal, error) {
	if terminal.BootSequence == 0 || terminal.BootSequence > domain.MaxBootSequence {
		return domain.Terminal{}, invalidBootSequence()
	}
	conn := raw.UnwrapTx(tx)
	row, err := s.q.InsertTerminal(ctx, conn, sqlcgen.InsertTerminalParams{
		ID: terminal.ID.UUID(), TenantID: terminal.TenantID, WorkspaceID: terminal.WorkspaceID.UUID(), CredentialID: terminal.CredentialID.UUID(),
		PtyRows: terminal.PTY.Rows, PtyCols: terminal.PTY.Cols, ProcessRef: string(terminal.Ref), BootSequence: int64(terminal.BootSequence),
		SpawnMayHaveBeenSent: terminal.SpawnMayHaveBeenSent, KillRequested: terminal.KillRequested, CreatedAt: terminal.CreatedAt,
	})
	if err != nil {
		return domain.Terminal{}, translateError(err)
	}
	return toTerminal(row), nil
}

func (s *Store) GetTerminal(ctx context.Context, r db.Reader, tenantID uuid.UUID, id domain.TerminalID) (domain.Terminal, error) {
	row, err := s.q.GetTerminal(ctx, raw.UnwrapReader(r), sqlcgen.GetTerminalParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.Terminal{}, translateError(err)
	}
	return toTerminal(row), nil
}

// CheckOutputSource checks the recorded execution and its live credential in one snapshot.
func (s *Store) CheckOutputSource(ctx context.Context, r db.Reader, source domain.Terminal) error {
	_, err := s.q.CheckOutputSource(ctx, raw.UnwrapReader(r), sqlcgen.CheckOutputSourceParams{
		TenantID: source.TenantID, WorkspaceID: source.WorkspaceID.UUID(),
		TerminalID: source.ID.UUID(), CredentialID: source.CredentialID.UUID(),
	})
	return translateError(err)
}

// LockTerminal returns a terminal and locks its row until tx ends.
func (s *Store) LockTerminal(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.TerminalID) (domain.Terminal, error) {
	row, err := s.q.LockTerminal(ctx, raw.UnwrapTx(tx), sqlcgen.LockTerminalParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.Terminal{}, translateError(err)
	}
	return toTerminal(row), nil
}

// MarkSpawnSent claims one attempt without changing the original daemon boot.
func (s *Store) MarkSpawnSent(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.TerminalID, bootSequence uint64) (domain.Terminal, error) {
	if bootSequence == 0 || bootSequence > domain.MaxBootSequence {
		return domain.Terminal{}, invalidBootSequence()
	}
	row, err := s.q.MarkSpawnSent(ctx, raw.UnwrapTx(tx), sqlcgen.MarkSpawnSentParams{TenantID: tenantID, ID: id.UUID(), BootSequence: int64(bootSequence)})
	if err != nil {
		return domain.Terminal{}, translateError(err)
	}
	return toTerminal(row), nil
}

// RequestKill records a kill request on an unfinished terminal.
func (s *Store) RequestKill(ctx context.Context, tx db.Tx, tenantID uuid.UUID, id domain.TerminalID) (domain.Terminal, error) {
	row, err := s.q.RequestKill(ctx, raw.UnwrapTx(tx), sqlcgen.RequestKillParams{TenantID: tenantID, ID: id.UUID()})
	if err != nil {
		return domain.Terminal{}, translateError(err)
	}
	return toTerminal(row), nil
}

// FinalizeTerminal stores the first result of a terminal of workspaceID with
// the ID of the daemon event it came from, if any, and
// returns the stored one for later calls. A terminal of another Workspace is
// reported as not found.
func (s *Store) FinalizeTerminal(ctx context.Context, tx db.Tx, tenantID uuid.UUID, workspaceID public.WorkspaceID, id domain.TerminalID, eventID string, result domain.TerminalResult) (domain.Terminal, bool, error) {
	conn := raw.UnwrapTx(tx)
	resultValue := string(result.Result)
	row, err := s.q.FinalizeTerminal(ctx, conn, sqlcgen.FinalizeTerminalParams{
		TenantID: tenantID, WorkspaceID: workspaceID.UUID(), ID: id.UUID(), Result: &resultValue, ExitCode: result.ExitCode,
		Signal: optionalString(result.Signal), FailureReason: optionalString(result.FailureReason),
		StdoutOffset: result.StdoutOffset, StderrOffset: result.StderrOffset,
		OutputMayBeIncomplete: result.OutputMayBeIncomplete, FinishedAt: &result.FinishedAt,
		FinalEventID: optionalString(eventID),
	})
	if err == nil {
		return toTerminal(row), true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return domain.Terminal{}, false, translateError(err)
	}
	existing, getErr := s.q.GetTerminal(ctx, conn, sqlcgen.GetTerminalParams{TenantID: tenantID, ID: id.UUID()})
	if getErr != nil {
		return domain.Terminal{}, false, translateError(getErr)
	}
	if existing.WorkspaceID != workspaceID.UUID() {
		return domain.Terminal{}, false, public.ErrNotFound()
	}
	return toTerminal(existing), false, nil
}

func invalidBootSequence() error {
	return apperr.FieldError(public.CodeInvalidInput, "invalid daemon boot sequence", "boot_sequence", apperr.ViolationInvalidFormat, "boot_sequence must fit PostgreSQL BIGINT")
}

func toRegistration(row sqlcgen.WsWorkspace) domain.Registration {
	return domain.Registration{Lifecycle: domain.Lifecycle(row.Lifecycle), AccessRevision: row.AccessRevision, Provider: domain.Provider(row.Provider), Owner: row.OwnerUserID, ID: public.WorkspaceIDFromUUID(row.ID), TenantID: row.TenantID, Name: row.Name, CreatedAt: row.CreatedAt}
}

func toTerminal(row sqlcgen.WsTerminal) domain.Terminal {
	terminal := domain.Terminal{
		CredentialID:    domain.CredentialIDFromUUID(row.CredentialID),
		AccessRevokedAt: row.AccessRevokedAt,
		PTY:             domain.PTYSize{Rows: row.PtyRows, Cols: row.PtyCols},
		ID:              domain.TerminalIDFromUUID(row.ID), TenantID: row.TenantID, WorkspaceID: public.WorkspaceIDFromUUID(row.WorkspaceID),
		BootSequence:         uint64(row.BootSequence), //nolint:gosec // G115: boot_sequence is a positive BIGINT enforced by PostgreSQL.
		SpawnMayHaveBeenSent: row.SpawnMayHaveBeenSent,
		KillRequested:        row.KillRequested, CreatedAt: row.CreatedAt, UnresolvedReported: row.UnresolvedReportedAt != nil,
	}
	if row.FinalEventID != nil {
		terminal.FinalEventID = *row.FinalEventID
	}
	terminal.Ref = public.ProcessRef(row.ProcessRef)
	if row.Result != nil {
		result := domain.TerminalResult{
			Result: domain.Result(*row.Result), ExitCode: row.ExitCode, StdoutOffset: row.StdoutOffset,
			StderrOffset: row.StderrOffset, OutputMayBeIncomplete: row.OutputMayBeIncomplete,
		}
		if row.Signal != nil {
			result.Signal = *row.Signal
		}
		if row.FailureReason != nil {
			result.FailureReason = *row.FailureReason
		}
		if row.FinishedAt != nil {
			result.FinishedAt = *row.FinishedAt
		}
		terminal.Result = &result
	}
	return terminal
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func translateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return public.ErrNotFound()
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgerrcode.UniqueViolation {
		return apperr.Wrap(err, apperr.KindConflict, public.CodeConflict, "terminal resource already exists")
	}
	return apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to execute terminal database operation")
}

func (s *Store) WorkspaceGrant(ctx context.Context, r db.Reader, tenant uuid.UUID, id public.WorkspaceID, user uuid.UUID) (domain.Grant, error) {
	row, err := s.q.WorkspaceGrant(ctx, raw.UnwrapReader(r), sqlcgen.WorkspaceGrantParams{TenantID: tenant, WorkspaceID: id.UUID(), UserID: user})
	if err != nil {
		return domain.Grant{}, translateError(err)
	}
	return domain.Grant{RestrictTeam: row.RestrictTeam, Denied: row.Denied, Write: row.CanWrite, Execute: row.CanExecute}, nil
}

func (s *Store) SetWorkspaceAccess(ctx context.Context, tx db.Tx, tenant uuid.UUID, in SetWorkspaceAccessInput) error {
	conn := raw.UnwrapTx(tx)
	var err error
	if in.Access == domain.InheritAccess {
		err = s.q.DeleteWorkspaceGrant(ctx, conn, sqlcgen.DeleteWorkspaceGrantParams{TenantID: tenant, UserID: in.User, WorkspaceID: in.WorkspaceID.UUID()})
	} else {
		err = s.q.SetWorkspaceGrant(ctx, conn, sqlcgen.SetWorkspaceGrantParams{TenantID: tenant, UserID: in.User, WorkspaceID: in.WorkspaceID.UUID(), CanWrite: in.Access == domain.WriteAccess || in.Access == domain.WriteExecuteAccess, CanExecute: in.Access == domain.ExecuteAccess || in.Access == domain.WriteExecuteAccess, Denied: in.Access == domain.NoAccess, RestrictTeam: in.RestrictTeam})
	}
	if err != nil {
		return translateError(err)
	}
	return nil
}

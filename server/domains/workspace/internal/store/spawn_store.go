package store

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

// FinalizeUnsentSpawn records the outcome of a locked, unsent command.
func (s *Store) FinalizeUnsentSpawn(ctx context.Context, tx db.Tx, terminal domain.Terminal, result domain.TerminalResult) (domain.Terminal, error) {
	outcome := string(result.Result)
	row, err := s.q.FinalizeUnsentSpawn(ctx, raw.UnwrapTx(tx), sqlcgen.FinalizeUnsentSpawnParams{
		TenantID: terminal.TenantID, WorkspaceID: terminal.WorkspaceID.UUID(), ID: terminal.ID.UUID(),
		Result: &outcome, FailureReason: optionalString(result.FailureReason), FinishedAt: &result.FinishedAt,
	})
	if err != nil {
		return domain.Terminal{}, translateError(err)
	}
	return toTerminal(row), nil
}

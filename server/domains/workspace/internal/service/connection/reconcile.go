package connection

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Snapshot is what a daemon run reported in the Hello of one connection.
type Snapshot struct {
	TenantID      uuid.UUID
	CredentialID  domain.CredentialID
	StartSequence uint64
	Epoch         uint64
	// Live lists the terminals the run is executing, and Undelivered those whose result it still holds.
	Live, Undelivered []domain.TerminalID
	// Complete reports that no terminal is missing from the two lists.
	Complete bool
}

// Reconcile compares the stored terminals with a snapshot and returns the terminals the daemon must be told to end:
// those with a kill request, and those it executes although they have a result. Call it once the connection has the
// route. A kill requested earlier is then found here, and a later one finds the route.
//
// Only a complete snapshot can show that a terminal is gone. A terminal bound to an earlier run ends as lost if the
// snapshot does not contain it. A snapshot changes nothing once a later connection has sent its Hello.
func (s *Service) Reconcile(ctx context.Context, in Snapshot) ([]domain.Terminal, error) {
	var notices []domain.Terminal
	err := s.WriteTx(ctx, in.TenantID, func(txCtx context.Context, tx db.Tx) error {
		workspaceID, err := s.Store.LockCredential(txCtx, tx, in.TenantID, in.CredentialID)
		if err != nil {
			return err
		}
		latest, err := s.Store.LockGeneration(txCtx, tx, in.TenantID, workspaceID, in.Epoch)
		if err != nil || !latest {
			return err
		}
		if in.Complete {
			if err = s.loseUnreported(txCtx, tx, workspaceID, in); err != nil {
				return err
			}
		}
		if notices, err = s.Store.ListTerminalsToKill(txCtx, tx, in.TenantID, workspaceID, in.StartSequence, in.Live); err != nil {
			return err
		}
		finished, err := s.Store.ListFinishedAmong(txCtx, tx, in.TenantID, workspaceID, in.Live)
		notices = append(notices, finished...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return notices, nil
}

func (s *Service) loseUnreported(ctx context.Context, tx db.Tx, workspaceID public.WorkspaceID, in Snapshot) error {
	reported := append(append([]domain.TerminalID{}, in.Live...), in.Undelivered...)
	lost, err := s.Store.LoseUnreportedTerminals(ctx, tx, in.TenantID, workspaceID, in.StartSequence, reported, s.Now())
	if err != nil {
		return err
	}
	for _, terminal := range lost {
		if err := shared.PublishResult(ctx, tx, s.events, terminal); err != nil {
			return err
		}
	}
	return nil
}

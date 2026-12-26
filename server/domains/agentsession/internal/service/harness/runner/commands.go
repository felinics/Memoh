package runner

import (
	"context"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func (t *turn) appendProgress(ctx context.Context, id, text string) error {
	if strings.TrimSpace(id) == "" {
		return turncontrol.Invalid("message_id", apperr.ViolationRequired, "missing progress command ID")
	}
	note, err := turncontrol.ProgressNote(text)
	if err != nil {
		return err
	}
	return t.locked(ctx, t.store, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		return statemachine.AppendProgressTx(ctx, tx, t.store, current, id, note)
	})
}

func (t *turn) applyModelControl(ctx context.Context, machine domain.AgentStateMachine, cmd turncontrol.Command) error {
	phase := "running"
	if cmd.Kind == turncontrol.CommandCompact {
		phase = "compacting"
	}
	if err := t.turns.SetPhase(ctx, t.lease, phase); err != nil {
		return err
	}
	var err error
	switch cmd.Kind {
	case turncontrol.CommandResume:
		_, err = machine.Resume(ctx, domain.ResumeReasonUserRequest)
	case turncontrol.CommandCompact:
		_, err = machine.Compact(ctx, *cmd.Resume)
	case turncontrol.CommandConfig:
		// Re-resolve at the worker's head, then release the reader before binding.
		var changes domain.SettingsChanges
		err = db.WithinTenantReadOpts(ctx, t.pool, t.lease.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
			current, readErr := t.store.GetSession(ctx, r, t.lease.TenantID, t.lease.SessionID)
			if readErr != nil {
				return readErr
			}
			changes, readErr = turncontrol.ConfigChangesLocked(ctx, t.store, r, current, cmd)
			return readErr
		})
		if err != nil {
			return err
		}
		_, err = machine.Configure(ctx, changes, *cmd.Resume)
	default:
		return turncontrol.Invalid("action", apperr.ViolationInvalidEnum, "expected a model control")
	}
	return err
}

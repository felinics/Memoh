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

func (t *turn) appendProgress(ctx context.Context, id string, in turncontrol.Input) error {
	if strings.TrimSpace(id) == "" {
		return turncontrol.Invalid("message_id", apperr.ViolationRequired, "missing progress command ID")
	}
	note, err := turncontrol.ProgressNote(in.Command.Text)
	if err != nil {
		return err
	}
	return t.lockedInput(ctx, in, func(ctx context.Context, tx db.Tx, current domain.Session) error {
		return statemachine.AppendProgressTx(ctx, tx, t.store, current, id, note)
	})
}

func (t *turn) applyModelControl(ctx context.Context, machine domain.AgentStateMachine, cmd turncontrol.Command) (int64, error) {
	phase := "running"
	if cmd.Kind == turncontrol.CommandCompact {
		phase = "compacting"
	}
	if err := t.setPhase(ctx, phase); err != nil {
		return 0, err
	}
	switch cmd.Kind {
	case turncontrol.CommandResume:
		return machine.Resume(ctx, domain.ResumeReasonUserRequest)
	case turncontrol.CommandCompact:
		return machine.Compact(ctx, cmd.Resume)
	case turncontrol.CommandConfig:
		// Re-resolve at the worker's head, then release the reader before binding.
		var changes domain.SettingsChanges
		err := db.WithinTenantReadOpts(ctx, t.pool, t.lease.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
			current, readErr := t.store.GetSession(ctx, r, t.lease.TenantID, t.lease.SessionID)
			if readErr != nil {
				return readErr
			}
			changes, readErr = turncontrol.ConfigChangesLocked(ctx, t.store, r, current, cmd)
			if readErr != nil {
				return readErr
			}
			return t.checkSubagentConfigParentWorkspace(ctx, r, current, changes.Cwd)
		})
		if err != nil {
			return 0, err
		}
		return machine.Configure(ctx, changes, cmd.Resume)
	default:
		return 0, turncontrol.Invalid("action", apperr.ViolationInvalidEnum, "expected a model control")
	}
}

func (t *turn) checkSubagentConfigParentWorkspace(
	ctx context.Context,
	r db.Reader,
	current domain.Session,
	childCwd *domain.WorkspaceCwd,
) error {
	if current.SessionType != domain.SessionTypeSubagent || current.ParentSessionID == nil ||
		childCwd == nil || strings.TrimSpace(childCwd.EnvironmentID) == "" {
		return nil
	}
	parent, err := t.store.GetSession(ctx, r, current.TenantID, *current.ParentSessionID)
	if err != nil {
		return err
	}
	parentSettings, err := turncontrol.SettingsAtHeadLocked(ctx, t.store, r, parent)
	if err != nil {
		return err
	}
	return turncontrol.CheckSubagentWorkspaceBinding(parentSettings.Cwd, childCwd)
}

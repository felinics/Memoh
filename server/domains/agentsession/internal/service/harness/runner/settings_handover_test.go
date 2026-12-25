package runner

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestSettingsHandoverAfterFailedTurn(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	st := store.New()
	ctx := t.Context()
	tenant := uuid.NewV7()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "original"}
	first := turncontrol.Input{Actor: uuid.NewV7(), Conversation: uuid.NewV7(), Settings: &settings, Text: "hello"}
	id, err := turncontrol.SessionID(tenant, first.Actor, first.Conversation.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: id}
	lease := store.TurnLease{TurnKey: key}
	appendAndClose := func(worker *turn, st *store.Store, payload domain.CommitPayload) {
		t.Helper()
		if err := worker.locked(ctx, worker.owner, func(ctx context.Context, tx db.Tx, current domain.Session) error {
			_, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: id, Fence: current.Fence(), ExpectedMainTrackIndex: &current.MainTrackCommitIndex,
				Commits: []store.CommitInput{{Payload: payload}},
			})
			if err != nil {
				return err
			}
			_, err = worker.owner.StopTurn(ctx, tx, worker.stopParams())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	user := turn{pool: pool, store: st, owner: st, lease: lease, messageID: "first"}
	if err := user.open(ctx, first, store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: user.messageID}}}); err != nil {
		t.Fatal(err)
	}
	failure := domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "previous failure"}
	appendAndClose(&user, st, failure)

	worker := turn{pool: pool, store: st, owner: st, lease: lease, messageID: "switch"}
	view := store.TurnSnapshot{Pending: []store.TurnControl{{MessageID: worker.messageID, ExpectedTurnClock: user.session.TurnClock}}}
	command := turncontrol.Input{Command: &turncontrol.Command{Kind: turncontrol.CommandConfig, Model: "next", Resume: new(false)}}
	if err := worker.open(ctx, command, view); err != nil {
		t.Fatal(err)
	}
	updated := settings
	updated.Model = command.Command.Model
	source := controlSource(worker.messageID)
	appendAndClose(&worker, st.WithControl(source), updated)

	// The queue still holds the command at its admission clock because Finish was lost.
	next := turn{pool: pool, store: st, owner: st, lease: lease, messageID: worker.messageID}
	if err := next.open(ctx, command, view); err != nil {
		t.Fatal(err)
	}
	if next.session.TurnOpen || next.session.TurnClock != 2 || next.resultCode != "" {
		t.Fatalf("switch handover: open=%t clock=%d code=%q", next.session.TurnOpen, next.session.TurnClock, next.resultCode)
	}
	if err := pool.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		receipt, found, err := st.FindInput(ctx, r, tenant, id, source)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("missing switch receipt")
		}
		saved, ok := receipt.Payload.(domain.LlmSettingsSnapshotPayload)
		if !ok || saved.Model != updated.Model || receipt.CommitIndex != next.session.HeadCommitIndex {
			t.Errorf("wrong switch receipt: type=%T model=%q index=%d", receipt.Payload, saved.Model, receipt.CommitIndex)
		}
		state, err := turncontrol.StateAtHead(ctx, st, r, next.session)
		if err == nil && (state.Stage != domain.StateStageCompletedFailure || state.FailureReason != failure.Message) {
			t.Errorf("settings replaced the preceding failure: %+v", state)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

package integration_test

import (
	"context"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

func TestToolInstanceHistory(t *testing.T) {
	_, pools, st := openTestEnv(t)
	tenant, id := uuid.NewV7(), public.NewSessionID()
	err := pools.Worker.WithinTenantTx(t.Context(), tenant, nil, func(ctx context.Context, tx db.Tx) error {
		session, createErr := st.CreateSession(ctx, tx, store.CreateSessionParams{TenantID: tenant, ID: id})
		if createErr != nil {
			return createErr
		}
		appendPart := func(p domain.CommitPayload) error {
			_, err := st.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: id, Fence: session.Fence(), AllowClosedTurn: true,
				Commits: []store.CommitInput{{Payload: p}},
			})
			return err
		}
		a := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "a", Name: "run"}
		b := domain.PendingToolCall{InstanceID: domain.NewToolInstanceID(), CallID: "b", Name: "run"}
		for _, p := range []domain.CommitPayload{
			domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolACP},
			domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{a, b}},
			domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, Message: "stopped"},
		} {
			if err := appendPart(p); err != nil {
				return err
			}
		}
		if err := appendPart(domain.CompletedToolPayload{Call: b.ToolCall()}); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("reuse of cleared second pending instance: %v", err)
		}
		b.InstanceID = domain.NewToolInstanceID()
		if err := appendPart(domain.CompletedToolPayload{Call: b.ToolCall()}); err != nil {
			t.Fatalf("reused upstream call ID with a fresh instance: %v", err)
		}
		a.InstanceID = domain.NewToolInstanceID()
		pending := domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{a, b}}
		if err := appendPart(pending); !hasErrCode(err, public.CodeClockConflict) {
			t.Fatalf("reuse of a completed instance in a batch: %v", err)
		}
		session, err := st.RevertTo(ctx, tx, store.RevertToParams{
			TenantID: tenant, SessionID: id, Fence: session.Fence(), AllowClosedTurn: true, TargetCommitIndex: 1,
		})
		if err != nil {
			return err
		}
		return appendPart(pending)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCommitPageSkipsOffPagePayloads(t *testing.T) {
	_, pools, st := openTestEnv(t)
	ctx := t.Context()
	tenant, id := uuid.NewV7(), public.NewSessionID()
	tx, err := pools.App.RawPool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant.String()); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO public.agent_sessions (tenant_id, id) VALUES ($1, $2)`, tenant, id.UUID()); err != nil {
		t.Fatal(err)
	}
	// The middle group satisfies the database envelope but cannot be decoded.
	if _, err = tx.Exec(ctx, `INSERT INTO public.agent_session_commits
	    (id, tenant_id, agent_session_id, commit_index, part_index, commit_type, payload)
	    SELECT uuidv7(), $1, $2, g, p, body->>'type', body FROM (VALUES
	        (1, 0, '{"type":"Resume"}'::jsonb),
	        (1, 1, '{"type":"Snapshot.PendingTools","calls":[]}'),
	        (2, 0, '{"type":"Snapshot.PendingTools","calls":[]}'),
	        (3, 0, '{"type":"Resume","reason":[]}'),
	        (4, 0, '{"type":"Snapshot.PendingTools","calls":[]}'),
	        (5, 0, '{"type":"Resume"}')
	    ) AS parts(g, p, body)`, tenant, id.UUID()); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	readErr := pools.App.WithinTenantRead(ctx, tenant, func(ctx context.Context, r db.Reader) error {
		for _, fromEnd := range []bool{false, true} {
			params := store.ListCommitsRangeParams{
				TenantID: tenant, SessionID: id, GroupLimit: 2, FromEnd: fromEnd,
				Range: store.CommitRange{UpToCommitIndex: new(int64(5))},
			}
			rows, next, err := st.ListCommitPage(ctx, r, params)
			if err != nil || next == nil || fromEnd && (len(rows) != 2 || rows[0].CommitIndex != 4 || rows[1].CommitIndex != 5) ||
				!fromEnd && (len(rows) != 3 || rows[1].PartIndex != 1 || rows[2].CommitIndex != 2) {
				t.Fatalf("whole groups fromEnd=%t: rows=%v next=%v err=%v", fromEnd, rows, next, err)
			}
			params.GroupLimit = 1
			params.Range.CommitTypes = []domain.CommitType{domain.CommitTypeResume}
			rows, next, err = st.ListCommitPage(ctx, r, params)
			if err != nil || len(rows) != 1 || next == nil || next.UpToCommitIndex == nil {
				t.Fatalf("fromEnd=%t: rows=%v next=%v err=%v", fromEnd, rows, next, err)
			}
			if fromEnd && (rows[0].CommitIndex != 5 || *next.UpToCommitIndex != 3) ||
				!fromEnd && (rows[0].CommitIndex != 1 || next.AfterCommitIndex != 1 || *next.UpToCommitIndex != 5) {
				t.Fatalf("fromEnd=%t: group=%d next=(%d,%d]", fromEnd, rows[0].CommitIndex, next.AfterCommitIndex, *next.UpToCommitIndex)
			}
			params.Range = *next
			if _, _, err := st.ListCommitPage(ctx, r, params); !hasErrCode(err, public.CodeInvalidPayload) {
				t.Fatalf("fromEnd=%t: invalid payload on its own page: %v", fromEnd, err)
			}
			params.Range.AfterCommitIndex, params.Range.UpToCommitIndex = 0, new(int64(2))
			if rows, next, err := st.ListCommitPage(ctx, r, params); err != nil || len(rows) != 1 || next != nil {
				t.Fatalf("filtered last page fromEnd=%t: rows=%v next=%v err=%v", fromEnd, rows, next, err)
			}
		}
		return nil
	})
	if readErr != nil {
		t.Fatal(readErr)
	}
}

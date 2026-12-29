package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type workExpect struct {
	pos     *public.CommitPos
	content op.ItemContent
	work    *op.WorkGroup
}

type workFixture struct {
	tenant, actor uuid.UUID
	conversation  string
	sessionID     public.SessionID
	fence         domain.SessionFence
	ctx           context.Context
	records       [][]domain.CommitRecord
}

func (f workFixture) pos(group, part int) *public.CommitPos {
	return new(f.records[group][part].Pos())
}

func seedWorkGroups(t *testing.T, pool *db.Pool, st *store.Store, groups [][]domain.CommitPayload) workFixture {
	t.Helper()
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	conversation := uuid.NewV7().String()
	sessionID, err := turncontrol.SessionID(tenant, actor, conversation)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	f := workFixture{
		tenant: tenant, actor: actor, conversation: conversation, sessionID: sessionID,
		ctx: authctx.WithContext(t.Context(), authctxtest.Customer(actor, tenant, public.PermChatUse)),
	}
	if err = pool.WithinTenantTx(t.Context(), tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, createErr := st.CreateSession(txCtx, tx, store.CreateSessionParams{ID: sessionID, TenantID: tenant, Now: now}); createErr != nil {
			return createErr
		}
		turn, turnErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: tenant, SessionID: sessionID, Now: now})
		if turnErr != nil {
			return turnErr
		}
		f.fence = turn.Fence()
		for _, payloads := range groups {
			inputs := make([]store.CommitInput, len(payloads))
			for i, p := range payloads {
				inputs[i] = store.CommitInput{Payload: p}
			}
			res, appendErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
				TenantID: tenant, SessionID: sessionID, Fence: f.fence, Commits: inputs, Now: now,
			})
			if appendErr != nil {
				return appendErr
			}
			f.records = append(f.records, res.Records)
		}
		return nil
	}); err != nil {
		t.Fatalf("seed work session: %v", err)
	}
	return f
}

func makeTool(callID, name, args, out string, isError bool) (domain.CompletedToolPayload, op.Tool) {
	p := domain.CompletedToolPayload{
		Call:   domain.ToolCall{InstanceID: domain.NewToolInstanceID(), CallID: callID, Name: name, Arguments: jsontext.Value(args)},
		Result: domain.ToolResult{Output: jsontext.Value(out), IsError: isError},
	}
	return p, op.Tool{
		InstanceID:    p.Call.InstanceID,
		Name:          name,
		Title:         domain.ToolTitleFromArguments(name, jsontext.Value(args)),
		ArgumentsJSON: args,
		ResultJSON:    out,
		IsError:       isError,
	}
}

func checkPos(t *testing.T, label string, got, want *public.CommitPos) {
	t.Helper()
	if (got == nil) != (want == nil) || (got != nil && *got != *want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func checkWorkPage(t *testing.T, label string, got op.WorkPage, segmented bool, wantNextFirst, wantNextBefore *public.CommitPos, want []workExpect) {
	t.Helper()
	if got.Segmented != segmented || len(got.Items) != len(want) {
		t.Fatalf("%s = (segmented=%t, len=%d), want (%t, %d)", label, got.Segmented, len(got.Items), segmented, len(want))
	}
	checkPos(t, label+".NextFirst", got.NextFirst, wantNextFirst)
	checkPos(t, label+".NextBefore", got.NextBefore, wantNextBefore)
	for i, w := range want {
		item := got.Items[i]
		checkPos(t, fmt.Sprintf("%s[%d].Pos", label, i), item.Pos, w.pos)
		if i > 0 {
			prev, cur := *got.Items[i-1].Pos, *item.Pos
			if cur.CommitIndex < prev.CommitIndex || (cur.CommitIndex == prev.CommitIndex && cur.PartIndex <= prev.PartIndex) {
				t.Fatalf("%s not strictly ascending at %d: %v then %v", label, i, prev, cur)
			}
		}
		if !reflect.DeepEqual(item.Content, w.content) {
			t.Fatalf("%s[%d].Content = %#v, want %#v", label, i, item.Content, w.content)
		}
		if w.work == nil {
			if item.ProgressWork != nil {
				t.Fatalf("%s[%d].ProgressWork = %+v, want nil", label, i, item.ProgressWork)
			}
			continue
		}
		pw := item.ProgressWork
		if pw == nil || pw.OpenPage != nil || pw.ToolCount != w.work.ToolCount || pw.ProgressCount != w.work.ProgressCount || pw.ReasoningCount != w.work.ReasoningCount || pw.EventCount != w.work.EventCount {
			t.Fatalf("%s[%d].ProgressWork = %+v, want %+v", label, i, pw, *w.work)
		}
		checkPos(t, fmt.Sprintf("%s[%d].ProgressWork.First", label, i), pw.First, w.work.First)
		checkPos(t, fmt.Sprintf("%s[%d].ProgressWork.Last", label, i), pw.Last, w.work.Last)
	}
}

func TestOperatorGetChatWorkSegmentedPG(t *testing.T) {
	t.Parallel()
	_, pools, st := openTestEnv(t)
	svc := sessionoperator.New(pools.App, st, nil, nil, nil)

	t.Run("segmented progress, hidden rows, multi-part, tail work, expansion, and revert conflict", func(t *testing.T) {
		earlyP, earlyOp := makeTool("c-early", "read_file", `{"step": 1}`, `{"ok": true}`, false)
		sameP, sameOp := makeTool("c-same", "run_check", `{"step": 2}`, `{"ok": false}`, true)
		tailP, tailOp := makeTool("c-tail", "lookup", `{"q": "tail"}`, `{"answer": 42}`, false)

		commit2 := []domain.CommitPayload{
			domain.DiagnosticLogPayload{Code: "diag.pre", Message: "hidden"},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc-before"},
			earlyP,
			domain.ExecutionUpdatedPayload{WorkspaceID: "ws_1", ExecutionID: "exec_1", Status: "finished"},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "reason-early"},
			domain.ReasoningPayload{Protocol: llm.ProtocolGeminiInteractions, Signature: "sig"},
			domain.ProgressNotePayload{Message: "note-multipart"},
			domain.ReasoningPayload{Protocol: llm.ProtocolMessages, RedactedData: "red"},
			domain.ProgressNotePayload{Message: "note-same-commit-empty"},
			sameP,
			domain.ReasoningPayload{VisibleText: " \t\n\u000B\u00A0\u3000", EncryptedContent: "enc-ws"},
			domain.ProgressNotePayload{Message: "note-same-commit-child"},
		}
		var commit3 []domain.CommitPayload
		thoughtIdx := make([]int, 40)
		for i := range 40 {
			commit3 = append(commit3, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: fmt.Sprintf("enc-%02d", i)})
			if i == 0 {
				commit3 = append(commit3, domain.WorkUnknownPayload{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"future"}`)})
			}
			thoughtIdx[i] = len(commit3)
			commit3 = append(commit3, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: fmt.Sprintf("thought-%02d", i)})
			if i == 39 {
				commit3 = append(commit3, domain.DiagnosticLogPayload{Code: "diag.post", Message: "hidden"})
			}
		}
		commit3 = append(commit3,
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc-before-note40"},
			domain.ProgressNotePayload{Message: "note-after-40"},
		)
		commit4 := []domain.CommitPayload{
			domain.ProgressNotePayload{Message: "system-hidden", SystemNotice: domain.NoticeSystem},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc-gap"},
			domain.ProgressNotePayload{Message: "note-empty-1"},
			domain.ProgressNotePayload{Message: "note-empty-2"},
		}
		commit5 := make([]domain.CommitPayload, 26)
		for i := range commit5 {
			commit5[i] = domain.ProgressNotePayload{Message: fmt.Sprintf("note-mid-%02d", i)}
		}
		commit6 := []domain.CommitPayload{
			tailP,
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: "tail-thought"},
			domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc-tail"},
		}

		ws := seedWorkGroups(t, pools.App, st, [][]domain.CommitPayload{
			{domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolACP}},
			commit2, commit3, commit4, commit5, commit6,
		})
		first, last := ws.pos(0, 0), ws.pos(5, len(commit6)-1)
		thoughts := make([]workExpect, 40)
		for i := range 40 {
			thoughts[i] = workExpect{pos: ws.pos(2, thoughtIdx[i]), content: op.ReasoningText(fmt.Sprintf("thought-%02d", i))}
		}
		pwMulti := &op.WorkGroup{First: ws.pos(1, 2), Last: ws.pos(1, 4), ToolCount: 1, ReasoningCount: 1, EventCount: 1}
		pwSame := &op.WorkGroup{First: ws.pos(1, 9), Last: ws.pos(1, 9), ToolCount: 1}
		pw40 := &op.WorkGroup{First: thoughts[0].pos, Last: thoughts[39].pos, ReasoningCount: 40}

		segs := make([]workExpect, 0, 34)
		segs = append(segs,
			workExpect{pos: ws.pos(1, 6), content: op.Progress("note-multipart"), work: pwMulti},
			workExpect{pos: ws.pos(1, 8), content: op.Progress("note-same-commit-empty")},
			workExpect{pos: ws.pos(1, 11), content: op.Progress("note-same-commit-child"), work: pwSame},
			workExpect{pos: ws.pos(2, len(commit3)-1), content: op.Progress("note-after-40"), work: pw40},
			workExpect{pos: ws.pos(3, 2), content: op.Progress("note-empty-1")},
			workExpect{pos: ws.pos(3, 3), content: op.Progress("note-empty-2")},
		)
		for i := range 26 {
			segs = append(segs, workExpect{pos: ws.pos(4, i), content: op.Progress(fmt.Sprintf("note-mid-%02d", i))})
		}
		segs = append(segs,
			workExpect{pos: ws.pos(5, 0), content: tailOp},
			workExpect{pos: ws.pos(5, 1), content: op.ReasoningText("tail-thought")},
		)

		read := func(clock int64, lo, hi *public.CommitPos, segmented bool, before *public.CommitPos) op.WorkPage {
			t.Helper()
			page, err := svc.GetChatWork(ws.ctx, ws.tenant, ws.actor, op.WorkRequest{
				ConversationID: ws.conversation, ExpectedRevertClock: clock,
				First: lo, Last: hi, Segmented: segmented, Before: before,
			})
			if err != nil {
				t.Fatalf("GetChatWork(clock=%d, seg=%t, before=%v): %v", clock, segmented, before, err)
			}
			return page
		}
		page1 := read(0, first, last, true, nil)
		checkWorkPage(t, "page1", page1, true, nil, segs[2].pos, segs[2:])
		checkWorkPage(t, "page2", read(0, first, last, true, page1.NextBefore), true, nil, nil, segs[:2])
		checkWorkPage(t, "beforeFirst", read(0, first, last, true, segs[0].pos), true, nil, nil, nil)

		expand1 := read(0, pw40.First, pw40.Last, false, nil)
		checkWorkPage(t, "expand1", expand1, false, thoughts[32].pos, nil, thoughts[:32])
		checkWorkPage(t, "expand2", read(0, expand1.NextFirst, pw40.Last, false, nil), false, nil, nil, thoughts[32:])
		checkWorkPage(t, "expandMulti", read(0, pwMulti.First, pwMulti.Last, false, nil), false, nil, nil, []workExpect{
			{pos: ws.pos(1, 2), content: earlyOp},
			{pos: ws.pos(1, 3), content: op.WorkEvent{Kind: op.WorkEventExecutionUpdated, ExecutionID: "exec_1", Status: "finished"}},
			{pos: ws.pos(1, 4), content: op.ReasoningText("reason-early")},
		})
		checkWorkPage(t, "expandSame", read(0, pwSame.First, pwSame.Last, false, nil), false, nil, nil, []workExpect{
			{pos: ws.pos(1, 9), content: sameOp},
		})

		checkConflict := func(clock int64, before *public.CommitPos) {
			t.Helper()
			if _, err := svc.GetChatWork(ws.ctx, ws.tenant, ws.actor, op.WorkRequest{
				ConversationID: ws.conversation, ExpectedRevertClock: clock,
				First: first, Last: last, Segmented: true, Before: before,
			}); !hasErrCode(err, public.CodeClockConflict) {
				t.Fatalf("clock=%d before=%v err=%v, want %s", clock, before, err, public.CodeClockConflict)
			}
		}
		for _, before := range []*public.CommitPos{nil, page1.NextBefore} {
			checkConflict(1, before)
		}
		if err := pools.App.WithinTenantTx(t.Context(), ws.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			rev, err := st.RevertTo(txCtx, tx, store.RevertToParams{
				TenantID: ws.tenant, SessionID: ws.sessionID, Fence: ws.fence, TargetCommitIndex: 1,
				TrailingCommits: []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "History reverted.", SystemNotice: domain.NoticeSystem}}},
				Now:             time.Now().UTC().Truncate(time.Microsecond),
			})
			if err == nil && rev.RevertClock != 1 {
				t.Fatalf("revert clock = %d, want 1", rev.RevertClock)
			}
			return err
		}); err != nil {
			t.Fatalf("revert: %v", err)
		}
		for _, before := range []*public.CommitPos{nil, page1.NextBefore} {
			checkConflict(0, before)
		}
		checkWorkPage(t, "afterRevert", read(1, first, last, true, nil), true, nil, nil, nil)
	})

	t.Run("long pure work group without progress notes paginates backward", func(t *testing.T) {
		var group []domain.CommitPayload
		want := make([]workExpect, 66)
		idx := make([]int, 66)
		for i := range 66 {
			group = append(group, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: fmt.Sprintf("enc-%02d", i)})
			idx[i] = len(group)
			if i == 1 || i == 33 {
				p, item := makeTool(fmt.Sprintf("solo-%02d", i), "ping", fmt.Sprintf(`{"i": %d}`, i), `{"ok": true}`, false)
				group = append(group, p)
				want[i].content = item
				continue
			}
			text := fmt.Sprintf("solo-%02d", i)
			group = append(group, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, VisibleText: text})
			want[i].content = op.ReasoningText(text)
		}
		group = append(group, domain.ReasoningPayload{Protocol: llm.ProtocolResponses, EncryptedContent: "enc-tail"})

		ws := seedWorkGroups(t, pools.App, st, [][]domain.CommitPayload{group})
		for i := range want {
			want[i].pos = ws.pos(0, idx[i])
		}
		first, last := ws.pos(0, 0), ws.pos(0, len(group)-1)
		var before *public.CommitPos
		for _, tc := range []struct {
			label        string
			start, count int
			more         bool
		}{
			{"page1", 34, 32, true},
			{"page2", 2, 32, true},
			{"page3", 0, 2, false},
			{"beforeFirst", 0, 0, false},
		} {
			page, err := svc.GetChatWork(ws.ctx, ws.tenant, ws.actor, op.WorkRequest{
				ConversationID: ws.conversation, ExpectedRevertClock: 0,
				First: first, Last: last, Segmented: true, Before: before,
			})
			if err != nil {
				t.Fatalf("%s: %v", tc.label, err)
			}
			var wantBefore *public.CommitPos
			if tc.more {
				wantBefore = want[tc.start].pos
			}
			checkWorkPage(t, tc.label, page, true, nil, wantBefore, want[tc.start:tc.start+tc.count])
			if tc.more {
				before = page.NextBefore
			} else if len(page.Items) > 0 {
				before = page.Items[0].Pos
			}
		}
	})
}

package llmprovider

import (
	"encoding/json/jsontext"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestTrimHistoryExchangeBoundary(t *testing.T) {
	t.Parallel()
	for _, rounds := range []int{1, 3} {
		s := switchStep()
		rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("first")})
		log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
		var call domain.PendingToolCall
		var lastThrough int64
		for range rounds {
			call = pendingCall(llm.ToolCallItem{CallID: "same", Name: "spawn_terminal", Arguments: []byte(`{}`)}, 1, true)
			rows = appendReplayGroup(t, rows, domain.AssistantCommentaryPayload{Parts: replayText("working")}, domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}, log)
			lastThrough = rows[len(rows)-1].CommitIndex - 1
			rows = appendReplayGroup(t, rows, domain.CompletedToolPayload{Call: call.ToolCall(), Result: domain.ToolResult{Output: []byte(`"done"`)}}, domain.PendingToolsSnapshotPayload{})
		}
		p := freshHandoff(t, s, rows)
		wantPrefix, wantPart := 2*rounds-1, int32(0)
		if rounds > 1 {
			wantPart = 1
		}
		if p.ThroughCommitIndex != lastThrough || p.ThroughPartIndex != wantPart || len(p.Prefix.Items) != wantPrefix || p.PendingItems != 3 || len(p.RetainedItems) != 3 {
			t.Fatalf("rounds=%d wrong boundary: %+v (want %d:%d prefix=%d)", rounds, p, lastThrough, wantPart, wantPrefix)
		}
		for _, raw := range p.RetainedItems[1:] {
			if item, err := domain.DecodeRetained(raw); err != nil || item.SourcePos == nil || item.SourcePos.InstanceID != call.InstanceID || item.SourcePos.ToolName != call.Name {
				t.Fatalf("rounds=%d wrong tool source: %+v, %v", rounds, item.SourcePos, err)
			}
		}
		failure := domain.CompletedFailurePayload{Kind: domain.FailureKindFailed, AbortReason: domain.AbortReasonUpstreamFailed, Message: "failed"}
		saved := appendReplayGroup(t, appendReplayGroup(t, rows, p)[len(rows):], failure)
		s.Session.HeadCommitIndex = saved[len(saved)-1].CommitIndex
		if plan, err := s.planTrim(t.Context(), saved); err != nil || plan.fresh || plan.point.ThroughCommitIndex != lastThrough || plan.point.PendingItems != 3 || len(plan.point.ReplayBoundary.Questions) != 0 {
			t.Fatalf("rounds=%d reopened prior turn: %+v, %v", rounds, plan, err)
		}
		saved = appendReplayGroup(t, appendReplayGroup(t, saved, domain.AssistantCommentaryPayload{Parts: replayText("checking")}, log), failure)
		if done := freshHandoff(t, s, saved); len(done.Prefix.Items) != wantPrefix+2 || len(done.RetainedItems) != 1 || done.PendingItems != 0 || done.ReplayBoundary.Failed {
			t.Fatalf("rounds=%d wrong commentary boundary: %+v", rounds, done)
		}
	}
}

func TestTrimHistoryPhysicalPredecessorAndErrors(t *testing.T) {
	t.Parallel()
	read := func(upper int64, limit int32, kinds []domain.CommitType) ([]domain.CommitRecord, error) {
		if kinds != nil || limit != 1 || upper < 10 {
			t.Fatalf("invalid page request: upper=%d limit=%d kinds=%v", upper, limit, kinds)
		}
		return []domain.CommitRecord{
			{CommitIndex: upper, Payload: domain.ProgressNotePayload{Message: "visible"}},
			{CommitIndex: upper, PartIndex: 1, Payload: domain.DiagnosticLogPayload{}},
		}, nil
	}
	for head := int64(10); head <= 13; head++ {
		for _, before := range []public.CommitPos{{}, {CommitIndex: 10}, {CommitIndex: 10, PartIndex: 1}, {CommitIndex: head}} {
			got, err := physicalPredecessor(head, before, 10, read)
			var want public.CommitPos
			switch {
			case before.CommitIndex == 0:
				want = public.CommitPos{CommitIndex: head, PartIndex: 1}
			case before.PartIndex > 0:
				want = public.CommitPos{CommitIndex: before.CommitIndex, PartIndex: before.PartIndex - 1}
			case before.CommitIndex > 10:
				want = public.CommitPos{CommitIndex: before.CommitIndex - 1, PartIndex: 1}
			}
			if err != nil || got != want {
				t.Fatalf("head=%d before=%+v: got %+v (%v), want %+v", head, before, got, err, want)
			}
		}
	}
	s := switchStep()
	call := pendingCall(llm.ToolCallItem{CallID: "a", Name: "read", Arguments: []byte(`{}`)}, 0, true)
	if _, err := s.planTrim(t.Context(), []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.PendingToolsSnapshotPayload{Calls: []domain.PendingToolCall{call}}},
		{CommitIndex: 2, Payload: domain.PendingToolsSnapshotPayload{}},
	}); err == nil {
		t.Fatal("accepted unsettled batch")
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != public.CodeInvalidInput {
		t.Fatalf("unexpected unsettled batch error: %v", err)
	}
	dependency := errors.New("storage failure")
	if _, err := physicalPredecessor(2, public.CommitPos{}, 2, func(int64, int32, []domain.CommitType) ([]domain.CommitRecord, error) { return nil, dependency }); !errors.Is(err, dependency) {
		t.Fatalf("lost storage error: %v", err)
	} else if _, wrapped := errors.AsType[*apperr.Error](err); wrapped {
		t.Fatalf("wrapped storage error: %v", err)
	}
}

func TestTrimHistoryCancellationAndCollapsedTool(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.State = domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureCancelled: true}
	fullLog := s.requestLog(s.profile, llm.StreamResult{Model: "main", Usage: llm.Usage{InputTokens: new(int64(256000))}}, s.digest)
	closed := appendReplayGroup(t, nil, domain.AssistantFinalPayload{Parts: replayText("past")}, domain.CompletedSuccessPayload{}, fullLog)
	if done := freshHandoff(t, s, closed); done.ReplayBoundary.Failed {
		t.Fatal("cancellation parked an empty question set")
	}
	withQ := appendReplayGroup(t, closed, domain.UserMessagePayload{Parts: replayText("second")})
	s.Usage = withQ[2]
	parked := switchHandoff(t, replayTarget(s, withQ), nil, 2)
	if !parked.ReplayBoundary.Failed || !slices.Equal(parked.ReplayBoundary.Questions, []int{0}) {
		t.Fatalf("unparked cancellation: %+v", parked.ReplayBoundary)
	}
	saved := appendReplayGroup(t, appendReplayGroup(t, withQ, parked, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, AbortReason: domain.AbortReasonCancelled})[len(withQ):], domain.UserMessagePayload{Parts: replayText("third")})
	s.State, s.Session.HeadCommitIndex = domain.AgentState{Stage: domain.StateStageUserMessage}, saved[len(saved)-1].CommitIndex
	if plan, err := s.planTrim(t.Context(), saved); err != nil || plan.point.ReplayBoundary.Failed || !slices.Equal(plan.point.ReplayBoundary.Questions, []int{1}) {
		t.Fatalf("new question inherited cancelled segment: %+v, %v", plan, err)
	}
	call := pendingCall(llm.ToolCallItem{CallID: "a", Name: "spawn_terminal", Arguments: []byte(`{}`)}, 0, true)
	p := freshHandoff(t, switchStep(), []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.AssistantFinalPayload{Parts: replayText("past")}},
		{CommitIndex: 2, Payload: domain.CompletedToolPayload{Call: call.ToolCall(), Result: domain.ToolResult{Output: []byte(`"ok"`)}}},
	})
	if done := freshHandoff(t, switchStep(), []domain.CommitRecord{{CommitIndex: 3, Payload: p}, {CommitIndex: 4, Payload: domain.CompletedSuccessPayload{}}}); len(p.RetainedItems) != 2 || len(done.Prefix.Items) != 2 || done.Prefix.Items[1].ToolName != call.Name {
		t.Fatalf("wrong collapsed tool lifecycle: retained=%d prefix=%+v", len(p.RetainedItems), done.Prefix)
	}
}

func TestLegacyQuestionCutEquivalence(t *testing.T) {
	t.Parallel()
	q := encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "same"}})
	items := []jsontext.Value{q, q, q}
	for cut := range items {
		for at := 0; at <= len(items); at++ {
			for pending := 0; pending <= len(items); pending++ {
				if pending != 0 && (at == 0 || at > cut || pending <= cut) {
					continue
				}
				checkpoint := domain.CompactionSwitchPrunePayload{Items: items, PendingItems: len(items) - cut, UnansweredAt: new(at), PendingUserAt: pending, AfterFailure: at != 0}
				s := switchStep()
				rows := appendReplayGroup(t, nil, checkpoint)
				s.Session.HeadCommitIndex = rows[0].CommitIndex
				plan, err := s.planTrim(t.Context(), rows)
				w, pErr := s.project(replayInput{records: rows}, false, nil)
				if err != nil || pErr != nil {
					t.Fatalf("cut=%d old=%d/%d: err=%v/%v", cut, at, pending, err, pErr)
				}
				var wantQ []int
				if anchor := max(at, pending); anchor > cut {
					for i := anchor - 1; i < len(items); i++ {
						wantQ = append(wantQ, i-cut)
					}
				}
				var projUnread []int
				for _, idx := range w.questions {
					if idx >= cut {
						projUnread = append(projUnread, idx-cut)
					}
				}
				want := domain.PendingSuffix{PendingItems: len(items) - cut, ReplayBoundary: &domain.ReplayBoundary{Questions: wantQ, Failed: len(wantQ) > 0}}
				if !reflect.DeepEqual(plan.point.PendingSuffix, want) || len(plan.point.RetainedItems) != want.PendingItems || !slices.Equal(projUnread, wantQ) {
					t.Fatalf("cut=%d old=%d/%d: plan=%+v projected=%v want=%+v", cut, at, pending, plan.point.ReplayBoundary, projUnread, want)
				}
			}
		}
	}
}

func TestLegacyGeminiFinalBoundary(t *testing.T) {
	t.Parallel()
	q := encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "q"}})
	gemAns := encodeRefMust(t, domain.RetainedItem{Item: llm.UnknownItem{Protocol: llm.ProtocolGeminiInteractions, Raw: jsontext.Value(`{"type":"model_output"}`), Text: "answer"}})
	for _, proto := range []llm.Protocol{llm.ProtocolResponses, llm.ProtocolGeminiInteractions} {
		for _, tail := range []int{0, 2} {
			seq := slices.Concat([]jsontext.Value{q, gemAns}, slices.Repeat([]jsontext.Value{q}, tail))
			for _, authoritative := range []bool{false, true} {
				s := switchStep()
				s.Settings.Protocol, s.profile.Protocol = proto, proto
				cp := domain.CompactionSwitchPrunePayload{Protocol: llm.ProtocolGeminiInteractions, Items: seq, PendingItems: tail}
				switch {
				case authoritative:
					cp.ReplayBoundary = &domain.ReplayBoundary{}
				case tail == 0:
					cp.UnansweredAt = new(0)
				default:
					cp.UnansweredAt = new(len(seq) - tail + 1)
				}
				rows := appendReplayGroup(t, nil, cp)
				s.Session.HeadCommitIndex = rows[0].CommitIndex
				w, err := s.project(replayInput{records: rows}, false, nil)
				if err != nil {
					t.Fatalf("proto=%s tail=%d auth=%t: %v", proto, tail, authoritative, err)
				}
				var finals int
				for _, it := range w.items {
					if m, ok := it.(llm.MessageItem); ok && m.Phase == llm.MessagePhaseFinal {
						finals++
					}
				}
				wantFinals, wantQ := 1, tail
				if authoritative {
					wantFinals, wantQ = 0, 0
				}
				if finals+len(w.nativeFinals) != wantFinals || len(w.questions) != wantQ {
					t.Fatalf("proto=%s tail=%d auth=%t: finals=%d native=%v questions=%v", proto, tail, authoritative, finals, w.nativeFinals, w.questions)
				}
				if !authoritative && tail > 0 {
					plan, pErr := s.planTrim(t.Context(), rows)
					if pErr != nil || len(plan.point.ReplayBoundary.Questions) != tail {
						t.Fatalf("proto=%s tail=%d planTrim: %+v err=%v", proto, tail, plan.point.ReplayBoundary, pErr)
					}
				}
			}
		}
	}
}

func TestLegacyQuestionFollowupExclusion(t *testing.T) {
	t.Parallel()
	q := encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "same"}})
	excluded := []jsontext.Value{
		q,
		encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, Text: "note"}}),
		encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleDeveloper, Text: "dev"}}),
		encodeRefMust(t, domain.RetainedItem{PortableTool: true, Item: llm.MessageItem{Role: llm.RoleUser, Text: "tool"}}),
		encodeRefMust(t, domain.RetainedItem{SourcePos: &domain.ReplaySourcePos{CommitIndex: 1, Kind: string(domain.CommitTypeAssistantMessageFinal)}, Item: llm.MessageItem{Role: llm.RoleUser, Text: "non-user"}}),
		encodeRefMust(t, domain.RetainedItem{Item: llm.MessageItem{Role: llm.RoleUser, ID: "blank-id", Text: " \t"}}),
		q,
	}
	s := switchStep()
	rows := appendReplayGroup(t, nil, domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: excluded, PendingItems: len(excluded) - 1, ProgressOffsets: []int{1}, UnansweredAt: new(1)})
	s.Session.HeadCommitIndex = rows[0].CommitIndex
	plan, err := s.planTrim(t.Context(), rows)
	w, pErr := s.project(replayInput{records: rows}, false, nil)
	if err != nil || pErr != nil {
		t.Fatalf("plan=%v project=%v", err, pErr)
	}
	var want []int
	gotProj := make([]int, 0, len(w.questions))
	for i, it := range w.items[w.compacted:] {
		if m, ok := it.(llm.MessageItem); ok && m.Role == llm.RoleUser && m.Text == "same" {
			want = append(want, i)
		}
	}
	for _, idx := range w.questions {
		gotProj = append(gotProj, idx-w.compacted)
	}
	if len(want) != 2 || !slices.Equal(plan.point.ReplayBoundary.Questions, want) || !slices.Equal(gotProj, want) {
		t.Fatalf("plan=%v projected=%v want=%v", plan.point.ReplayBoundary.Questions, gotProj, want)
	}
}

func TestTrimQuestionMetadataConservation(t *testing.T) {
	t.Parallel()
	src := &domain.ReplaySourcePos{CommitIndex: 1, Kind: domain.PayloadTypeUserMessage}
	for _, tc := range []struct {
		origin bool
		phase  llm.MessagePhase
		log    bool
	}{
		{log: true},
		{origin: true},
		{phase: llm.MessagePhaseCommentary},
	} {
		s := switchStep()
		msg := llm.MessageItem{Role: llm.RoleUser, ID: "msg-legacy", Signature: "sig", Parts: []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: "question"}, {Type: llm.ContentPartTypeImageURL, URL: "https://example.invalid/img"}}}
		origin := ""
		if tc.phase != "" {
			msg.ID, msg.Phase = "", tc.phase
		}
		if tc.origin {
			origin = s.replayOrigin()
		}
		qRaw := encodeRefMust(t, domain.RetainedItem{Origin: origin, SourcePos: src, StorageKeys: map[int]string{1: "img-key"}, Item: msg})
		nonQ := encodeRefMust(t, domain.RetainedItem{Origin: s.replayOrigin(), Item: llm.MessageItem{Role: llm.RoleAssistant, Text: "kept", ID: "a-id", Phase: llm.MessagePhaseCommentary}})
		group := []domain.CommitPayload{domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: []jsontext.Value{qRaw, nonQ}, PendingItems: 2, UnansweredAt: new(1)}}
		if tc.log {
			group = append(group, domain.CompletedSuccessPayload{}, s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest))
		}
		rows := appendReplayGroup(t, nil, group...)
		s.Session.HeadCommitIndex = rows[0].CommitIndex
		plan, err := s.planTrim(t.Context(), rows)
		if err != nil || !slices.Equal(plan.point.ReplayBoundary.Questions, []int{0}) {
			t.Fatalf("%+v planTrim: %+v err=%v", tc, plan.point.ReplayBoundary, err)
		}
		gotQ, dErr := domain.DecodeRetained(plan.point.RetainedItems[0])
		gotA, aErr := domain.DecodeRetained(plan.point.RetainedItems[1])
		qMsg, qOK := gotQ.Item.(llm.MessageItem)
		aMsg, aOK := gotA.Item.(llm.MessageItem)
		if dErr != nil || aErr != nil || !qOK || !aOK ||
			qMsg.ID != "" || qMsg.Signature != "" || qMsg.Phase != "" || gotQ.Origin != "" ||
			len(qMsg.Parts) != 2 || qMsg.Parts[0].Text != "question" || gotQ.StorageKeys[1] != "img-key" || !reflect.DeepEqual(gotQ.SourcePos, src) ||
			aMsg.ID != "a-id" || aMsg.Phase != llm.MessagePhaseCommentary || gotA.Origin != s.replayOrigin() {
			t.Fatalf("%+v conservation mismatch: q=%+v a=%+v err=%v/%v", tc, gotQ, gotA, dErr, aErr)
		}
		replayed, rErr := s.project(replayInput{records: appendReplayGroup(t, nil, plan.point)}, false, nil)
		if rErr != nil || len(replayed.questions) != 1 {
			t.Fatalf("%+v re-projection lost question: %+v err=%v", tc, replayed, rErr)
		}
		if rMsg, rOK := replayed.items[replayed.questions[0]].(llm.MessageItem); !rOK || len(rMsg.Parts) != 2 || rMsg.Parts[0].Text != "question" {
			t.Fatalf("%+v re-projection changed question: %+v", tc, replayed.items[replayed.questions[0]])
		}
	}
}

func TestTrimHistorySingleWindowClosure(t *testing.T) {
	t.Parallel()
	encodeMsg := func(role llm.Role, text string) jsontext.Value {
		raw, err := domain.EncodeInputItem(llm.MessageItem{Role: role, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	s := switchStep()
	log := s.requestLog(s.profile, llm.StreamResult{Model: s.Settings.Model}, s.digest)
	noise := []domain.CommitRecord{
		{CommitIndex: 1, CommitType: domain.CommitTypeCompletedSuccess, Payload: domain.CompletedSuccessPayload{}},
		{CommitIndex: 2, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{Parts: replayText("unseen-before-cp")}},
	}
	// Commits strictly before the checkpoint must never change planTrim output.
	for _, tc := range []struct {
		rows     []domain.CommitRecord
		through  int64
		retained int
		prefix   []string
		shifted  bool
	}{
		{[]domain.CommitRecord{{CommitIndex: 3, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: []jsontext.Value{encodeMsg(llm.RoleAssistant, "old-a"), encodeMsg(llm.RoleUser, "q1")}, PendingItems: 1}}, {CommitIndex: 3, PartIndex: 1, CommitType: domain.CommitTypeCompletedSuccess, Payload: domain.CompletedSuccessPayload{}}}, 3, 1, []string{"prior", "old-a"}, false},
		{[]domain.CommitRecord{{CommitIndex: 5, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSwitchRepairPayload{Protocol: llm.ProtocolChatCompletions, HasSummary: true, Items: []jsontext.Value{encodeMsg(llm.RoleUser, "sum"), encodeMsg(llm.RoleAssistant, "checking"), encodeMsg(llm.RoleUser, "open")}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{2}, Failed: true}}}}, 5, 1, []string{"sum", "checking"}, true},
		{[]domain.CommitRecord{{CommitIndex: 8, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionHandoffPayload{ThroughCommitIndex: 4, ThroughPartIndex: 1, RetainedItems: []jsontext.Value{encodeMsg(llm.RoleUser, "live")}, PendingItems: 1}}}, 4, 1, nil, false},
		{appendReplayGroup(t, []domain.CommitRecord{{CommitIndex: 3, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSwitchRepairPayload{HasSummary: true, Items: []jsontext.Value{encodeMsg(llm.RoleUser, "sum"), encodeMsg(llm.RoleUser, "q-copy")}, PendingItems: 1}}}, domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{}, log), 4, 0, []string{"sum", "q-copy", "done"}, false},
		{[]domain.CommitRecord{{CommitIndex: 8, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionHandoffPayload{ThroughCommitIndex: 4, Summary: "prior"}}, {CommitIndex: 9, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{Parts: replayText("hello")}}}, 8, 1, nil, false},
	} {
		s.Session.HeadCommitIndex = tc.rows[len(tc.rows)-1].CommitIndex
		alone, err := s.planTrim(t.Context(), tc.rows)
		withPrior, pErr := s.planTrim(t.Context(), slices.Concat(noise, tc.rows))
		if err != nil || pErr != nil || !reflect.DeepEqual(alone.point, withPrior.point) {
			t.Fatalf("through=%d leaked pre-checkpoint state: err=%v/%v\nalone=%+v\nwithPrior=%+v", tc.through, err, pErr, alone.point, withPrior.point)
		}
		if alone.point.ThroughCommitIndex != tc.through || len(alone.point.RetainedItems) != tc.retained {
			t.Fatalf("through=%d retained=%d, want %d/%d", alone.point.ThroughCommitIndex, len(alone.point.RetainedItems), tc.through, tc.retained)
		}
		for i, text := range tc.prefix {
			if i >= len(alone.point.Prefix.Items) || alone.point.Prefix.Items[i].Text != text {
				t.Fatalf("prefix=%+v, want %v", alone.point.Prefix.Items, tc.prefix)
			}
		}
		if tc.shifted && (!slices.Equal(alone.point.ReplayBoundary.Questions, []int{0}) || !alone.point.ReplayBoundary.Failed) {
			t.Fatalf("boundary not shifted: %+v", alone.point.ReplayBoundary)
		}
	}
	for _, role := range []llm.Role{llm.RoleUser, llm.RoleDeveloper} {
		s.Session.HeadCommitIndex = 1
		if plan, err := s.planTrim(t.Context(), appendReplayGroup(t, nil, domain.CompactionSwitchRepairPayload{HasSummary: true, Items: []jsontext.Value{encodeMsg(role, "earlier")}})); err != nil || !plan.hasBusiness || plan.fresh || len(plan.point.Prefix.Items) != 1 || plan.point.Prefix.Items[0].Kind != domain.TrimHistoryLegacy || plan.point.Prefix.Items[0].SourcePos != nil {
			t.Fatalf("role=%s bad repair summary: %+v, %v", role, plan, err)
		}
	}
	_, abortedJSON, err := domain.MarshalCommitPayload(domain.TurnAbortedPayload{Message: "stopped"})
	if err != nil {
		t.Fatal(err)
	}
	s.Session.HeadCommitIndex = 6
	ctrlPlan, err := s.planTrim(t.Context(), []domain.CommitRecord{{CommitIndex: 6, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: []jsontext.Value{encodeMsg(llm.RoleDeveloper, string(abortedJSON))}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{}}}})
	if err != nil || len(ctrlPlan.point.RetainedItems) != 1 {
		t.Fatalf("developer control plan failed: %+v, %v", ctrlPlan, err)
	}
	if ctrlRef, dErr := domain.DecodeRetained(ctrlPlan.point.RetainedItems[0]); dErr != nil {
		t.Fatal(dErr)
	} else if msg, ok := ctrlRef.Item.(llm.MessageItem); !ok || msg.Role != llm.RoleUser || msg.Text != string(abortedJSON) {
		t.Fatalf("bare developer control not downgraded: %#v", ctrlRef.Item)
	}
	qRaw, err := domain.EncodeInputItem(llm.MessageItem{Role: llm.RoleUser, ID: "msg-legacy", Text: "legacy question"})
	if err != nil {
		t.Fatal(err)
	}
	s.Session.HeadCommitIndex = 7
	if qPlan, qErr := s.planTrim(t.Context(), []domain.CommitRecord{{CommitIndex: 7, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: []jsontext.Value{qRaw}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{0}}}}}); qErr != nil || len(qPlan.point.RetainedItems) != 1 || !slices.Equal(qPlan.point.ReplayBoundary.Questions, []int{0}) {
		t.Fatalf("legacy question with ID rejected: %+v, %v", qPlan, qErr)
	}
	s.Session.HeadCommitIndex = 10
	rows := []domain.CommitRecord{
		{CommitIndex: 2, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{Parts: replayText("before-cp")}},
		{CommitIndex: 5, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionSummaryPayload{Summary: "prior"}},
		{CommitIndex: 8, CommitType: domain.CommitTypeIndexEventSteer, Payload: domain.UserMessagePayload{Parts: replayText("new")}},
	}
	if w, sErr := splitTrimWindow(rows); sErr != nil || s.loadPredecessor(t.Context(), rows, &w) != nil || w.through.CommitIndex != 5 {
		t.Fatalf("loadPredecessor escaped checkpoint bound: through=%+v err=%v", w.through, sErr)
	}
}

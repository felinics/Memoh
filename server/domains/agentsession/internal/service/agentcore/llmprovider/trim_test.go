package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"math/bits"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type forbidReadTx struct{ reads int }

func (f *forbidReadTx) WithinTenantTx(context.Context, uuid.UUID, *db.TxOptions, func(context.Context, db.Tx) error) error {
	f.reads++
	return errors.New("unexpected write transaction")
}

func (f *forbidReadTx) WithinTenantRead(context.Context, uuid.UUID, func(context.Context, db.Reader) error) error {
	f.reads++
	return errors.New("unexpected read transaction in zero-checkpoint switch")
}

func TestTrimCandidateAllowlist(t *testing.T) {
	child := public.NewSessionID()
	for _, tc := range []struct {
		p    domain.CommitPayload
		text string
		tier int
	}{
		{domain.SubagentCreatedPayload{SubagentID: child, ChildName: "worker", Prompt: "private"}, "worker", 1},
		{domain.SubagentCreatedPayload{SubagentID: child, Prompt: "private"}, "", 1},
		{domain.SubagentAskPayload{SubagentID: child, AskID: 71, ExpectedEpoch: 22, Questions: []byte(`["ready?"]`)}, `["ready?"]`, 1},
		{domain.SubagentCompletedPayload{SubagentID: child, Summary: "failed", Outcome: domain.CompletionOutcomeFailure, CompletionEventID: "private"}, "failed", 1},
		{domain.ProgressNotePayload{Message: "History reverted. "}, "History reverted. ", 2},
		{domain.ProgressNotePayload{Message: domain.LegacyRevertNoticeText, SystemNotice: domain.NoticeNormal}, domain.LegacyRevertNoticeText, 2},
		{domain.SchedulePayload{ScheduleID: "private", Message: "wake", Metadata: []byte(`{"private":1}`)}, "wake", 4},
		{domain.AskUserAnsweredPayload{AskID: 71, Questions: []byte(`[1]`), Answer: []byte(`[2]`)}, "[1]\n[2]", 4},
	} {
		h, ok := trimRecord(domain.CommitRecord{CommitIndex: 1, Payload: tc.p})
		if !ok || strings.TrimSpace(h.Text) == "" || (tc.text != "" && h.Text != tc.text) || trimTier(h.Kind) != tc.tier || h.Validate() != nil {
			t.Fatalf("%T: %+v", tc.p, h)
		}
		raw, err := json.Marshal(h)
		if err != nil || strings.Contains(string(raw), "private") {
			t.Fatalf("unexpected content %s: %v", raw, err)
		}
		_, body, err := domain.MarshalCommitPayload(tc.p)
		if err != nil {
			t.Fatal(err)
		}
		if closed, cOk := trimClosed(domain.RetainedItem{SourcePos: h.SourcePos, Item: llm.MessageItem{Role: llm.RoleUser, Text: string(body)}}, false); !cOk || !reflect.DeepEqual(closed, h) {
			t.Fatalf("closed %T: got %+v, want %+v", tc.p, closed, h)
		}
	}
	for _, p := range []domain.CommitPayload{
		domain.ProgressNotePayload{SystemNotice: domain.NoticeSystem, Message: "notice"},
		domain.ProgressNotePayload{Message: domain.LegacyRevertNoticeText},
		domain.TurnAbortedPayload{},
		domain.ImEventPayload{},
		domain.WorkUnknownPayload{},
		domain.ReasoningPayload{},
		domain.CompletedToolPayload{Call: domain.ToolCall{Name: "unregistered"}},
	} {
		if _, ok := trimRecord(domain.CommitRecord{CommitIndex: 1, Payload: p}); ok {
			t.Fatalf("unexpected candidate %T", p)
		}
	}
}

func TestTrimClosedPlainSchedule(t *testing.T) {
	t.Parallel()
	src := &domain.ReplaySourcePos{CommitIndex: 3, Kind: domain.PayloadTypeSchedule}
	want := domain.TrimHistoryItem{Kind: domain.PayloadTypeSchedule, Text: "wake", SourcePos: src}
	got, ok := trimClosed(domain.RetainedItem{
		SourcePos: src,
		Item:      llm.MessageItem{Role: llm.RoleUser, Text: "wake"},
	}, false)
	if !ok || !reflect.DeepEqual(got, want) || got.Validate() != nil {
		t.Fatalf("plain schedule = %+v, ok=%t, err=%v", got, ok, got.Validate())
	}
	for _, ref := range []domain.RetainedItem{
		{SourcePos: src, Item: llm.MessageItem{Role: llm.RoleUser, Text: "  \t\n "}},
		{SourcePos: src, Item: llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: "wake"}}}},
		{SourcePos: src, Item: llm.MessageItem{Role: llm.RoleUser, Text: "wake", Parts: []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: "extra"}}}},
		{SourcePos: src, Item: llm.MessageItem{Role: llm.RoleUser, Text: "wake"}, StorageKeys: map[int]string{0: "key"}},
	} {
		if h, allowed := trimClosed(ref, false); allowed {
			t.Fatalf("invalid plain schedule accepted: ref=%+v got=%+v", ref, h)
		}
	}
}

func TestTrimLegacyAndClosedMessages(t *testing.T) {
	msg := llm.MessageItem{Role: llm.RoleUser, Text: "same"}
	legacy, ok := trimRetained(msg, nil, false)
	if !ok || legacy.Kind != domain.TrimHistoryLegacy || legacy.SourcePos != nil {
		t.Fatalf("invented user: %+v", legacy)
	}
	if got := selectTrimPlan([]domain.TrimHistoryItem{legacy, legacy}, nil).buildPrefix(); len(got) != 2 {
		t.Fatal("deduplicated unsourced items on text")
	}
	if progress, pOk := trimRetained(msg, nil, true); !pOk || progress.Kind != domain.PayloadTypeProgressNote || progress.Text != msg.Text {
		t.Fatalf("lost progress: %+v", progress)
	}
	for _, item := range []llm.InputItem{
		llm.MessageItem{Role: llm.RoleDeveloper, Text: "private"},
		llm.ToolCallItem{Name: "apply_patch"},
		llm.ToolResultItem{Output: "private"},
		llm.UnknownItem{Text: "private"},
		llm.ReasoningItem{Text: "private"},
	} {
		if _, allowed := trimRetained(item, nil, false); allowed {
			t.Fatalf("unsafe legacy item %T", item)
		}
	}
	msg.Text = `{"type":"IndexEvent.NoSteer.SubagentCreated","prompt":"private"}`
	if _, allowed := trimRetained(msg, nil, false); allowed {
		t.Fatal("retained an event envelope")
	}
	ref := domain.RetainedItem{SourcePos: &domain.ReplaySourcePos{CommitIndex: 4, Kind: domain.PayloadTypeUserMessage}, Item: msg}
	if user, uOk := trimClosed(ref, false); !uOk || user.Text != msg.Text || user.Kind != domain.PayloadTypeUserMessage {
		t.Fatal("interpreted real user text as an event")
	}
	msg = llm.MessageItem{Role: llm.RoleAssistant, ID: "private", Signature: "private", Phase: llm.MessagePhaseCommentary, Parts: []llm.ContentPart{{Type: llm.ContentPartTypeImageURL, URL: "private"}}}
	if assistant, aOk := trimRetained(msg, map[int]string{0: "image"}, false); !aOk || trimTier(assistant.Kind) != 3 || assistant.Validate() != nil || assistant.Parts[0].URL != "" || msg.Parts[0].URL != "private" {
		t.Fatalf("bad assistant media: %+v", assistant)
	}
}

func TestTrimResponsesAndToolBoundaries(t *testing.T) {
	// Native Responses cost depends only on readable content, not opaque/URL size.
	const want = 8 + 1 + imageEstimate + fileEstimate + 2
	for _, blob := range []string{"x", strings.Repeat("a", 32768)} {
		native := llm.UnknownItem{Protocol: llm.ProtocolResponses, Text: "AB", Raw: []byte(`{
			"type":"message","role":"assistant","encrypted_content":"` + blob + `",
			"content":[{"type":"output_text","text":"A"},
			{"type":"input_image","image_url":"data:image/png;base64,` + blob + `"},
			{"type":"input_file","filename":"a.pdf","file_url":"https://example.org/` + blob + `"},
			{"type":"output_text","text":"B"}]}`)}
		if got := estimateItem(native); got != want {
			t.Fatalf("blob len=%d: native estimate=%d, want %d", len(blob), got, want)
		}
		if got := estimateOutput(domain.CommitRecord{Payload: domain.WorkUnknownPayload{Protocol: native.Protocol, Raw: native.Raw}}); got != want {
			t.Fatalf("blob len=%d: bare output estimate=%d, want %d", len(blob), got, want)
		}
		s := switchStep()
		for _, finish := range []llm.FinishReason{llm.FinishReasonStop, llm.FinishReasonToolCalls} {
			payload, err := s.unknownPayload(native, finish)
			_, final := payload.(domain.AssistantFinalPayload)
			if err != nil || final != (finish == llm.FinishReasonStop) {
				t.Fatalf("unexpected output for %s: %v, %v", finish, final, err)
			}
			if items, aErr := s.appendHistory(nil, payload, false, true); aErr != nil || len(items) != 1 || estimateItems(items) != want {
				t.Fatalf("same-origin replay estimate=%d, want %d, err=%v", estimateItems(items), want, aErr)
			}
			row := domain.CommitRecord{CommitIndex: 2, Payload: payload}
			s.Usage = domain.CommitRecord{CommitIndex: 2, Payload: domain.ProviderRequestLogPayload{InputTokens: new(int64(73))}}
			s.recordUnmeteredOutput([]domain.CommitRecord{row})
			if estimateOutput(row) != want || s.unmeteredOutput != want {
				t.Fatalf("%T estimate=%d unmetered=%d, want %d", payload, estimateOutput(row), s.unmeteredOutput, want)
			}
		}
		if got := estimateItem(llm.UnknownItem{Protocol: llm.ProtocolResponses, Text: "AB", Raw: []byte(`{"type":"opaque","encrypted_content":"` + blob + `"}`)}); got != 9 {
			t.Fatalf("blob len=%d: opaque preview estimate=%d, want 9", len(blob), got)
		}
	}
	// Multimodal native items preserve order and shift storage keys past skipped opaque parts.
	native := llm.UnknownItem{Protocol: llm.ProtocolResponses, Text: "AB", Raw: []byte(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"A"},{"type":"opaque"},{"type":"input_image","image_url":"https://example.org/i.png"},{"type":"output_text","text":"B"}]}`)}
	raw, err := domain.EncodeInputItem(native)
	if err != nil {
		t.Fatal(err)
	}
	preview := []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "AB"}}
	for _, payload := range []domain.CommitPayload{domain.AssistantFinalPayload{Parts: preview, ProviderItem: raw}, domain.AssistantCommentaryPayload{Parts: preview, ProviderItem: raw}} {
		h, ok := trimRecord(domain.CommitRecord{CommitIndex: 1, Payload: payload})
		if !ok || h.Validate() != nil || len(h.Parts) != 3 || h.Parts[0].Text != "A" || h.Parts[1].URL != "https://example.org/i.png" || h.Parts[2].Text != "B" || h.Text != "" {
			t.Fatalf("lost multimodal sequence: %+v", h)
		}
		if closed, cOk := trimClosed(domain.RetainedItem{Item: native, SourcePos: h.SourcePos, StorageKeys: map[int]string{2: "key"}}, false); !cOk || closed.Validate() != nil || len(closed.Parts) != 3 || closed.Parts[1].URL != "" || closed.StorageKeys[1] != "key" {
			t.Fatalf("lost native media key: %+v", closed)
		}
	}
	// Only CompletedToolPayload emits a public tool title without leaking private args/output.
	tool := domain.CompletedToolPayload{Call: domain.ToolCall{Name: "apply_patch", Arguments: []byte(`{"name":"Update config","patch":"private"}`), CallID: "private"}, Result: domain.ToolResult{Output: []byte(`"private"`)}}
	h, ok := trimRecord(domain.CommitRecord{CommitIndex: 2, Payload: tool})
	if !ok || h.ToolName != "apply_patch" || h.ToolTitle != "Update config" || h.Validate() != nil {
		t.Fatalf("bad title: %+v", h)
	}
	rendered := renderHistory(h)
	if !strings.Contains(rendered.Text, "[tool: apply_patch] Update config") {
		t.Fatalf("rendered tool history missing title: %q", rendered.Text)
	}
	legacyRendered := renderHistory(domain.TrimHistoryItem{Kind: string(domain.CommitTypeWorkCompletedTool), ToolName: "apply_patch"})
	if !strings.Contains(legacyRendered.Text, "[tool: apply_patch]") {
		t.Fatalf("rendered legacy tool history mismatch: %q", legacyRendered.Text)
	}
	ref := domain.RetainedItem{PortableTool: true, Item: llm.MessageItem{Text: "private"}, SourcePos: &domain.ReplaySourcePos{CommitIndex: 1, Kind: string(domain.CommitTypeSnapshotPendingTools), ToolName: tool.Call.Name, ToolTitle: "Update config", InstanceID: "instance", Group: "1"}}
	if _, allowed := trimClosed(ref, false); allowed {
		t.Fatal("duplicate title from manifest")
	}
	ref.SourcePos.CommitIndex, ref.SourcePos.Kind = 2, tool.PayloadType()
	closed, ok := trimClosed(ref, false)
	if encoded, mErr := json.Marshal([]domain.TrimHistoryItem{h, closed}); !ok || closed.Validate() != nil || closed.ToolName != h.ToolName || closed.ToolTitle != h.ToolTitle || mErr != nil || strings.Contains(string(encoded), "private") {
		t.Fatalf("tool data leaked or missing title: %s %v", encoded, mErr)
	}
}

func TestTrimGenerationLaws(t *testing.T) {
	if got := selectTrimPlan(nil, nil).buildPrefix(); got == nil || len(got) != 0 {
		t.Fatalf("empty selection must return non-nil empty slice: %#v", got)
	}
	// Same CommitPos across slots and generations forms one atomic unit owned by the
	// earliest generation; distinct PartIndex values stay independent.
	kind := string(domain.CommitTypeAssistantMessageFinal)
	item := func(idx int64, part int32, slot, size int) domain.TrimHistoryItem {
		return domain.TrimHistoryItem{Kind: kind, Text: strings.Repeat("a", size), SourcePos: &domain.ReplaySourcePos{CommitIndex: idx, PartIndex: part, Slot: slot, Kind: kind}}
	}
	slot0Old, slot1Fresh, part1Fresh := item(10, 0, 0, 110000), item(10, 0, 1, 110000), item(10, 1, 0, 1000)
	atomic := selectTrimPlan([]domain.TrimHistoryItem{slot0Old}, []domain.TrimHistoryItem{slot0Old, slot1Fresh, part1Fresh})
	if len(atomic.units) != 2 || atomic.units[0].fresh || !atomic.units[1].fresh || len(atomic.units[0].members) != 2 || len(atomic.units[1].members) != 1 {
		t.Fatalf("unexpected slot grouping/ownership: %+v", atomic.units)
	}
	// Combined cost of (10,0) exceeds 64000 so both slots drop together, while (10,1) survives.
	if got := atomic.buildPrefix(); len(got) != 1 || got[0].SourcePos.PartIndex != 1 {
		t.Fatalf("multi-slot unit not atomic or merged across PartIndex: %+v", got)
	}
	// Multi-generation progression preserves determinism, idempotence, and fresh budget share.
	var old []domain.TrimHistoryItem
	for gen := int64(1); gen <= 5; gen++ {
		fresh := make([]domain.TrimHistoryItem, 0, 6)
		for i := range int64(6) {
			k := kind
			if gen == 1 {
				k = domain.PayloadTypeUserMessage
			}
			fresh = append(fresh, domain.TrimHistoryItem{Kind: k, Text: strings.Repeat("a", 33000), SourcePos: &domain.ReplaySourcePos{CommitIndex: gen*10 + i, Kind: k}})
		}
		next := selectTrimPlan(old, fresh).buildPrefix()
		if !reflect.DeepEqual(next, selectTrimPlan(old, fresh).buildPrefix()) || !reflect.DeepEqual(next, selectTrimPlan(next, nil).buildPrefix()) {
			t.Fatalf("generation %d selection not deterministic/idempotent", gen)
		}
		price := func(leaf domain.TrimHistoryItem) int64 { return 8 + (3*int64(len(renderHistory(leaf).Text))+9)/10 }
		var total, freshCost int64
		for _, leaf := range next {
			cost := price(leaf)
			total += cost
			if leaf.SourcePos.CommitIndex >= gen*10 {
				freshCost += cost
			}
		}
		if total > 64000 || freshCost+price(fresh[0]) <= 48000 || (len(old) > 0 && freshCost == total) {
			t.Fatalf("generation %d violated fresh/inherited balance: total=%d fresh=%d", gen, total, freshCost)
		}
		old = next
	}
	// Stable media strips transient URLs and keeps an oversized latest user whole.
	p := domain.UserMessagePayload{Parts: []domain.MessagePart{
		{Type: domain.MessagePartTypeFile, Text: "caption", StorageKey: "key", URL: "private", Name: "example", Metadata: []byte(`{"media_type":"video","private":true}`)},
		{Type: domain.MessagePartTypeText, Text: "tail"},
	}}
	first, ok := trimRecord(domain.CommitRecord{CommitIndex: 1, Payload: p})
	if !ok || first.Validate() != nil || len(first.Parts) != 3 || first.Parts[1].MediaType != "video" || first.Parts[1].URL != "" || first.StorageKeys[1] != "key" {
		t.Fatalf("bad media: %+v", first)
	}
	for range 16 {
		p.Parts = append(p.Parts, domain.MessagePart{Type: domain.MessagePartTypeFile, StorageKey: "key"})
	}
	large, ok := trimRecord(domain.CommitRecord{CommitIndex: 99, Payload: p})
	if !ok || !reflect.DeepEqual(selectTrimPlan(old, []domain.TrimHistoryItem{large}).buildPrefix(), []domain.TrimHistoryItem{large}) {
		t.Fatal("oversized latest user must remain whole")
	}
}

// Enumerate legal prefix subsets using fixed 64000/48000 budgets.
// Rank by (keepK, guaranteedFresh, oldCount, totalFresh) and record the best
// mask per cardinality so every eviction step is checked directly.
func trimOracle(units []trimUnit) ([]int, int) {
	const budget, freshCap = int64(64000), int64(48000)
	bestByCard := make([]int, len(units)+1)
	scoreByCard := make([][4]int, len(units)+1)
	for i := range bestByCard {
		bestByCard[i] = -1
	}
	bestMask, bestScore := 0, [4]int{-1, -1, -1, -1}
outer:
	for mask := range 1 << len(units) {
		var total, reqFresh int64
		hasOptional, keepK, card := false, 0, 0
		for i, u := range units {
			if mask&(1<<i) == 0 {
				continue
			}
			card++
			cost := min(u.cost, budget+1)
			total += cost
			if u.required {
				keepK = 1
				if u.fresh {
					reqFresh += cost
				}
			} else {
				hasOptional = true
			}
		}
		if hasOptional && total > budget {
			continue
		}
		oldCount, newCount, guaranteed := 0, 0, 0
		for i, u := range units {
			if mask&(1<<i) == 0 || u.required {
				continue
			}
			var preceding int64
			for j, v := range units {
				if v.required || v.fresh != u.fresh || v.tier < u.tier || (v.tier == u.tier && j <= i) {
					continue
				}
				if mask&(1<<j) == 0 {
					continue outer
				}
				preceding += min(v.cost, budget+1)
			}
			if !u.fresh {
				oldCount++
				continue
			}
			newCount++
			if preceding+min(u.cost, budget+1)+reqFresh <= freshCap || preceding+reqFresh == 0 {
				guaranteed++
			}
		}
		rank := [4]int{keepK, guaranteed, oldCount, newCount}
		if bestByCard[card] < 0 || slices.Compare(rank[:], scoreByCard[card][:]) > 0 {
			bestByCard[card], scoreByCard[card] = mask, rank
		}
		if slices.Compare(rank[:], bestScore[:]) > 0 {
			bestMask, bestScore = mask, rank
		}
	}
	return bestByCard, bestMask
}

func keepBits(keep []bool) int {
	mask := 0
	for i, k := range keep {
		if k {
			mask |= 1 << i
		}
	}
	return mask
}

func TestTrimOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(101, 203))
	costs := []int64{1, 7999, 8000, 9000, 10000, 16000, 20000, 24000, 30000, 40000, 48000, 48001, 52000, 64000, 64001, math.MaxInt64}
	for range 4000 {
		units := make([]trimUnit, rng.IntN(10))
		for i := range units {
			units[i] = trimUnit{cost: costs[rng.IntN(len(costs))], tier: 1 + rng.IntN(4), fresh: rng.IntN(2) == 0}
		}
		if anchor := rng.IntN(len(units) + 1); anchor < len(units) {
			units[anchor].required = true
		}
		keep, evict := trimSelectionWithEviction(units)
		gotMask := keepBits(keep)
		bestByCard, wantMask := trimOracle(units)
		if gotMask != wantMask {
			t.Fatalf("units %+v: keep=%b, oracle=%b", units, gotMask, wantMask)
		}
		mask, card := gotMask, bits.OnesCount(uint(gotMask))
		for _, idx := range evict {
			if idx < 0 || idx >= len(units) || mask&(1<<idx) == 0 {
				t.Fatalf("units %+v: invalid/duplicate evict idx=%d in %v", units, idx, evict)
			}
			mask &^= 1 << idx
			card--
			if mask != bestByCard[card] {
				t.Fatalf("units %+v: after evict %d got mask %b, want card-%d best %b", units, idx, mask, card, bestByCard[card])
			}
		}
		if mask != 0 {
			t.Fatalf("units %+v: evict %v omitted kept mask %b", units, evict, mask)
		}
		for _, deficit := range []int64{1, 5000, 48000, math.MaxInt64} {
			sel := trimSelectionPlan{units: units, keep: slices.Clone(keep), evictOrder: evict}
			rest := evict
			for len(rest) > 0 {
				before := keepBits(sel.keep)
				next := evictPrefixBatch(&sel, rest, deficit)
				if len(next) >= len(rest) || !slices.Equal(next, rest[len(rest)-len(next):]) {
					t.Fatalf("units %+v deficit=%d: invalid batch progress", units, deficit)
				}
				removed := rest[:len(rest)-len(next)]
				var dropped int64
				remMask := 0
				for _, idx := range removed {
					remMask |= 1 << idx
					if len(removed) > 1 && units[idx].required {
						t.Fatalf("units %+v deficit=%d: required anchor in batch %v", units, deficit, removed)
					}
					if dropped >= deficit {
						t.Fatalf("eviction continued after satisfying deficit %d: %v", deficit, removed)
					}
					dropped += units[idx].cost
				}
				if keepBits(sel.keep) != before&^remMask {
					t.Fatalf("units %+v deficit=%d: keep mismatch after removing %v", units, deficit, removed)
				}
				if dropped < deficit && len(next) > 0 && !units[next[0]].required {
					t.Fatalf("units %+v deficit=%d: stopped before non-required %d (dropped=%d)", units, deficit, next[0], dropped)
				}
				rest = next
			}
		}
	}
}

func TestTrimEstimate(t *testing.T) {
	if satSum(math.MaxInt64-1, 2, 3) != math.MaxInt64 || estimateText("") != 0 || estimateBytes(math.MaxInt64) < 0 {
		t.Fatal("broken saturation, zero estimate, or overflow guard")
	}
	for b := int64(1); b <= 500; b++ {
		if est := estimateBytes(b); est*10 < b*3 || (est-1)*10 >= b*3 {
			t.Fatalf("estimateBytes(%d)=%d violates ceil(3b/10)", b, est)
		}
	}
	for _, budget := range []int{16000, 48000, 64000} {
		maxBytes := (budget - 8) * 10 / 3
		for _, size := range []int{maxBytes, maxBytes + 1} {
			if got := estimateItem(llm.MessageItem{Text: strings.Repeat("a", size)}); (got <= int64(budget)) != (size <= maxBytes) {
				t.Fatalf("size=%d estimate=%d violates budget %d", size, got, budget)
			}
		}
	}
	for _, s := range []string{"ab", "abcd", "中文中文", "A中\U0001F600", "[Progress Note] 中", "a中b\U0001F600cdefgh"} {
		want := estimateItem(llm.MessageItem{Text: s})
		runes := []rune(s)
		parts := make([]llm.ContentPart, 0, len(runes))
		domainParts := make([]domain.MessagePart, 0, len(runes))
		separate := make([]llm.InputItem, 0, len(runes))
		for _, r := range runes {
			seg := string(r)
			parts = append(parts, llm.ContentPart{Type: llm.ContentPartTypeText, Text: seg})
			domainParts = append(domainParts, domain.MessagePart{Type: domain.MessagePartTypeText, Text: seg})
			separate = append(separate, llm.MessageItem{Text: seg})
		}
		if got := estimateItem(llm.MessageItem{Parts: parts}); got != want {
			t.Fatalf("MessageItem split %q: got %d, want %d", s, got, want)
		}
		if got := estimateItem(llm.ToolResultItem{Output: string(runes[0]), Parts: parts[1:]}); got != want {
			t.Fatalf("ToolResultItem split %q: got %d, want %d", s, got, want)
		}
		if got := estimateItem(llm.UnknownItem{Text: "ignored", Parts: parts}); got != want {
			t.Fatalf("UnknownItem split %q: got %d, want %d", s, got, want)
		}
		if got := estimateAssistantOutput(domainParts, nil); got != want {
			t.Fatalf("estimateAssistantOutput split %q: got %d, want %d", s, got, want)
		}
		if len(runes) > 1 && estimateItems(separate) < want+int64(len(runes)-1)*8 {
			t.Fatalf("separate messages %q missed per-message overhead", s)
		}
	}
	mediaCost := func(blob string) int64 {
		return estimateItems([]llm.InputItem{
			llm.MessageItem{Parts: []llm.ContentPart{
				{Type: llm.ContentPartTypeText, Text: "abcde"},
				{Type: llm.ContentPartTypeImageURL, URL: blob},
				{Type: llm.ContentPartTypeImageBase64, Data: blob},
				{Type: llm.ContentPartTypeFile, MediaType: "video", Filename: "a.mov", URL: blob},
				{Type: llm.ContentPartTypeFile, MediaType: "audio", Data: blob},
			}},
			llm.ReasoningItem{EncryptedContent: blob},
		})
	}
	wantMedia := int64(16 + 2 + 2*imageEstimate + 2*fileEstimate + 2)
	if mediaCost("") != wantMedia || mediaCost(strings.Repeat("x", 100000)) != wantMedia {
		t.Fatalf("media estimate changed with blob size")
	}
	if got := estimateAssistantOutput([]domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "a", Name: "f.bin"}, {Type: domain.MessagePartTypeFile}}, nil); got != 8+1+2+fileEstimate {
		t.Fatalf("assistant output file+name=%d, want %d", got, 8+1+2+fileEstimate)
	}
}

func TestFitReplacement(t *testing.T) {
	t.Parallel()
	// Build a multi-zone fixture where every eviction zone and active W carry a distinct StorageKey.
	// Eviction order: img-n2 (N2\N1) -> img-o1 (O1) -> img-n1 (N1) -> img-k (K); img-w stays intact.
	imgItem := func(idx int64, kind, key string, textLen int) domain.TrimHistoryItem {
		return domain.TrimHistoryItem{
			Kind: kind, SourcePos: &domain.ReplaySourcePos{CommitIndex: idx, Kind: kind},
			Parts:       []llm.ContentPart{{Type: llm.ContentPartTypeText, Text: strings.Repeat("x", textLen)}, {Type: llm.ContentPartTypeImageURL}},
			StorageKeys: map[int]string{1: key},
		}
	}
	o1 := imgItem(1, string(domain.CommitTypeAssistantMessageFinal), "img-o1", 15000)
	n2 := imgItem(2, string(domain.CommitTypeAssistantMessageFinal), "img-n2", 25000)
	n1 := imgItem(3, string(domain.CommitTypeAssistantMessageFinal), "img-n1", 120000)
	anchor := imgItem(4, domain.PayloadTypeUserMessage, "img-k", 15000)
	activeRaw, err := domain.EncodeRetainedItem(domain.RetainedItem{
		SourcePos:   &domain.ReplaySourcePos{CommitIndex: 5, Kind: domain.PayloadTypeUserMessage},
		StorageKeys: map[int]string{0: "img-w"},
		Item: llm.MessageItem{Role: llm.RoleUser, Parts: []llm.ContentPart{
			{Type: llm.ContentPartTypeImageURL}, {Type: llm.ContentPartTypeText, Text: strings.Repeat("w", 2000)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	makePlan := func() trimPlan {
		sel := selectTrimPlan([]domain.TrimHistoryItem{o1}, []domain.TrimHistoryItem{n2, n1, anchor})
		if len(sel.evictOrder) != 4 {
			t.Fatalf("expected 4 distinct eviction zones, got %v", sel.evictOrder)
		}
		return trimPlan{
			hasBusiness: true, fresh: true, selection: sel,
			point: domain.CompactionHandoffPayload{
				ThroughCommitIndex: 4, Prefix: &domain.TrimCompactionPrefix{Items: sel.buildPrefix()},
				RetainedItems: []jsontext.Value{activeRaw}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{0}},
			},
		}
	}
	s := switchStep()
	s.profile.Model.SupportsVision = new(true)
	s.Session.HeadCommitIndex = 5
	// Enumerate legal survivors by priority, independently of the eviction list.
	priority := []domain.TrimHistoryItem{anchor, n1, o1, n2}
	costs := make([]int64, len(priority)+1)
	textCost := func(n int) int64 { return (3*int64(n) + 9) / 10 }
	costs[0] = 8 + textCost(len(s.handoffMessage().Text)) + 8 + 1024 + textCost(2000)
	for i, h := range priority {
		bytes := 0
		for _, part := range renderHistory(h).Parts {
			bytes += len(part.Text)
		}
		costs[i+1] = costs[i] + 8 + 1024 + textCost(bytes)
	}
	var lookups [][]string
	s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
		lookups = append(lookups, slices.Sorted(slices.Values(keys)))
		out := make(map[string]string, len(keys))
		for _, key := range keys {
			out[key] = "https://example.com/" + key
		}
		return out, nil
	}
	// Each cost is a strict cut. The extra endpoint admits every candidate.
	bounds := append(slices.Clone(costs), costs[len(priority)]+1)
	for _, policy := range []shrinkPolicy{shrinkNone, shrinkDetach, shrinkRequireSaving, shrinkStrict, shrinkBestEffort} {
		for hard, limit := range bounds {
			s.profile.Model.ContextWindow = new(limit)
			for saving, baseline := range bounds {
				lookups = nil
				plan := makePlan()
				point, fitErr := s.fitReplacement(t.Context(), &plan, replaceRule{policy: policy, baseline: baseline})
				if hard == 0 {
					if ae, ok := errors.AsType[*apperr.Error](fitErr); !ok || ae.Code != llm.CodeContextWindowExceeded || len(lookups) != 0 {
						t.Fatalf("policy=%d: infeasible active work: err=%v lookups=%v", policy, fitErr, lookups)
					}
					continue
				}
				if (policy == shrinkRequireSaving && saving < hard) || (policy == shrinkStrict && saving == 0) {
					if !errors.Is(fitErr, errNoCompactableHistory) || len(lookups) != 0 {
						t.Fatalf("policy=%d: unsatisfied savings: err=%v lookups=%v", policy, fitErr, lookups)
					}
					continue
				}
				count := hard - 1
				if policy == shrinkStrict || policy == shrinkBestEffort {
					count = min(count, max(0, saving-1))
				}
				keys := []string{"img-w"}
				for _, item := range priority[:count] {
					keys = append(keys, item.StorageKeys[1])
				}
				slices.Sort(keys)
				if fitErr != nil || point.Prefix == nil || len(point.Prefix.Items) != count || !reflect.DeepEqual(point.RetainedItems, []jsontext.Value{activeRaw}) ||
					len(lookups) != 1 || !slices.Equal(lookups[0], keys) {
					t.Fatalf("policy=%d limit=%d base=%d: err=%v keys=%v want=%v", policy, limit, baseline, fitErr, lookups, keys)
				}
			}
		}
	}
}

func TestZeroCheckpointSwitchSkipsPlanTrim(t *testing.T) {
	t.Parallel()
	s := switchStep()
	tx := &forbidReadTx{}
	s.Owner.Tx = tx
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("hello")})
	rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("world")}, domain.CompletedSuccessPayload{}, s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest))
	if point, err := replayTarget(s, rows).Checkpoint(t.Context(), false, nil, rows[len(rows)-1].CommitIndex); err != nil || point != (store.CommitInput{}) || tx.reads != 0 {
		t.Fatalf("zero-checkpoint valid switch failed: point=%+v reads=%d err=%v", point, tx.reads, err)
	}
	s.profile.Model.ContextWindow = new(int64(1))
	if _, err := replayTarget(s, rows).Checkpoint(t.Context(), false, nil, rows[len(rows)-1].CommitIndex); err == nil || tx.reads == 0 {
		t.Fatalf("expected oversized switch to invoke planTrim read tx: reads=%d err=%v", tx.reads, err)
	}
}

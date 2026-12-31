package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type observedTurn = store.TurnSnapshotResult

// Inject committed changes between the frozen read and each attempted append.
type beforeAppend struct {
	db.TenantTransactor
	inject   func(int)
	attempts int
}

type capturedInput struct {
	Role    string `json:"role"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
}

type itemMark struct{ role, text string }

func (b *beforeAppend) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	b.attempts++
	b.inject(b.attempts)
	return b.TenantTransactor.WithinTenantTx(ctx, tenant, opts, fn)
}

func (b *beforeAppend) UnwrapTenantRead() db.TenantTransactor { return b.TenantTransactor }

func (s *providerPGSession) snapshot() observedTurn {
	s.t.Helper()
	var snap observedTurn
	if err := s.pool.WithinTenantRead(s.t.Context(), s.tenantID, func(ctx context.Context, r db.Reader) error {
		var e error
		snap, e = s.store.GetTurnSnapshot(ctx, r, store.TurnSnapshotParams{TenantID: s.tenantID, SessionID: s.sessionID, IncludeSettings: true, IncludeCompaction: true})
		return e
	}); err != nil {
		s.t.Fatal(err)
	}
	return snap
}

func (s *providerPGSession) appendParts(parts ...domain.CommitPayload) int64 {
	s.t.Helper()
	group := make([]store.CommitInput, len(parts))
	for i, p := range parts {
		group[i].Payload = p
	}
	var res store.AppendCommitGroupResult
	if err := s.pool.WithinTenantTx(s.t.Context(), s.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
		var e error
		res, e = s.store.AppendCommitGroup(ctx, tx, store.AppendCommitGroupParams{TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, Commits: group})
		return e
	}); err != nil {
		s.t.Fatal(err)
	}
	return res.CommitIndex
}

func (s *providerPGSession) exact(index int64, kinds ...domain.CommitType) []domain.CommitRecord {
	s.t.Helper()
	var rows []domain.CommitRecord
	err := s.pool.WithinTenantRead(s.t.Context(), s.tenantID, func(ctx context.Context, r db.Reader) error {
		var e error
		rows, e = s.store.GetCommitExact(ctx, r, store.GetCommitExactParams{TenantID: s.tenantID, SessionID: s.sessionID, CommitIndex: index})
		return e
	})
	if err != nil || len(rows) != len(kinds) {
		s.t.Fatalf("group %d: got %d parts, want %v: %v", index, len(rows), kinds, err)
	}
	for i, k := range kinds {
		if rows[i].CommitType != k || int(rows[i].PartIndex) != i {
			s.t.Fatalf("group %d part %d: got %s at %d, want %s", index, i, rows[i].CommitType, rows[i].PartIndex, k)
		}
	}
	return rows
}

func (s *providerPGSession) localPoint(index int64, resume bool, source string) domain.CompactionHandoffPayload {
	s.t.Helper()
	decision := domain.CommitTypeCompletedSuccess
	if resume {
		decision = domain.CommitTypeResume
	}
	rows := s.exact(index, domain.CommitTypeCompactionPoint, decision)
	suffix := source
	if source != "" {
		suffix += ":1"
	}
	point, ok := rows[0].Payload.(domain.CompactionHandoffPayload)
	if !ok || point.Summary != "" || point.ThroughCommitIndex <= 0 || rows[0].SourceEventID != source || rows[1].SourceEventID != suffix {
		s.t.Fatalf("invalid handoff or sources: %T %q %q", rows[0].Payload, rows[0].SourceEventID, rows[1].SourceEventID)
	}
	requireHistory(s.t, point)
	return point
}

func (s *providerPGSession) responsesTarget(mode llm.CompactionStrategyMode) (*providerModelStub, domain.SettingsChanges) {
	target := *s
	target.settings.Protocol, target.settings.ProviderID, target.settings.Model = llm.ProtocolResponses, llm.NewProviderID(), "local-target"
	target.caps = llm.CapabilitiesFor(llm.ResponsesConfig{})
	models := target.newModelStub(256000)
	models.profile.Compaction.Mode = mode
	return models, domain.SettingsChanges{Provider: &domain.ProviderSelection{ID: models.providerID, Protocol: llm.ProtocolResponses}, Model: &target.settings.Model}
}

func (s *providerPGSession) wireHTTP(models *providerModelStub, suffix string, h http.HandlerFunc) func() {
	srv := httptest.NewServer(h)
	exec := wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: true, HTTPClient: srv.Client()})
	target := domain.ResolvedTarget{
		ProviderID: models.providerID, Credential: spi.NoCredential(), Capabilities: models.profile.Capabilities,
		Endpoint: domain.ResolvedEndpoint{Protocol: models.profile.Protocol, BaseURL: srv.URL + suffix, DefaultModel: models.profile.Model.ID},
	}
	models.stream = func(ctx context.Context, req llm.StreamRequest, emit func(llm.StreamEvent) error) (llm.StreamResult, error) {
		return exec.Stream(ctx, target, req, emit)
	}
	return srv.Close
}

// Reopen from PostgreSQL so neither the configuration candidate nor a cached
// turn snapshot can supply the first request to the new upstream.
func (s *providerPGSession) firstHTTP(models *providerModelStub, compacted bool, active ...itemMark) string {
	t := s.t
	t.Helper()
	if len(models.streamReqs) != 0 {
		t.Fatal("configuration dispatched a request")
	}
	reqs := make(chan []capturedInput, 1)
	defer s.wireHTTP(models, "/v1", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string          `json:"model"`
			Input []capturedInput `json:"input"`
			Store *bool           `json:"store"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil || body.Model != models.profile.Model.ID || body.Store == nil || *body.Store || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected Responses request: %s model=%q store=%v err=%v", r.URL.Path, body.Model, body.Store, err)
		}
		select {
		case reqs <- body.Input:
		default:
			t.Error("repeated HTTP request")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"usage\":{\"input_tokens\":3,\"output_tokens\":2,\"total_tokens\":5}}}\n\n")
	})()
	state, group := s.readGroup(s.openProvider(models, nil).RequestLLM(t.Context(), nil))
	if state.Stage != domain.StateStageCompletedSuccess || len(models.streamReqs) != 1 || len(reqs) != 1 || group[domain.CommitTypeLogProviderRequest] == nil {
		t.Fatalf("first HTTP result: state=%s requests=%d", state.Stage, len(models.streamReqs))
	}
	input := <-reqs
	marks := make([]itemMark, len(input))
	for i, it := range input {
		var text strings.Builder
		for _, part := range it.Content {
			text.WriteString(part.Text)
		}
		marks[i] = itemMark{it.Role, text.String()}
	}
	assertProjectionMarks(t, marks, s.snapshot(), compacted, active...)
	return encoded(t, input)
}

func assertProjectionMarks(t *testing.T, items []itemMark, snap observedTurn, compacted bool, markers ...itemMark) {
	t.Helper()
	point, _ := snap.Compaction.Payload.(domain.CompactionHandoffPayload)
	if (point.Prefix != nil) != compacted {
		t.Fatalf("unexpected persisted partition at %d: compacted=%t", snap.Compaction.CommitIndex, compacted)
	}
	boundary, history := -1, ""
	if point.Prefix != nil {
		boundary, history = len(point.Prefix.Items), encoded(t, point.Prefix.Items)
		if boundary >= len(items) || items[boundary].role != string(llm.RoleDeveloper) || strings.TrimSpace(items[boundary].text) == "" {
			t.Fatalf("missing guidance at the persisted history boundary %d", boundary)
		}
	}
	last := -1
	for _, m := range markers {
		pos, count := -1, 0
		for i, item := range items {
			if n := strings.Count(item.text, m.text); n > 0 {
				pos, count = i, count+n
			}
		}
		if count != 1 || pos <= last || items[pos].role != m.role {
			t.Fatalf("expected one ordered %s occurrence of %q (count=%d idx=%d after=%d)", m.role, m.text, count, pos, last)
		}
		if pos == boundary || (pos < boundary) != strings.Contains(history, m.text) {
			t.Fatalf("%q crossed the history boundary %d at %d", m.text, boundary, pos)
		}
		last = pos
	}
	for i, item := range items {
		if i != boundary && item.role == string(llm.RoleDeveloper) && !slices.ContainsFunc(markers, func(m itemMark) bool {
			return i > boundary && m.role == item.role && strings.Contains(item.text, m.text)
		}) {
			t.Fatalf("unexpected privileged item at %d", i)
		}
	}
}

func inputMarks(items []llm.InputItem) []itemMark {
	marks := make([]itemMark, len(items))
	for i, it := range items {
		m, ok := it.(llm.MessageItem)
		if !ok {
			continue
		}
		var b strings.Builder
		b.WriteString(m.Text)
		for _, p := range m.Parts {
			b.WriteString(p.Text)
		}
		marks[i] = itemMark{string(m.Role), b.String()}
	}
	return marks
}

func userInput(text string) domain.UserMessagePayload {
	return domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: text}}}
}

func encoded(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func requireHistory(t *testing.T, p domain.CompactionHandoffPayload, texts ...string) {
	t.Helper()
	if p.Prefix == nil || p.Prefix.Items == nil {
		t.Fatal("missing inline history array")
	}
	history := encoded(t, p.Prefix.Items)
	for _, text := range texts {
		if strings.Count(history, text) != 1 {
			t.Fatalf("expected one historical occurrence of %q", text)
		}
	}
}

func requirePrecondition(t *testing.T, err error, code string) {
	t.Helper()
	if app, ok := errors.AsType[*apperr.Error](err); !ok || app.Kind != apperr.KindPrecondition || app.Code != code {
		t.Fatalf("got %v, want precondition %s", err, code)
	}
}

func assertUnchanged(t *testing.T, before, after observedTurn) {
	t.Helper()
	if after.Session.HeadCommitIndex != before.Session.HeadCommitIndex || after.Session.CommitSeq != before.Session.CommitSeq ||
		after.Session.MainTrackCommitIndex != before.Session.MainTrackCommitIndex || after.Session.TurnOpen != before.Session.TurnOpen ||
		!reflect.DeepEqual(before.Settings, after.Settings) ||
		!reflect.DeepEqual(before.Continuation, after.Continuation) || !reflect.DeepEqual(before.Compaction, after.Compaction) ||
		!reflect.DeepEqual(before.State, after.State) || !reflect.DeepEqual(before.Usage, after.Usage) {
		t.Fatalf("state mutated: head %d->%d", before.Session.HeadCommitIndex, after.Session.HeadCommitIndex)
	}
}

func rateLimited() providerStubTurn {
	return providerStubTurn{err: &llm.ProtocolError{Protocol: llm.ProtocolResponses, StatusCode: http.StatusTooManyRequests, Retryable: true}}
}

func overflowTurn(p llm.Protocol) providerStubTurn {
	return providerStubTurn{err: &llm.ProtocolError{Protocol: p, StatusCode: http.StatusBadRequest, ContextWindowExceeded: true}}
}

func assertOverflowSettled(t *testing.T, s *providerPGSession, models *providerModelStub, before observedTurn, idx int64, err error) observedTurn {
	t.Helper()
	after, reqs := s.snapshot(), models.streamReqs
	var prior string
	if cur, ok := before.Continuation.Payload.(domain.ContinuationGeminiPayload); ok {
		prior = cur.InteractionID
	}
	if len(reqs) == 0 || len(reqs) > 2 || idx == 0 || reqs[0].ContinuationID != prior {
		t.Fatalf("unsettled overflow: idx=%d reqs=%d cursor=%q err=%v", idx, len(reqs), prior, err)
	}
	if len(reqs) == 1 {
		if err == nil || after.Compaction.CommitIndex != before.Compaction.CommitIndex || after.State.Stage != domain.StateStageCompletedFailure {
			t.Fatalf("single-attempt overflow: cp=%d->%d stage=%s err=%v", before.Compaction.CommitIndex, after.Compaction.CommitIndex, after.State.Stage, err)
		}
		return after
	}
	if after.Compaction.CommitIndex <= before.Compaction.CommitIndex || (prior != "" && reqs[1].ContinuationID != "") {
		t.Fatalf("overflow retry did not advance checkpoint or clear cursor: cp=%d->%d cursor=%q", before.Compaction.CommitIndex, after.Compaction.CommitIndex, reqs[1].ContinuationID)
	}
	s.localPoint(after.Compaction.CommitIndex, true, "")
	if (err == nil) != (after.State.Stage == domain.StateStageCompletedSuccess) || (err != nil && after.State.Stage != domain.StateStageCompletedFailure) {
		t.Fatalf("inconsistent terminal outcome: stage=%s err=%v", after.State.Stage, err)
	}
	return after
}

func TestLocalCompactionInvariants(t *testing.T) {
	assertStep := func(t *testing.T, s, w *providerPGSession, models *providerModelStub, resume bool, source string) domain.CompactionHandoffPayload {
		t.Helper()
		before, calls := s.snapshot(), len(models.streamReqs)
		idx, err := w.openProvider(models, nil).Compact(t.Context(), new(resume))
		after := s.snapshot()
		if err != nil || idx != before.Session.HeadCommitIndex+1 || len(models.streamReqs) != calls {
			t.Fatalf("compact: idx=%d head=%d calls=%d err=%v", idx, before.Session.HeadCommitIndex, len(models.streamReqs), err)
		}
		p := s.localPoint(idx, resume, source)
		if resume != (after.State.Stage == domain.StateStageResuming && after.State.ResumeReason == domain.ResumeReasonUserRequest) || (!resume && after.State.Stage != domain.StateStageCompletedSuccess) {
			t.Fatalf("unexpected state: %+v", after.State)
		}
		next, repErr := s.openProvider(models, nil).Compact(t.Context(), new(resume))
		requirePrecondition(t, repErr, public.CodeInvalidInput)
		if next != 0 || len(models.streamReqs) != calls {
			t.Fatalf("repeat mutated state: idx=%d calls=%d", next, len(models.streamReqs))
		}
		assertUnchanged(t, after, s.snapshot())
		return p
	}

	for _, tc := range []struct {
		resume bool
		source string
	}{{false, ""}, {true, "control:manual"}} {
		t.Run(fmt.Sprintf("history/resume=%t/source=%s", tc.resume, tc.source), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "first-question")
			models := s.newModelStub(256000)
			models.profile.Compaction.Mode = llm.CompactionStrategyDisabled
			before := s.snapshot()
			idx, err := s.openProvider(models, nil).Compact(t.Context(), new(tc.resume))
			requirePrecondition(t, err, public.CodeInvalidInput)
			if idx != 0 || len(models.streamReqs) != 0 {
				t.Fatalf("empty compact side effects: idx=%d calls=%d", idx, len(models.streamReqs))
			}
			assertUnchanged(t, before, s.snapshot())
			s.appendParts(domain.CompletedSuccessPayload{})
			pred := public.CommitPos{CommitIndex: s.appendParts(domain.ProgressNotePayload{Message: "prior-note"}, domain.DiagnosticLogPayload{Code: "trace", Message: "predecessor"}), PartIndex: 1}
			s.appendParts(userInput("live-question"))
			s.appendParts(domain.ProgressNotePayload{Message: "live-note"})
			w := *s
			if tc.source != "" {
				w.store = s.store.WithControl(tc.source)
			}
			p := assertStep(t, s, &w, models, tc.resume, tc.source)
			requireHistory(t, p, "first-question")
			if p.ThroughCommitIndex != pred.CommitIndex || p.ThroughPartIndex != pred.PartIndex ||
				!slices.Equal(p.ReplayBoundary.Questions, []int{0}) || !slices.Equal(p.ProgressOffsets, []int{1}) ||
				len(p.RetainedItems) != 2 || !strings.Contains(string(p.RetainedItems[0]), "live-question") || !strings.Contains(string(p.RetainedItems[1]), "live-note") {
				t.Fatalf("predecessor or work drifted: %+v (want %+v)", p, pred)
			}
		})
	}

	t.Run("continuation detach idempotence", func(t *testing.T) {
		s := seedProviderPGSession(t, llm.GeminiInteractionsConfig{}, "gemini", "first")
		models := s.newModelStub(256000, providerStubTurn{res: llm.StreamResult{ContinuationID: "live-interaction"}})
		models.profile.Compaction.Mode = llm.CompactionStrategyDisabled
		_, g := s.readGroup(s.openProvider(models, nil).RequestLLM(t.Context(), nil))
		s.appendParts(domain.CompactionHandoffPayload{ThroughCommitIndex: s.lastIdx}, domain.CompletedSuccessPayload{})
		s.appendParts(g[domain.CommitTypeContinuation], g[domain.CommitTypeLogProviderRequest])
		assertStep(t, s, s, models, true, "")
	})

	depErr := errors.New("dependency failure")
	for _, fail := range []int{0, 1, 2} {
		t.Run("failure/"+strconv.Itoa(fail), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "first")
			s.appendParts(domain.CompletedSuccessPayload{})
			s.appendParts(userInput("required"))
			s.store = s.store.WithControl("control:local")
			before, models := s.snapshot(), s.newModelStub(256000)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			idx, err := s.openProvider(models, func(spec *domain.ProviderTurn) {
				if fail == 0 {
					spec.SystemPrompt = strings.Repeat("fixed prefix ", 100000)
					return
				}
				spec.LoadPrefix = func(context.Context, *domain.WorkspaceCwd) (domain.AgentContextPrefix, error) {
					if fail == 1 {
						return domain.AgentContextPrefix{}, depErr
					}
					cancel()
					return domain.AgentContextPrefix{}, ctx.Err()
				}
			}).Compact(ctx, new(true))
			if fail == 0 {
				requirePrecondition(t, err, llm.CodeContextWindowExceeded)
			} else if (fail == 1 && (!errors.Is(err, depErr) || hasErrCode(err, public.CodeInvalidInput))) || (fail == 2 && !errors.Is(err, context.Canceled)) {
				t.Fatalf("misclassified failure %d: %v", fail, err)
			}
			if idx != 0 || len(models.streamReqs) != 0 {
				t.Fatalf("failed compact side effects: idx=%d calls=%d", idx, len(models.streamReqs))
			}
			assertUnchanged(t, before, s.snapshot())
		})
	}

	t.Run("media keys and atomic close", func(t *testing.T) {
		img := func(k string) domain.MessagePart {
			return domain.MessagePart{Type: domain.MessagePartTypeImage, StorageKey: k, MIMEType: "image/png"}
		}
		open, hist, live := userInput(strings.Repeat("discarded ", 30000)), userInput("selected"), userInput("live")
		open.Parts, hist.Parts, live.Parts = append(open.Parts, img("expired")), append(hist.Parts, img("historical")), append(live.Parts, img("active"))
		s := seedProviderHistory(t, llm.ResponsesConfig{}, "local", open)
		s.appendParts(domain.CompletedSuccessPayload{})
		s.appendParts(hist)
		s.appendParts(domain.CompletedSuccessPayload{})
		s.appendParts(live)
		before, models := s.snapshot(), s.newModelStub(256000, assistantStopTurn("done", llm.MessagePhaseFinal, "answer", llm.Usage{}))
		if idx, err := s.openProvider(models, nil).Compact(t.Context(), new(true)); idx != 0 || err == nil || len(models.streamReqs) != 0 {
			t.Fatalf("missing resolver side effects: idx=%d err=%v", idx, err)
		}
		assertUnchanged(t, before, s.snapshot())
		batches, seal, closed := 0, 0, 0
		m, err := statemachine.New(domain.ProviderTurn{
			TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, EnableTurnCache: true,
			ResolveMedia: func(_ context.Context, tenant uuid.UUID, keys []string) (map[string]string, error) {
				batches++
				if tenant != s.tenantID || !slices.Equal(keys, []string{"active", "historical"}) {
					t.Fatalf("wrong media batch: %v", keys)
				}
				return map[string]string{"historical": "https://media.example/history.png", "active": "https://media.example/active.png"}, nil
			},
			BeforeTerminalCommit: func(context.Context) (bool, error) { seal++; return true, nil },
			OnTurnClosed:         func() { closed++ },
		}, s.pool, s.store, models, nil)
		if err != nil {
			t.Fatal(err)
		}
		idx, err := m.Compact(t.Context(), new(true))
		if err != nil || idx != before.Session.HeadCommitIndex+1 || batches != 1 || seal != 0 || closed != 0 || len(models.streamReqs) != 0 {
			t.Fatalf("media compact: idx=%d batches=%d sealed=%d closed=%d err=%v", idx, batches, seal, closed, err)
		}
		p := s.localPoint(idx, true, "")
		if len(p.Prefix.Items) != 1 || p.Prefix.Items[0].StorageKeys[1] != "historical" || len(p.RetainedItems) != 1 || strings.Contains(encoded(t, p), "media.example") {
			t.Fatalf("stored media keys corrupted or replaced by URL: %+v", p)
		}
		if ret, rErr := domain.DecodeRetained(p.RetainedItems[0]); rErr != nil || ret.StorageKeys[1] != "active" {
			t.Fatalf("active media keys: %+v (%v)", ret.StorageKeys, rErr)
		}
		st, _ := s.readGroup(m.RequestLLM(t.Context(), nil))
		after, input := s.snapshot(), encoded(t, models.streamReqs[0].Input)
		if st.Stage != domain.StateStageCompletedSuccess || after.Session.TurnOpen || batches != 2 || seal != 1 || closed != 1 || len(models.streamReqs) != 1 ||
			strings.Count(input, "media.example/history.png") != 1 || strings.Count(input, "media.example/active.png") != 1 || strings.Contains(input, "discarded") {
			t.Fatalf("terminal state=%s open=%t batches=%d sealed=%d closed=%d", st.Stage, after.Session.TurnOpen, batches, seal, closed)
		}
	})
}

func TestWindowProjectionSegmentationEquivalence(t *testing.T) {
	// Keep the sensitive 7,000-part boundary where per-part overhead would flip the lower size.
	const windowTokens, activeBytes = int64(256000), 14000
	est := func(n int) int64 { return (int64(n)*3 + 9) / 10 }
	sizes := []int{835000, 860000}
	if est(sizes[0])+est(activeBytes) >= windowTokens || est(sizes[1]) <= windowTokens {
		t.Fatalf("sizes %v do not bracket window %d", sizes, windowTokens)
	}
	for _, size := range sizes {
		var reference []itemMark
		for pi, parts := range []int{1, 7000} {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "earlier")
			s.appendParts(domain.AssistantFinalPayload{Parts: userInput(strings.Repeat("b", size)).Parts}, domain.CompletedSuccessPayload{})
			in := userInput("current-question")
			in.Parts = append(in.Parts, slices.Repeat(userInput(strings.Repeat("a", activeBytes/parts)).Parts, parts)...)
			s.appendParts(in)
			models := s.newModelStub(windowTokens, assistantStopTurn("r", llm.MessagePhaseFinal, "answer", llm.Usage{}))
			s.readGroup(s.openProvider(models, nil).RequestLLM(t.Context(), nil))
			snap := s.snapshot()
			isCompacted := snap.Compaction.CommitIndex != 0
			if len(models.streamReqs) != 1 || isCompacted != (est(size)+est(activeBytes) >= windowTokens) {
				t.Fatalf("size=%d parts=%d: reqs=%d compacted=%t", size, parts, len(models.streamReqs), isCompacted)
			}
			marks := inputMarks(models.streamReqs[0].Input)
			assertProjectionMarks(t, marks, snap, isCompacted, itemMark{string(llm.RoleUser), "current-question"})
			if pi == 0 {
				reference = marks
			} else if !slices.Equal(marks, reference) {
				t.Fatalf("size=%d: segmentation changed projected messages", size)
			}
		}
	}
}

func TestWindowInferenceEquivalenceAndSettlement(t *testing.T) {
	type obs struct {
		calls, retries int
		compacted      bool
		stage          domain.StateStage
		tokens         int64
		usageAtFinal   bool
		err            bool
	}
	overflow := overflowTurn(llm.ProtocolResponses)
	okTurn := assistantStopTurn("r", llm.MessagePhaseFinal, "ok", llm.Usage{InputTokens: new(int64(22))})
	for _, tc := range []struct {
		body  string
		turns []providerStubTurn
	}{
		{strings.Repeat("archived detail ", 80000), []providerStubTurn{okTurn}},
		{strings.Repeat("archived detail ", 20000), []providerStubTurn{overflow, okTurn}},
		{strings.Repeat("archived detail ", 20000), []providerStubTurn{rateLimited(), overflow, okTurn}},
		{strings.Repeat("archived detail ", 20000), []providerStubTurn{overflow, overflow}},
		{"short", []providerStubTurn{overflow}},
	} {
		t.Run(fmt.Sprintf("len=%d/turns=%d", len(tc.body), len(tc.turns)), func(t *testing.T) {
			succeed, compact := tc.turns[len(tc.turns)-1].err == nil, (3*len(tc.body)+9)/10 > 64000
			var cold obs
			for i, cache := range []bool{false, true} {
				s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "historical-question")
				s.cache = cache
				s.appendParts(domain.AssistantFinalPayload{Parts: userInput(tc.body).Parts}, domain.CompletedSuccessPayload{})
				s.appendParts(userInput("active-question"))
				before, models := s.snapshot(), s.newModelStub(256000, tc.turns...)
				idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
				after := s.snapshot()
				log, hasLog := after.Usage.Payload.(domain.ProviderRequestLogPayload)
				var tok int64
				if hasLog && log.InputTokens != nil {
					tok = *log.InputTokens
				}
				got := obs{len(models.streamReqs), int(log.Retries), after.Compaction.CommitIndex > before.Compaction.CommitIndex, after.State.Stage, tok, hasLog && after.Usage.CommitIndex == idx, errors.Is(err, overflow.err)}
				if got.calls != len(tc.turns) || got.compacted != compact {
					t.Fatalf("cache=%t: %+v err=%v", cache, got, err)
				}
				if pe, ok := errors.AsType[*llm.ProtocolError](tc.turns[0].err); ok && pe.StatusCode == http.StatusTooManyRequests {
					if _, ok := s.exact(before.Session.HeadCommitIndex+1, domain.CommitTypeLogOther)[0].Payload.(domain.RetryLogPayload); !ok {
						t.Fatal("missing durable 429 retry log")
					}
				}
				if compact {
					requireHistory(t, s.localPoint(after.Compaction.CommitIndex, true, ""), "historical-question")
					marks := inputMarks(models.streamReqs[len(models.streamReqs)-1].Input)
					assertProjectionMarks(t, marks, after, true, itemMark{string(llm.RoleUser), "active-question"})
					if slices.ContainsFunc(marks, func(m itemMark) bool { return strings.Contains(m.text, "archived detail") }) {
						t.Fatalf("cache=%t: retry retained archived body", cache)
					}
				}
				if (succeed && (err != nil || !got.usageAtFinal || got.tokens != *okTurn.res.Usage.InputTokens || got.retries != got.calls-1 || got.stage != domain.StateStageCompletedSuccess)) ||
					(!succeed && (!got.err || idx <= before.Session.HeadCommitIndex || got.stage != domain.StateStageCompletedFailure)) {
					t.Fatalf("cache=%t: bad settlement %+v err=%v", cache, got, err)
				}
				if i == 0 {
					cold = got
				} else if got != cold {
					t.Fatalf("cold/hot mismatch: %+v vs %+v", cold, got)
				}
			}
		})
	}

	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("ambiguous/partial=%t", partial), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "historical")
			s.appendParts(domain.CompletedSuccessPayload{})
			s.appendParts(userInput("live"))
			fail := providerStubTurn{err: &llm.ProtocolError{Protocol: llm.ProtocolResponses, StatusCode: http.StatusBadRequest, ContextWindowExceeded: true, OutcomeUncertain: !partial}}
			if partial {
				fail.events = []llm.StreamEvent{llm.TextDeltaEvent{Text: "started"}}
			}
			before, models := s.snapshot(), s.newModelStub(256000, fail)
			if idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil); idx != 0 || !errors.Is(err, fail.err) || len(models.streamReqs) != 1 {
				t.Fatalf("ambiguous overflow retried: idx=%d calls=%d err=%v", idx, len(models.streamReqs), err)
			}
			assertUnchanged(t, before, s.snapshot())
		})
	}

	for _, window := range []int64{256000, 128000, 0} {
		t.Run("rebind/"+strconv.FormatInt(window, 10), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "opening")
			s.cache = true
			before, final := s.snapshot(), assistantStopTurn("ok", llm.MessagePhaseFinal, "answer", llm.Usage{OutputTokens: new(int64(7))})
			models := s.newModelStub(1000000, rateLimited(), final)
			models.onBind = func(n int) error {
				if n == 2 {
					models.profile.Model.ContextWindow = new(window)
				}
				return nil
			}
			idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
			after, calls := s.snapshot(), len(models.streamReqs)
			s.exact(before.Session.HeadCommitIndex+1, domain.CommitTypeLogOther)
			if len(models.boundModels) != 2 {
				t.Fatalf("binds=%v", models.boundModels)
			}
			wantCode := public.CodeInvalidInput
			if window <= 0 {
				wantCode = llm.CodeProviderInvalidInput
			}
			if !hasErrCode(err, wantCode) || calls != 1 || after.HasUsage || after.Session.HeadCommitIndex != before.Session.HeadCommitIndex+int64(calls) {
				t.Fatalf("rebind window drift (%d): idx=%d calls=%d err=%v", window, idx, calls, err)
			}
		})
	}

	t.Run("rebind/cosmetic-label-only", func(t *testing.T) {
		s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "opening")
		s.cache = true
		before, final := s.snapshot(), assistantStopTurn("ok", llm.MessagePhaseFinal, "answer", llm.Usage{OutputTokens: new(int64(7))})
		models := s.newModelStub(1000000, rateLimited(), final)
		models.onBind = func(n int) error {
			if n == 2 {
				models.profile.Model.DisplayName = "Renamed Label Only"
			}
			return nil
		}
		idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
		after, calls := s.snapshot(), len(models.streamReqs)
		s.exact(before.Session.HeadCommitIndex+1, domain.CommitTypeLogOther)
		if len(models.boundModels) != 2 {
			t.Fatalf("binds=%v", models.boundModels)
		}
		log, ok := after.Usage.Payload.(domain.ProviderRequestLogPayload)
		if err != nil || idx != before.Session.HeadCommitIndex+int64(calls) || after.Usage.CommitIndex != idx || !ok || log.ContextWindowTokens == nil || *log.ContextWindowTokens != 1000000 || int(log.Retries) != calls-1 || log.OutputTokens == nil || *log.OutputTokens != *final.res.Usage.OutputTokens {
			t.Fatalf("bad cosmetic rebind usage: %+v err=%v", log, err)
		}
	})
}

func TestTakeoverBackoffTransparency(t *testing.T) {
	point := domain.CompactionHandoffPayload{ThroughCommitIndex: 2, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}, ReplayBoundary: &domain.ReplayBoundary{}}
	resume := domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	for _, tc := range []struct {
		legacy, cfg, direct bool
		extra               domain.CommitPayload
		source              string
	}{
		{},
		{legacy: true},
		{extra: domain.DiagnosticLogPayload{Code: "extra", Message: "extra"}},
		{extra: domain.ProgressNotePayload{Message: "extra", SystemNotice: domain.NoticeSystem}},
		{cfg: true},
		{source: "control:manual"},
		{direct: true},
	} {
		spent := !tc.direct && tc.source == "" && !tc.cfg && tc.extra == nil
		t.Run(fmt.Sprintf("spent=%t/legacy=%t/cfg=%t/src=%s/dir=%t", spent, tc.legacy, tc.cfg, tc.source, tc.direct), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "start")
			for attempt := int32(1); attempt <= 6; attempt++ {
				s.appendParts(domain.RetryLogPayload{Attempt: attempt, BackoffMS: 500, Reason: "transient provider rejection"})
			}
			group := []domain.CommitPayload{point, resume}
			if tc.legacy {
				group = []domain.CommitPayload{domain.CompactionSummaryPayload{Summary: "legacy"}, resume, domain.ProviderRequestLogPayload{ProviderID: s.settings.ProviderID, Protocol: s.settings.Protocol, Model: "old-summary-model"}}
			}
			if tc.extra != nil {
				group = append(group, tc.extra)
			}
			if tc.cfg {
				group = append([]domain.CommitPayload{s.settings}, group...)
			}
			w := *s
			if tc.source != "" {
				w.store = s.store.WithControl(tc.source)
			}
			w.appendParts(group...)
			s.appendParts(domain.ProgressNotePayload{Message: "after checkpoint"})
			head := s.appendParts(domain.ResumePayload{Reason: domain.ResumeReasonRecovery})
			if !tc.direct {
				s.store = s.store.WithControl("control:takeover")
			}
			s.restore429 = !tc.direct
			before, reject := s.snapshot(), rateLimited()
			models := s.newModelStub(256000, reject, assistantStopTurn("final", llm.MessagePhaseFinal, "done", llm.Usage{}))
			idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
			if spent {
				if idx != 0 || !errors.Is(err, reject.err) || len(models.streamReqs) != 1 {
					t.Fatalf("backoff restored incorrectly: idx=%d calls=%d err=%v", idx, len(models.streamReqs), err)
				}
				assertUnchanged(t, before, s.snapshot())
				return
			}
			if calls := int64(len(models.streamReqs)); err != nil || calls != 2 || idx != head+calls {
				t.Fatalf("new inference lost backoff: idx=%d calls=%d err=%v", idx, len(models.streamReqs), err)
			}
			if _, ok := s.exact(head+1, domain.CommitTypeLogOther)[0].Payload.(domain.RetryLogPayload); !ok {
				t.Fatal("expected durable backoff")
			}
		})
	}
}

func TestUpstreamOverflowShrinkAndDisconnect(t *testing.T) {
	t.Run("inherited prefix shrinks", func(t *testing.T) {
		active := strings.Repeat("w", 2000)
		s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", strings.Repeat("h", 4000))
		s.appendParts(domain.AssistantFinalPayload{Parts: userInput(strings.Repeat("a", 4000)).Parts}, domain.CompletedSuccessPayload{})
		s.appendParts(userInput(active))
		models := s.newModelStub(256000, overflowTurn(llm.ProtocolResponses), assistantStopTurn("ok", llm.MessagePhaseFinal, "recovered", llm.Usage{}))
		cpIdx, err := s.openProvider(models, nil).Compact(t.Context(), new(true))
		if err != nil || cpIdx == 0 {
			t.Fatalf("initial compact: idx=%d err=%v", cpIdx, err)
		}
		priorLen := len(s.localPoint(cpIdx, true, "").Prefix.Items)
		if priorLen == 0 {
			t.Fatal("expected non-empty inherited prefix")
		}
		before := s.snapshot()
		idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
		after := assertOverflowSettled(t, s, models, before, idx, err)
		if p := s.localPoint(after.Compaction.CommitIndex, true, ""); err != nil || len(models.streamReqs) != 2 || len(p.Prefix.Items) >= priorLen || strings.Count(encoded(t, models.streamReqs[1].Input), active) != 1 {
			t.Fatalf("prefix did not shrink (%d -> %d) err=%v", priorLen, len(p.Prefix.Items), err)
		}
	})

	t.Run("media downgrade preserves anchor", func(t *testing.T) {
		s := seedProviderHistory(t, llm.ChatCompletionsConfig{}, "chat", documentQuestion())
		s.appendParts(domain.AssistantFinalPayload{Parts: userInput(strings.Repeat("o", 750)).Parts}, domain.CompletedSuccessPayload{})
		s.appendParts(userInput("active-question"))
		models, calls := s.newModelStub(256000, overflowTurn(s.settings.Protocol), assistantStopTurn("ok", llm.MessagePhaseFinal, "recovered", llm.Usage{})), 0
		prov, err := statemachine.New(documentTurn(s, externalDocument, &calls), s.pool, s.store, models, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.readGroup(prov.Compact(t.Context(), new(true)))
		before := s.snapshot()
		idx, err := prov.RequestLLM(t.Context(), nil)
		after := assertOverflowSettled(t, s, models, before, idx, err)
		if err != nil || len(models.streamReqs) != 2 {
			t.Fatalf("expected one successful retry: requests=%d err=%v", len(models.streamReqs), err)
		}
		p, body := s.localPoint(after.Compaction.CommitIndex, true, ""), encoded(t, models.streamReqs[1].Input)
		parts := documentQuestion().Parts
		if len(p.Prefix.Items) != 1 || p.Prefix.Items[0].StorageKeys[1] != parts[1].StorageKey || !strings.Contains(body, parts[0].Text) || strings.Contains(body, externalDocument) || strings.Count(body, "active-question") != 1 {
			t.Fatalf("anchor lost or external URL leaked: %+v err=%v", p.Prefix.Items, err)
		}
	})

	// Detaching a rejected cursor is progress even with no local history to drop.
	t.Run("gemini", func(t *testing.T) {
		var keptAnchor bool
		for _, size := range []int{0, 2, 4000} {
			var firstPrefix *domain.TrimCompactionPrefix
			for _, second := range []providerStubTurn{assistantStopTurn("ok", llm.MessagePhaseFinal, "recovered", llm.Usage{}), overflowTurn(llm.ProtocolGeminiInteractions)} {
				s := seedProviderPGSession(t, llm.GeminiInteractionsConfig{}, "gemini-2.5-flash", strings.Repeat("g", max(1, size)))
				first := assistantStopTurn("done", llm.MessagePhaseFinal, strings.Repeat("r", max(1, size)), llm.Usage{})
				first.res.ContinuationID = "initial"
				s.readGroup(s.openProvider(s.newModelStub(256000, first), nil).RequestLLM(t.Context(), nil))
				const active = "active_tok"
				if size == 0 {
					s.appendParts(domain.CompactionHandoffPayload{ThroughCommitIndex: s.lastIdx, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}, ReplayBoundary: &domain.ReplayBoundary{}}, domain.ResumePayload{Reason: domain.ResumeReasonRecovery})
					tool := providerStubTurn{
						res:    llm.StreamResult{ContinuationID: "tool-cursor", FinishReason: llm.FinishReasonToolCalls},
						events: []llm.StreamEvent{llm.OutputItemEvent{Item: llm.ToolCallItem{CallID: "call_tok", Name: "read", Arguments: jsontext.Value(`{}`)}}},
					}
					prov := s.openProvider(s.newModelStub(256000, tool), nil)
					state, _ := s.readGroup(prov.RequestLLM(t.Context(), nil))
					if len(state.PendingCalls) != len(tool.events) {
						t.Fatalf("lost pending calls: %v", state.PendingCalls)
					}
					s.readGroup(prov.CompleteToolCall(t.Context(), state.PendingCalls[0], domain.ToolResult{Output: jsontext.Value(encoded(t, active))}))
				} else {
					s.appendParts(userInput(active))
				}
				before, models := s.snapshot(), s.newModelStub(256000, overflowTurn(s.settings.Protocol), second)
				idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
				after := assertOverflowSettled(t, s, models, before, idx, err)
				if len(models.streamReqs) != 2 || models.streamReqs[0].ContinuationID == "" || (second.err != nil) != (err != nil) {
					t.Fatalf("cursor was not retired exactly once: requests=%d err=%v", len(models.streamReqs), err)
				}
				prefix := s.localPoint(after.Compaction.CommitIndex, true, "").Prefix
				if firstPrefix != nil && !reflect.DeepEqual(firstPrefix, prefix) {
					t.Fatal("retry outcome changed the selected prefix")
				}
				firstPrefix = prefix
				input := models.streamReqs[1].Input
				if strings.Count(encoded(t, input), active) != 1 || len(prefix.Items) > 1 || (size == 0 && len(prefix.Items) != 0) {
					t.Fatalf("rejected delta changed active work or failed to shrink history: prefix=%d", len(prefix.Items))
				}
				if len(prefix.Items) > 0 {
					anchor := strings.Repeat("g", size)
					quoted := inputMarks(input)[0]
					if prefix.Items[0].Kind != domain.PayloadTypeUserMessage || quoted.role != string(llm.RoleUser) || !strings.Contains(quoted.text, anchor) || len(quoted.text) >= 2*size {
						t.Fatal("retained history is not a smaller user anchor")
					}
					keptAnchor = true
				}
			}
		}
		if !keptAnchor {
			t.Fatal("all rejected cursors lost their delivered anchor")
		}
	})

	for _, oversized := range []bool{false, true} {
		t.Run(fmt.Sprintf("gemini-opaque/oversized=%t", oversized), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.GeminiInteractionsConfig{}, "gemini-2.5-flash", "seed")
			first := assistantStopTurn("done", llm.MessagePhaseFinal, "first reply", llm.Usage{})
			first.res.ContinuationID = "initial"
			s.readGroup(s.openProvider(s.newModelStub(256000, first), nil).RequestLLM(t.Context(), nil))
			old := s.snapshot()
			cur, ok := old.Continuation.Payload.(domain.ContinuationGeminiPayload)
			if !ok {
				t.Fatal("missing initial Gemini continuation")
			}
			cur.InteractionID = "next"
			s.appendParts(domain.WorkUnknownPayload{Protocol: llm.ProtocolResponses, Raw: jsontext.Value(`{"type":"message","content":[{"type":"output_text","text":{}}]}`)}, domain.CompletedSuccessPayload{})
			s.appendParts(domain.AssistantFinalPayload{Parts: userInput("newer").Parts}, domain.CompletedSuccessPayload{}, cur, old.Usage.Payload)
			q := "active-question"
			if oversized {
				q += strings.Repeat("w", 900000)
			}
			s.appendParts(userInput(q))
			before, reject := s.snapshot(), overflowTurn(s.settings.Protocol)
			models := s.newModelStub(256000, reject, assistantStopTurn("ok", llm.MessagePhaseFinal, "recovered", llm.Usage{}))
			idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil)
			assertOverflowSettled(t, s, models, before, idx, err)
			if (oversized && (len(models.streamReqs) != 1 || !errors.Is(err, reject.err))) ||
				(!oversized && (err != nil || len(models.streamReqs) != 2 || strings.Count(encoded(t, models.streamReqs[1].Input), q) != 1)) {
				t.Fatalf("opaque overflow mismatch: oversized=%t reqs=%d err=%v", oversized, len(models.streamReqs), err)
			}
		})
	}
}

func TestDeviceCursorOnRevert(t *testing.T) {
	for _, disp := range []*int64{nil, new(int64(0)), new(int64(1)), new(int64(7))} {
		s := seedProviderPGSession(t, llm.ACPConfig{}, "", "device question")
		before, models := s.snapshot(), s.newModelStub(256000)
		if idx, err := s.openProvider(models, nil).RequestLLM(t.Context(), nil); idx != 0 || !hasErrCode(err, llm.CodeTransportUnsupported) || len(models.boundModels) != 0 {
			t.Fatalf("device request reached HTTP: idx=%d err=%v", idx, err)
		}
		target := s.appendParts(domain.ContinuationACPPayload{ProviderID: s.settings.ProviderID, ExternalSessionID: "device-session", Cwd: s.settings.Cwd, LastDispatchedCommitIndex: disp})
		s.appendParts(domain.ProgressNotePayload{Message: "removed"})
		if err := s.pool.WithinTenantTx(t.Context(), s.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
			_, e := s.store.RevertTo(ctx, tx, store.RevertToParams{TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, TargetCommitIndex: target})
			return e
		}); err != nil {
			t.Fatal(err)
		}
		inv, ok := s.snapshot().Continuation.Payload.(domain.ContinuationInvalidPayload)
		boundOK := (inv.HistoryUpperBound == nil) == (disp == nil)
		if disp != nil && inv.HistoryUpperBound != nil {
			boundOK = *inv.HistoryUpperBound == min(*disp, target)
		}
		if !ok || inv.Reason != "revert" || !boundOK || s.snapshot().Settings.CommitIndex != before.Settings.CommitIndex {
			t.Fatalf("wrong cursor after revert: disp=%v target=%d got=%+v", disp, target, inv)
		}
	}
}

func TestLegacyAskSwitch(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(fmt.Sprintf("history=%t", prior), func(t *testing.T) {
			ask := domain.SubagentAskPayload{SubagentID: public.NewSessionID(), AskID: 42, ExpectedEpoch: 17, Questions: jsontext.Value(`[{"text":"which-branch"}]`)}
			var opening domain.CommitPayload = ask
			if prior {
				opening = userInput("closed-question")
			}
			s := seedProviderHistory(t, llm.ACPConfig{}, "", opening)
			through, legacy := s.lastIdx, domain.CompactionHandoffPayload{}
			if prior {
				s.appendParts(domain.CompletedSuccessPayload{})
				through = s.appendParts(ask)
				closed, err := domain.EncodeInputItem(llm.MessageItem{Role: llm.RoleUser, Text: "closed-question"})
				if err != nil {
					t.Fatal(err)
				}
				legacy.RetainedItems = []jsontext.Value{closed}
			}
			legacy.ThroughCommitIndex = through
			s.appendParts(legacy, domain.ResumePayload{Reason: domain.ResumeReasonRecovery})
			s.appendParts(domain.ContinuationACPPayload{ProviderID: s.settings.ProviderID, ExternalSessionID: "device-cursor", Cwd: s.settings.Cwd}, domain.ProgressNotePayload{Message: "after-ask"})
			before := s.snapshot()
			models, changes := s.responsesTarget(llm.CompactionStrategyDisabled)
			idx, err := s.openProvider(models, nil).Configure(t.Context(), changes, new(true))
			if !prior {
				requirePrecondition(t, err, public.CodeInvalidPayload)
				if idx != 0 || len(models.streamReqs) != 0 {
					t.Fatalf("unexpected switch: idx=%d calls=%d", idx, len(models.streamReqs))
				}
				assertUnchanged(t, before, s.snapshot())
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rows := s.exact(idx, domain.CommitTypeSnapshotLlmSettings, domain.CommitTypeContinuation, domain.CommitTypeCompactionPoint, domain.CommitTypeResume)
			point, ok := rows[2].Payload.(domain.CompactionHandoffPayload)
			if !ok || point.Prefix == nil || strings.Contains(encoded(t, point), "which-branch") {
				t.Fatalf("single-window switch scanned prior to checkpoint: %+v", point)
			}
			requireHistory(t, point, "closed-question")
			if raw := s.firstHTTP(models, true, itemMark{string(llm.RoleUser), "closed-question"}, itemMark{string(llm.RoleUser), "after-ask"}); strings.Contains(raw, "which-branch") {
				t.Fatalf("unexpected ask recovered: %s", raw)
			}
		})
	}
}

func TestConfigureHTTPSwitchFirstRequest(t *testing.T) {
	for _, tc := range []struct{ overflow, fail, resume bool }{{false, false, true}, {true, false, true}, {true, true, false}, {true, true, true}} {
		t.Run(fmt.Sprintf("%t/%t/%t", tc.overflow, tc.fail, tc.resume), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "retired-model", "prior-question")
			models, changes := s.responsesTarget(llm.CompactionStrategyDisabled)
			answer := "short-answer"
			if tc.overflow {
				answer = strings.Repeat("expendable detail ", 75000)
			}
			s.appendParts(domain.AssistantFinalPayload{Parts: userInput(answer).Parts}, domain.CompletedSuccessPayload{})
			s.appendParts(userInput("pending-question"))
			if tc.fail {
				s.appendParts(domain.CompletedFailurePayload{Kind: domain.FailureKindFailed})
			}
			idx, err := s.openProvider(models, nil).Configure(t.Context(), changes, new(tc.resume))
			if err != nil {
				t.Fatal(err)
			}
			kinds := []domain.CommitType{domain.CommitTypeSnapshotLlmSettings}
			if tc.overflow {
				kinds = append(kinds, domain.CommitTypeCompactionPoint)
			}
			if tc.resume {
				kinds = append(kinds, domain.CommitTypeResume)
			}
			rows := s.exact(idx, kinds...)
			if tc.overflow {
				p, ok := rows[1].Payload.(domain.CompactionHandoffPayload)
				if !ok || !slices.Equal(p.ReplayBoundary.Questions, []int{0}) || p.ReplayBoundary.Failed == tc.resume {
					t.Fatalf("wrong boundary: %+v", p.ReplayBoundary)
				}
				requireHistory(t, p, "prior-question")
			}
			if !tc.resume {
				if _, st := s.readHead(); st.Stage != domain.StateStageCompletedFailure {
					t.Fatalf("lost parked failure: %+v", st)
				}
				s.readGroup(s.openProvider(models, nil).Resume(t.Context(), domain.ResumeReasonUserRequest))
			}
			raw := s.firstHTTP(models, tc.overflow, itemMark{string(llm.RoleUser), "pending-question"})
			if strings.Count(raw, "prior-question") != 1 || strings.Contains(raw, "expendable detail") || (!tc.overflow && !strings.Contains(raw, answer)) {
				t.Fatal("incorrect historical prefix after switch")
			}
		})
	}

	t.Run("gemini continuation", func(t *testing.T) {
		s := seedProviderPGSession(t, llm.GeminiInteractionsConfig{}, "gemini-2.5-flash", "earlier-question")
		first := assistantStopTurn("done", llm.MessagePhaseFinal, "earlier-answer", llm.Usage{})
		first.res.ContinuationID = "existing-interaction"
		s.readGroup(s.openProvider(s.newModelStub(256000, first), nil).RequestLLM(t.Context(), nil))
		s.appendParts(userInput("next-question"))
		models := s.newModelStub(256000)
		idx, err := s.openProvider(models, nil).Configure(t.Context(), domain.SettingsChanges{Model: &s.settings.Model}, new(true))
		if err != nil {
			t.Fatal(err)
		}
		s.exact(idx, domain.CommitTypeSnapshotLlmSettings, domain.CommitTypeResume)
		bodies := make(chan string, 1)
		defer s.wireHTTP(models, "", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Previous string         `json:"previous_interaction_id"`
				Input    jsontext.Value `json:"input"`
			}
			if e := json.UnmarshalRead(r.Body, &body); e != nil || body.Previous != "existing-interaction" {
				t.Errorf("wrong continuation %q: %v", body.Previous, e)
			}
			select {
			case bodies <- string(body.Input):
			default:
				t.Error("duplicate Gemini request")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"next-interaction\"}}\n\nevent: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"model_output\",\"content\":[{\"type\":\"text\",\"text\":\"next-answer\"}]}}\n\nevent: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\nevent: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"next-interaction\",\"status\":\"completed\"}}\n\n")
		})()
		_, g := s.readGroup(s.openProvider(models, nil).RequestLLM(t.Context(), nil))
		var items []jsontext.Value
		cur, ok := g[domain.CommitTypeContinuation].(domain.ContinuationGeminiPayload)
		if body := <-bodies; !ok || cur.InteractionID != "next-interaction" || len(models.streamReqs) != 1 || json.Unmarshal([]byte(body), &items) != nil || len(items) != 1 || strings.Count(body, "next-question") != 1 || strings.Contains(body, "earlier-") {
			t.Fatalf("bad Gemini continuation: %v %s", cur, body)
		}
	})
}

func TestConfigureACPSwitchAndConcurrency(t *testing.T) {
	acpSwitch := func(t *testing.T, s *providerPGSession, mode llm.CompactionStrategyMode, drifts int, compacted bool, inject func(int), want []itemMark, forbid []string) {
		t.Helper()
		beforeHead := s.snapshot().Session.HeadCommitIndex
		models, changes := s.responsesTarget(mode)
		gate := &beforeAppend{TenantTransactor: s.pool, inject: inject}
		w := *s
		w.pool, w.cache = gate, true
		idx, err := w.openProvider(models, nil).Configure(t.Context(), changes, new(true))
		if err != nil || gate.attempts != drifts+1 || idx != beforeHead+int64(gate.attempts) {
			t.Fatalf("configure idx=%d head=%d attempts=%d err=%v", idx, beforeHead, gate.attempts, err)
		}
		s.exact(idx, domain.CommitTypeSnapshotLlmSettings, domain.CommitTypeResume)
		if !compacted {
			s.appendParts(domain.ProgressNotePayload{Message: "http-marker"})
		}
		raw := s.firstHTTP(models, compacted, want...)
		for _, f := range forbid {
			if strings.Contains(raw, f) {
				t.Fatalf("unexpected marker %q in %s", f, raw)
			}
		}
	}

	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprintf("after-http/drift=%t", drift), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "original", "pending-question")
			item, err := domain.EncodeInputItem(llm.MessageItem{Role: llm.RoleUser, Text: "pending-question"})
			if err != nil {
				t.Fatal(err)
			}
			s.appendParts(domain.CompactionHandoffPayload{ThroughCommitIndex: s.lastIdx, Prefix: &domain.TrimCompactionPrefix{Items: []domain.TrimHistoryItem{}}, RetainedItems: []jsontext.Value{item}, PendingItems: 1, ReplayBoundary: &domain.ReplayBoundary{Questions: []int{0}}})
			s.appendParts(domain.ProgressNotePayload{Message: "http-only:" + strings.Repeat("x", 1200000)})
			s.appendParts(domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolACP, Cwd: s.settings.Cwd})
			s.appendParts(domain.ProgressNotePayload{Message: "device-note"})
			want, drifts := []itemMark{{string(llm.RoleUser), "pending-question"}, {string(llm.RoleUser), "device-note"}}, 0
			if drift {
				want, drifts = append(want, itemMark{string(llm.RoleUser), "late-device-progress"}), 1
			}
			acpSwitch(t, s, llm.CompactionStrategyDisabled, drifts, true, func(n int) {
				if drift && n == 1 {
					s.appendParts(domain.ProgressNotePayload{Message: "late-device-progress"})
				}
			}, want, []string{"http-only:"})
		})
	}

	for _, mode := range []llm.CompactionStrategyMode{llm.CompactionStrategyAuto, llm.CompactionStrategyDisabled} {
		for _, drifts := range []int{0, 1, 2} {
			t.Run(fmt.Sprintf("progress/%s/%d", mode, drifts), func(t *testing.T) {
				s := seedProviderPGSession(t, llm.ACPConfig{}, "", "opening-question")
				note, want := domain.ProgressNotePayload{Message: "device-note"}, []itemMark{{string(llm.RoleUser), "opening-question"}, {string(llm.RoleUser), "device-note"}}
				if drifts == 0 {
					s.appendParts(note)
				}
				if drifts == 2 {
					want = append(want, itemMark{string(llm.RoleDeveloper), "child-marker"})
				}
				acpSwitch(t, s, mode, drifts, false, func(n int) {
					if n == 1 && drifts >= 1 {
						s.appendParts(note)
					} else if n == 2 && drifts == 2 {
						s.appendParts(domain.SubagentCreatedPayload{SubagentID: public.NewSessionID(), ChildName: "child-marker"}, domain.ProgressNotePayload{Message: "system-marker", SystemNotice: domain.NoticeSystem})
					}
				}, want, []string{"system-marker", "http-marker"})
			})
		}
	}

	for _, steer := range []bool{false, true} {
		t.Run(fmt.Sprintf("reject/steer=%t", steer), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ACPConfig{}, "", "opening-question")
			before, injected := s.snapshot(), int64(0)
			models, changes := s.responsesTarget(llm.CompactionStrategyAuto)
			w := *s
			w.pool = &beforeAppend{TenantTransactor: s.pool, inject: func(n int) {
				if n != 1 {
					t.Fatal("retried despite conflicting work")
				}
				if steer {
					injected = s.appendParts(userInput("new-question"))
				} else {
					injected = s.appendParts(domain.ProgressNotePayload{Message: strings.Repeat("x", 1200000)})
				}
			}}
			idx, err := w.openProvider(models, nil).Configure(t.Context(), changes, new(true))
			if steer && !hasErrCode(err, public.CodeClockConflict) {
				t.Fatalf("expected conflict, got %v", err)
			} else if !steer {
				requirePrecondition(t, err, llm.CodeContextWindowExceeded)
			}
			after := s.snapshot()
			if idx != 0 || len(models.streamReqs) != 0 || after.Session.HeadCommitIndex != injected ||
				!reflect.DeepEqual(before.Settings, after.Settings) || !reflect.DeepEqual(before.Continuation, after.Continuation) || !reflect.DeepEqual(before.Compaction, after.Compaction) {
				t.Fatalf("partial switch: idx=%d head=%d want=%d", idx, after.Session.HeadCommitIndex, injected)
			}
		})
	}
}

func TestManualWindowConcurrentDrift(t *testing.T) {
	for mode := range 4 {
		t.Run(strconv.Itoa(mode), func(t *testing.T) {
			s := seedProviderPGSession(t, llm.ResponsesConfig{}, "local", "completed-question")
			pred := s.appendParts(domain.CompletedSuccessPayload{})
			head := s.appendParts(userInput("live-question"))
			models := s.newModelStub(256000)
			gate := &beforeAppend{TenantTransactor: s.pool, inject: func(n int) {
				if mode != 0 && n != 1 {
					t.Fatal("unexpected retry")
				}
				switch mode {
				case 0:
					if n <= 2 {
						head = s.appendParts(domain.ProgressNotePayload{Message: fmt.Sprintf("late-note-%d", n)}, domain.DiagnosticLogPayload{Code: "trace", Message: "ignored"})
					}
				case 1:
					head = s.appendParts(domain.ProgressNotePayload{Message: "not-active", SystemNotice: domain.NoticeSystem}, domain.DiagnosticLogPayload{Code: "trace", Message: "ignored"})
				default:
					if err := s.pool.WithinTenantTx(t.Context(), s.tenantID, nil, func(ctx context.Context, tx db.Tx) error {
						if mode == 2 {
							_, e := s.store.BeginTurn(ctx, tx, store.BeginTurnParams{TenantID: s.tenantID, SessionID: s.sessionID})
							return e
						}
						_, e := s.store.RevertTo(ctx, tx, store.RevertToParams{TenantID: s.tenantID, SessionID: s.sessionID, Fence: s.fence, TargetCommitIndex: 1})
						return e
					}); err != nil {
						t.Fatal(err)
					}
				}
			}}
			w := *s
			w.pool = gate
			idx, err := w.openProvider(models, nil).Compact(t.Context(), new(true))
			if len(models.streamReqs) != 0 || len(models.boundModels) != 1 {
				t.Fatal("concurrent changes must not dispatch or rebind")
			}
			if mode >= 2 {
				if !hasErrCode(err, public.CodeClockConflict) || idx != 0 || s.snapshot().Compaction.CommitIndex != 0 {
					t.Fatalf("stale writer: idx=%d err=%v", idx, err)
				}
				return
			}
			p := s.localPoint(idx, true, "")
			requireHistory(t, p, "completed-question")
			if err != nil || idx != head+1 || !slices.Equal(p.ReplayBoundary.Questions, []int{0}) || p.ThroughCommitIndex != pred || p.ThroughPartIndex != 0 {
				t.Fatalf("compact idx=%d head=%d pred=%d err=%v point=%+v", idx, head, pred, err, p)
			}
			if (mode == 0 && (gate.attempts != 3 || len(p.RetainedItems) != 3 || !slices.Equal(p.ProgressOffsets, []int{1, 2}) || !strings.Contains(string(p.RetainedItems[1]), "late-note-1") || !strings.Contains(string(p.RetainedItems[2]), "late-note-2"))) ||
				(mode == 1 && (gate.attempts != 1 || len(p.RetainedItems) != 1 || strings.Contains(encoded(t, p), "not-active"))) {
				t.Fatalf("concurrent progress mismatch: mode=%d attempts=%d %+v", mode, gate.attempts, p)
			}
		})
	}
}

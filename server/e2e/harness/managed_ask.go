//go:build linux || darwin

package harness

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"golang.org/x/sys/unix"

	agent "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	llm "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	managedAskModelID = "local-model"
)

type managedAskModel struct {
	t                      *testing.T
	script, question, note string
	calls                  atomic.Int32
	gate, ready            *os.File
}

// CheckManagedAsk exercises questions and schedules in the same terminal on
// combined and split hosts. The command and user prompt contain no private text.
func CheckManagedAsk(t *testing.T, admin, member Browser, connector *httptest.Server, tenant, target, project string) {
	t.Helper()
	run, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	model := &managedAskModel{
		t: t, question: uuid.NewV7().String(), note: uuid.NewV7().String(),
		gate: managedAskPipe(t, root, "gate"), ready: managedAskPipe(t, root, "ready"),
	}
	provider := model.prepare(run, admin, tenant, root)
	ctx := BrowserTenantContext(run, member, tenant)
	rpc := rpckit.NewClient(member.Client, member.Origin.String())
	chat := agentsessionv1connect.NewAgentChatServiceClient(rpc)
	conv, opening := uuid.NewV7().String(), uuid.NewV7().String()
	accepted, err := chat.SubmitControl(ctx, &agent.SubmitControlRequest{
		ConversationId: conv, MessageId: opening,
		Action: &agent.SubmitControlRequest_Input{Input: &agent.ChatInput{
			ProviderId: provider, Model: managedAskModelID, Text: "Ask for the project input.",
			WorkspaceId: &target, WorkingDirectory: new("project"),
		}},
	})
	if Must(t, accepted, err).GetMessageId() != opening {
		t.Fatal("wrong opening receipt")
	}
	browser := NewBrowser(t, connector)
	browser.Client.Jar, browser.Client.Timeout = member.Cookies, 0
	streams := agentsessionv1connect.NewAgentStreamServiceClient(rpckit.NewClient(browser.Client, connector.URL))
	states, err := streams.Observe(BrowserTenantContext(run, browser, tenant), &agent.ObserveRequest{ConversationId: conv})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = states.Close() }()
	query := &agent.GetConversationRequest{ConversationId: conv}
	answerID := model.answerWhileParked(ctx, chat, states, query, opening, root)
	model.checkCompletion(ctx, chat, states, query, answerID)
	schedules := agentsessionv1connect.NewAgentScheduleServiceClient(rpc)
	schedID, desc, msg := model.checkSchedules(ctx, schedules, chat, query, root)
	model.checkTerminalStructured(run, admin, connector, tenant, target, schedID, desc, msg)
}

func (model *managedAskModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(reason string) {
		model.t.Error(reason)
		http.Error(w, reason, http.StatusBadRequest)
	}
	data, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		fail("unexpected model request")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	switch model.calls.Add(1) {
	case 1:
		if !bytes.Contains(data, []byte(`"spawn_script"`)) || bytes.Contains(data, []byte(model.question)) || bytes.Contains(data, []byte(model.note)) {
			fail("missing start tool or unexpected private input")
			return
		}
		args := fmt.Sprintf(`{"script":%q,"name":"ask","tty":true,"yield_time_ms":30000,"notify_on_exit":false}`, model.script)
		_, _ = fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"ask_start","type":"function","function":{"name":"spawn_script","arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", args)
	case 2:
		if !model.checkAnswer(data) {
			fail("expected the interrupted start and one original answer in user input")
			return
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	default:
		fail("unexpected extra inference")
	}
}

func (model *managedAskModel) prepare(ctx context.Context, admin Browser, tenant string, root *os.Root) string {
	t := model.t
	form := fmt.Sprintf(`{"questions":[{"id":"q1","question":%q,"isSecret":true}]}`, model.question)
	if err := root.WriteFile("form", []byte(form), 0o600); err != nil {
		t.Fatal(err)
	}
	noLogin := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("managed tool attempted to use a customer login")
		w.WriteHeader(http.StatusForbidden)
	}))
	noLogin.Start()
	model.script = fmt.Sprintf(`set -eu
exec 3<gate
read -r go <&3
fail() {
  printf '%%s%%03d' "$1" "$2" >ready || :
  exit "$2"
}
stty -echo -opost || fail y "$?"
test -S "${MEMOHD_TOOL_SOCKET:-}" || fail s "$?"
test -n "${MEMOHD_EXECUTION_ID:-}" || fail i "$?"
test "${MEMOH_NO_PROFILE:-}" = 1 || fail e "$?"
test -z "${MEMOHD_TOKEN+x}${MEMOH_TOKEN+x}" || fail e "$?"
test "$(command -v memoh)" = "${MEMOHD_TOOL_SOCKET%%/*}/memoh" || fail m "$?"
form=$(cat form) || fail f "$?"
export MEMOH_SERVER=%s MEMOH_TOKEN=environment-canary
memoh tool list --json || fail d "$?"
memoh ask create --message-id %s --json "$form" >receipt || fail c "$?"
cat receipt || fail p "$?"
memoh ask get 1 || fail g "$?"
memoh ask list || fail l "$?"
printf r000 >ready
read -r answered <&3
memoh ask get 1 || fail g "$?"
memoh ask list || fail l "$?"
memoh ask list --after 1 || fail l "$?"`, noLogin.URL, uuid.NewV7().String()) + managedScheduleScript()
	upstream := httptest.NewTestServer(t, model)
	upstream.Start()
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(rpckit.NewClient(admin.Client, admin.Origin.String()))
	created, err := providers.CreateProvider(BrowserTenantContext(ctx, admin, tenant), &llm.CreateProviderRequest{
		DisplayName: "Local ask model", Enabled: new(true), AuthMode: llm.AuthMode_AUTH_MODE_NONE,
		Models: []*llm.ModelSpec{{Id: managedAskModelID, ContextWindow: new(int64(256000)), SupportsTools: new(true)}},
		ProtocolConfig: &llm.CreateProviderRequest_ChatCompletions{ChatCompletions: &llm.ChatCompletionsProviderConfig{
			BaseUrl: upstream.URL + "/v1", DefaultModel: managedAskModelID,
		}},
	})
	return Must(t, created, err).GetProvider().GetId()
}

func managedScheduleScript() string {
	return fmt.Sprintf(`
description=$(cat schedule-description) || fail f "$?"
message=$(cat schedule-message) || fail f "$?"
memoh schedule create --message-id %s --description "$description" --message "$message" --delay-seconds 3600 || fail C "$?"
memoh schedule list || fail L "$?"
printf r000 >ready
read -r id <&3
memoh schedule update "$id" --message-id %s --enabled false || fail U "$?"
memoh schedule list || fail L "$?"
printf r000 >ready
read -r remove <&3
memoh schedule delete "$id" --message-id %s || fail D "$?"
memoh schedule list || fail L "$?"
printf r000 >ready
read -r done <&3`, uuid.NewV7().String(), uuid.NewV7().String(), uuid.NewV7().String())
}

func (model *managedAskModel) parkedAfter(states agentsessionv1connect.AgentStreamServiceObserveClientStream, opening string, head int64) *agent.ConversationState {
	for {
		frame, receiveErr := states.Receive()
		if receiveErr != nil || !frame.GetState().GetTurnOpen() {
			model.t.Fatalf("turn did not park with the running command: %v", receiveErr)
		}
		state := frame.GetState()
		if state.GetHeadCommitIndex() > head && state.GetStage() == "await_pending" && state.GetPhase() == "queued" {
			if state.GetActiveMessageId() != opening || len(state.GetPendingTools()) != 1 || model.calls.Load() != 1 {
				model.t.Fatal("unexpected owner, pending tool or inference while parked")
			}
			return state
		}
	}
}

func (model *managedAskModel) answerWhileParked(
	ctx context.Context, chat agentsessionv1connect.AgentChatServiceClient, states agentsessionv1connect.AgentStreamServiceObserveClientStream,
	query *agent.GetConversationRequest, opening string, root *os.Root,
) string {
	t := model.t
	parked := model.parkedAfter(states, opening, 0)
	if _, err := model.gate.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	model.waitReady(ctx, chat, query)
	raw, err := root.ReadFile("receipt")
	var created struct {
		AskID       string `json:"ask_id"`
		Status      string `json:"status"`
		RevertClock int64  `json:"revert_clock"`
	}
	if err != nil || json.Unmarshal(raw, &created) != nil || created.AskID != "1" || created.Status != "pending" || created.RevertClock != 0 {
		t.Fatalf("expected pending creation receipt before answering: %s, %v", raw, err)
	}
	page, err := chat.GetConversation(ctx, query)
	pending := Must(t, page, err).GetPendingAsks()
	if len(pending) != 1 || pending[0].GetAskId() != 1 || len(pending[0].GetQuestions()) != 1 ||
		pending[0].GetQuestions()[0].GetQuestion() != model.question || !pending[0].GetQuestions()[0].GetIsSecret() {
		t.Fatal("the returned form was not saved in the original conversation")
	}
	saved := model.parkedAfter(states, opening, parked.GetHeadCommitIndex())
	answerID := uuid.NewV7().String()
	reply, err := chat.SubmitControl(ctx, &agent.SubmitControlRequest{
		ConversationId: query.GetConversationId(), MessageId: answerID, ExpectedTurnClock: saved.GetTurnClock(),
		Action: &agent.SubmitControlRequest_SubmitAskResponse{SubmitAskResponse: &agent.SubmitAskResponse{
			AskId: 1, ExpectedRevertClock: new(saved.GetRevertClock()),
			Answers: map[string]*agent.QuestionAnswer{"q1": {UserNote: &model.note}},
		}},
	})
	if Must(t, reply, err).GetMessageId() != answerID {
		t.Fatal("wrong answer receipt")
	}
	// New user input settles the wait, not the process. Keep the terminal
	// blocked until the model and committed history both confirm the answer.
	return answerID
}

// The private FIFO carries only a stage selector and the original exit code.
// Never copy arbitrary subprocess output or RPC errors to the test log.
func (model *managedAskModel) waitReady(ctx context.Context, chat agentsessionv1connect.AgentChatServiceClient, query *agent.GetConversationRequest) {
	model.t.Helper()
	stop := context.AfterFunc(ctx, func() { _, _ = model.ready.WriteString("t000") })
	defer stop()
	var signal [4]byte
	_, err := io.ReadFull(model.ready, signal[:])
	if err == nil && string(signal[:]) == "r000" {
		return
	}
	stages := map[byte]string{
		'y': "terminal", 'i': "execution",
		's': "socket", 'e': "login-isolation", 'm': "entry-point", 'f': "read-form",
		'd': "catalog", 'c': "create", 'p': "read-receipt", 'g': "get", 'l': "list", 't': "timeout",
		'C': "schedule-create", 'L': "schedule-list", 'U': "schedule-update", 'D': "schedule-delete",
	}
	stage := stages[signal[0]]
	code, parseErr := strconv.ParseUint(string(signal[1:]), 10, 8)
	if err != nil || parseErr != nil || stage == "" {
		stage = "invalid-signal"
	}
	exit := "unknown"
	if stage != "invalid-signal" && stage != "timeout" {
		exit = strconv.FormatUint(code, 10)
	}
	pending := "unknown"
	if page, readErr := chat.GetConversation(ctx, query); readErr == nil {
		pending = strconv.FormatBool(len(page.GetPendingAsks()) != 0)
	}
	model.t.Fatalf("managed CLI failed: stage=%s exit=%s pending=%s", stage, exit, pending)
}

func (model *managedAskModel) checkCompletion(
	ctx context.Context, chat agentsessionv1connect.AgentChatServiceClient, states agentsessionv1connect.AgentStreamServiceObserveClientStream,
	query *agent.GetConversationRequest, answerID string,
) {
	t := model.t
	for {
		frame, receiveErr := states.Receive()
		if receiveErr != nil {
			t.Fatal(receiveErr)
		}
		if state := frame.GetState(); !state.GetTurnOpen() {
			if state.GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS || len(state.GetPendingTools()) != 0 || model.calls.Load() != 2 {
				t.Fatal("the answered command did not complete with one follow-up inference")
			}
			break
		}
	}
	after, err := chat.GetConversation(ctx, query)
	if len(Must(t, after, err).GetPendingAsks()) != 0 || strings.Contains(after.String(), model.note) {
		t.Fatal("answered form still pending or the secret escaped into customer history")
	}
	var count int
	for _, item := range after.GetItems() {
		if a := item.GetAnsweredAsk(); a != nil {
			count++
			if a.GetMessageId() != answerID || a.GetForm().GetAskId() != 1 {
				t.Fatal("history changed the answer identity")
			}
		}
	}
	if count != 1 {
		t.Fatalf("recorded %d answers, want one", count)
	}
}

// Release one mutation at a time. The browser supplies the saved ID and
// trigger instant independently of the CLI output being checked.
func (model *managedAskModel) checkSchedules(
	ctx context.Context, schedules agentsessionv1connect.AgentScheduleServiceClient, chat agentsessionv1connect.AgentChatServiceClient,
	query *agent.GetConversationRequest, root *os.Root,
) (string, string, string) {
	t := model.t
	description, message := uuid.NewV7().String(), uuid.NewV7().String()
	if err := root.WriteFile("schedule-description", []byte(description), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("schedule-message", []byte(message), 0o600); err != nil {
		t.Fatal(err)
	}
	advance := func(input string, count int) *agent.ConversationSchedule {
		t.Helper()
		if _, err := model.gate.WriteString(input + "\n"); err != nil {
			t.Fatal(err)
		}
		model.waitReady(ctx, chat, query)
		page, err := schedules.ListSchedules(ctx, &agent.ListSchedulesRequest{})
		if len(Must(t, page, err).GetItems()) != count || page.GetNextPageToken() != "" {
			t.Fatalf("expected %d schedules in the owner's directory", count)
		}
		if count == 0 {
			return nil
		}
		item := page.GetItems()[0]
		if item.GetConversationId() != query.GetConversationId() || item.GetDescription() != description || item.GetMessage() != message {
			t.Fatal("schedule content or target changed")
		}
		return item
	}
	created := advance("answered", 1)
	id := checkedScheduleID(t, created)
	paused := advance(id, 1)
	if paused.GetScheduleId() != id || paused.GetNextTriggerAt() != nil || paused.GetTrigger().GetAt() != created.GetTrigger().GetAt() {
		t.Fatal("pause did not retain the original schedule and rule")
	}
	advance("delete", 0)
	return id, description, message
}

func checkedScheduleID(t *testing.T, item *agent.ConversationSchedule) string {
	t.Helper()
	id, err := uuid.Parse(item.GetScheduleId())
	if err != nil || id == uuid.Nil() || id.String() != item.GetScheduleId() {
		t.Fatal("expected a canonical schedule ID")
	}
	due := item.GetNextTriggerAt().AsTime()
	if due.Sub(item.GetCreatedAt().AsTime()) != time.Hour || item.GetTrigger().GetAt() == "" {
		t.Fatal("expected a one-hour delay from registration")
	}
	return id.String()
}

// A different tenant member can read the shared terminal, which continues
// independently after the answer interrupted the model's wait.
func (model *managedAskModel) checkTerminalStructured(ctx context.Context, admin Browser, connector *httptest.Server, tenant, target, schedID, desc, msg string) {
	t := model.t
	history := workspacev1connect.NewExecutionServiceClient(rpckit.NewClient(admin.Client, admin.Origin.String()))
	executionID := func(phase ws.ExecutionPhase) string {
		t.Helper()
		page, err := history.ListExecutions(BrowserTenantContext(ctx, admin, tenant), &ws.ListExecutionsRequest{WorkspaceId: target})
		if len(Must(t, page, err).GetItems()) != 1 || page.GetNextPageToken() != "" ||
			page.GetItems()[0].GetPhase() != phase || page.GetItems()[0].GetExecutionId() == "" {
			t.Fatalf("expected a single %s execution on the selected workspace", phase)
		}
		return page.GetItems()[0].GetExecutionId()
	}
	id := executionID(ws.ExecutionPhase_EXECUTION_PHASE_RUNNING)
	if _, err := model.gate.WriteString("done\n"); err != nil {
		t.Fatal(err)
	}
	viewer := NewBrowser(t, connector)
	viewer.Client.Jar = admin.Cookies
	processes := workspacev1connect.NewProcessControlServiceClient(rpckit.NewClient(viewer.Client, connector.URL))
	raw := readManagedAskOutput(BrowserTenantContext(ctx, viewer, tenant), t, processes, target, id)
	model.verifyManagedAskLines(raw, schedID, desc, msg)
	if executionID(ws.ExecutionPhase_EXECUTION_PHASE_FINISHED) != id || model.calls.Load() != 2 {
		t.Fatal("terminal completion changed execution identity or triggered another inference")
	}
}

func (model *managedAskModel) verifyManagedAskLines(raw, schedID, desc, msg string) {
	t := model.t
	t.Helper()
	if strings.Contains(raw, model.note) {
		t.Fatal("secret ask answer escaped into managed CLI terminal output")
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != 13 || lines[0] != `["acp","agent","ask","event","help","list","mcp","provider","schedule","session"]` {
		t.Fatalf("unexpected managed ask/schedule line count (%d) or catalog: %q", len(lines), raw)
	}
	if !strings.Contains(lines[4], `"status":"answered"`) || !strings.Contains(lines[4], model.question) {
		t.Fatalf("answered ask get missing question/status: %s", lines[4])
	}
	if !strings.Contains(lines[7], schedID) || !strings.Contains(lines[7], desc) || !strings.Contains(lines[7], msg) {
		t.Fatalf("schedule create/list missing definition fields: %s", lines[7])
	}
	if !strings.Contains(lines[11], `"deleted":true`) || lines[12] != `{"items":[]}` {
		t.Fatalf("schedule delete/list mismatch: %s / %s", lines[11], lines[12])
	}
}

func readManagedAskOutput(ctx context.Context, t *testing.T, processes workspacev1connect.ProcessControlServiceClient, target, executionID string) string {
	t.Helper()
	outcome := waitManagedAskExit(ctx, t, processes, target, executionID)
	if outcome.GetKind() != ws.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED || outcome.ExitCode == nil || outcome.GetExitCode() != 0 ||
		outcome.GetOutputMayBeIncomplete() {
		t.Fatal("expected a successful terminal with complete output")
	}
	out, err := processes.ReadOutput(ctx, &ws.ReadOutputRequest{
		WorkspaceId: target, ExecutionId: executionID, MaxBytes: 8192,
	})
	if !Must(t, out, err).GetEof() || out.GetByteOffset() != 0 || out.GetNextByteOffset() != outcome.GetStdoutOffset() {
		t.Fatal("unexpected shared terminal output offset")
	}
	return string(out.GetData())
}

func checkManagedAskOutput(ctx context.Context, t *testing.T, processes workspacev1connect.ProcessControlServiceClient, target, executionID, want string) {
	t.Helper()
	outcome := waitManagedAskExit(ctx, t, processes, target, executionID)
	if outcome.GetKind() != ws.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED || outcome.ExitCode == nil || outcome.GetExitCode() != 0 ||
		outcome.GetOutputMayBeIncomplete() || outcome.GetStdoutOffset() != int64(len(want)) {
		t.Fatal("expected a successful terminal with complete output")
	}
	out, err := processes.ReadOutput(ctx, &ws.ReadOutputRequest{
		WorkspaceId: target, ExecutionId: executionID, MaxBytes: 4096,
	})
	if string(Must(t, out, err).GetData()) != want || out.GetByteOffset() != 0 ||
		!out.GetEof() || out.GetNextByteOffset() != outcome.GetStdoutOffset() {
		t.Fatal("unexpected shared terminal output or offset")
	}
}

func waitManagedAskExit(ctx context.Context, t *testing.T, processes workspacev1connect.ProcessControlServiceClient, target, executionID string) *ws.ProcessOutcome {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := processes.GetProcess(ctx, &ws.GetProcessRequest{WorkspaceId: target, ExecutionId: executionID})
		process := Must(t, status, err).GetProcess()
		if process.GetExecutionId() != executionID || process.GetAccessRevokedAt() != nil {
			t.Fatal("lost access to the original terminal")
		}
		if outcome := process.GetOutcome(); outcome != nil {
			return outcome
		}
		select {
		case <-ctx.Done():
			t.Fatal("terminal did not exit after reading the answered status")
		case <-tick.C:
		}
	}
}

func managedAskPipe(t *testing.T, root *os.Root, name string) *os.File {
	t.Helper()
	if err := unix.Mkfifo(filepath.Join(root.Name(), name), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = root.Remove(name)
		_ = f.Close()
	})
	return f
}

func (model *managedAskModel) checkAnswer(data []byte) bool {
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
			CallID  string `json:"tool_call_id"`
		} `json:"messages"`
	}
	if json.Unmarshal(data, &req) != nil || bytes.Count(data, []byte(model.note)) != 1 || bytes.Count(data, []byte("AskUserAnswered")) != 1 {
		return false
	}
	var answered, interrupted bool
	for _, message := range req.Messages {
		switch message.Role {
		case "user":
			if strings.Contains(message.Content, model.note) && strings.Contains(message.Content, model.question) && strings.Contains(message.Content, "AskUserAnswered") {
				answered = true
			}
		case "tool":
			if interrupted || message.CallID != "ask_start" || !managedAskInterrupted(message.Content) {
				return false
			}
			interrupted = true
		}
	}
	return answered && interrupted
}

func managedAskInterrupted(content string) bool {
	var report struct {
		Status      string    `json:"status"`
		ExecutionID string    `json:"execution_id"`
		Reason      string    `json:"reason"`
		Timestamp   time.Time `json:"timestamp"`
		Events      []string  `json:"events"`
		Message     string    `json:"message"`
	}
	return json.Unmarshal([]byte(content), &report, json.RejectUnknownMembers(true)) == nil &&
		report.Status == "interrupted" && report.ExecutionID != "" && report.Reason == "user_input" && !report.Timestamp.IsZero() &&
		len(report.Events) == 0 && strings.HasPrefix(report.Message, "Wait interrupted by new user message.")
}

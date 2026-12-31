//go:build linux || darwin

package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	agent "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	iam "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	llm "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	cliPrivateModel    = "private-model-name"
	cliPrivateInput    = "private-input"
	cliSubmittedInput  = "private-submit"
	cliExecutionSource = "execution"
	cliUnknown         = "Command outcome unknown.\n"
)

// Wait until the model actually receives the probe before interrupting it.
// The command must not apply that interruption to the enclosing conversation.
const cliProbeScript = `n=$((n+1))
./memoh provider test --provider "$healthy" >interrupted 2>interrupted.err &
pid=$!
barrier i
kill -INT "$pid"
code=0
wait "$pid" || code=$?
printf '%d %d\n' "$n" "$code" >step
test "$code" -eq 69
barrier c
`

// Exchange a line so both ends are open before the reader exits. The
// command then has no reader and must receive SIGPIPE or report EPIPE.
const cliClosedPipeScript = `n=$((n+1))
printf '%d -1\n' "$n" >step
mkfifo closed
IFS= read -r ready <closed &
reader=$!
exec 4>closed
printf 'ready\n' >&4
wait "$reader"
code=0
./memoh provider list >&4 2>closed.err || code=$?
printf '%d %d\n' "$n" "$code" >step
exec 4>&-
test "$code" -eq 141 || test "$code" -eq 69
barrier p
`

const cliMemberScript = `run member 0 ./memoh --help
run denied 77 memoh provider test --provider "$healthy"
run still-readable 0 ./memoh provider get --provider "$provider"
run sessions 0 memoh session list
	run other-user 77 memoh agent status --agent "$foreign"
	run other-write 77 ./memoh agent commit --agent "$foreign" --message-id "$note" --message private-input
	run other-target 0 memoh agent read --agent "$spawned"
	run other-target-write 0 memoh agent commit --agent "$spawned" --message sibling-note
	run commit 0 ./memoh agent commit --message-id "$note" --message "$text"
barrier m
	run submit 0 ./memoh agent submit --agent "$spawned" --message-id "$submitted" --message private-submit
barrier s
	run submit-read 0 memoh agent read --agent "$spawned"
barrier r
run lost 69 memoh agent commit --agent "$current" --message-id "$lost" --message "$second"
barrier u
trap - EXIT
printf 'cli-finished\n'`

const cliAdminScript = `run names 0 memoh tool list
run json 0 ./memoh tool list --json
run help 0 memoh --help
run direct 0 ./memoh agent commit --help
run discovery 0 memoh tool help agent commit
run status 0 ./memoh agent status -a "$current" --check-message-id "$opening" --check-message-id "$note"
run usage 0 memoh agent usage
run read 0 memoh agent read --from 1
run count 0 memoh agent read --count
run index 0 ./memoh agent index
run config 0 memoh agent config get
run providers 0 ./memoh provider list --protocol chat_completions
run get 0 memoh provider get --provider "$provider"
run models 0 memoh provider models list --provider "$provider"
run success 0 memoh provider test --provider "$healthy"
run failed 1 ./memoh provider test --provider "$failing"
run spawn 0 memoh session spawn --agent "$spawned" --message-id "$first" --provider "$healthy" --model local --message private-input
barrier a
`

// AgentCLILink counts actual tool requests, including retries that an
// idempotent server could otherwise hide from a history-only assertion.
type AgentCLILink struct {
	// Server exposes the same handler to the daemon and the managed tool.
	Server   *httptest.Server
	requests atomic.Int32
	loseNext atomic.Bool
}

type agentCLIShell struct {
	*managedAskModel
	root                                                              *os.Root
	conv, opening, foreign, spawned, first, submitted, noteID, lostID string
	provider, healthy, failing                                        string
	executionID                                                       string
	private                                                           []string
	stub                                                              *AgentCLIStubLLM
}

// NewAgentCLILink serves the production connector on the machine's loopback route.
func NewAgentCLILink(t *testing.T, next http.Handler) *AgentCLILink {
	t.Helper()
	link := &AgentCLILink{}
	link.Server = httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == workspacev1connect.ToolServiceRunProcedure {
			link.requests.Add(1)
			if r.Header.Get(toolipc.AgentCapabilityHeader) != "1" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer wt_") ||
				r.Header.Get("Cookie") != "" {
				t.Error("tool request missing the execution credential or capability, or inherited cookies")
			}
			if link.loseNext.Swap(false) {
				// Drop only the reply, after the real handler has returned.
				next.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
		}
		next.ServeHTTP(w, r)
	}))
	link.Server.Start()
	return link
}

func newAgentCLIShell(t *testing.T, project, bins string) *agentCLIShell {
	t.Helper()
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	id := func() string { return uuid.NewV7().String() }
	sh := &agentCLIShell{
		managedAskModel: &managedAskModel{
			t: t, script: "exec /bin/sh checks", question: id(), note: id(),
			gate: managedAskPipe(t, root, "gate"), ready: managedAskPipe(t, root, "ready"),
		},
		root: root, conv: id(), opening: id(), foreign: id(), spawned: id(), first: id(), submitted: id(), noteID: id(), lostID: id(),
	}
	if err = os.Symlink(filepath.Join(bins, cliUnified), filepath.Join(project, cliUnified)); err != nil {
		t.Fatal(err)
	}
	return sh
}

func (sh *agentCLIShell) waitExecutionID(ctx context.Context, admin Browser, tenant, target string) string {
	sh.t.Helper()
	history := workspacev1connect.NewExecutionServiceClient(rpckit.NewClient(admin.Client, admin.Origin.String()))
	var id string
	Eventually(sh.t, "managed script execution starts", func() bool {
		page, err := history.ListExecutions(BrowserTenantContext(ctx, admin, tenant), &ws.ListExecutionsRequest{WorkspaceId: target})
		if err != nil || len(page.GetItems()) != 1 || page.GetNextPageToken() != "" {
			return false
		}
		id = page.GetItems()[0].GetExecutionId()
		return id != ""
	})
	return id
}

// CheckManagedAgentCLI runs the same model-initiated PTY on split and combined hosts.
func (link *AgentCLILink) CheckManagedAgentCLI(t *testing.T, admin, member Browser, user string, connector *httptest.Server, tenant, target, project, bins string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	sh := newAgentCLIShell(t, project, bins)
	setRole := func(role string) {
		t.Helper()
		_, roleErr := admin.UpdateTenantMemberRole(BrowserTenantContext(ctx, admin, tenant), &iam.UpdateTenantMemberRoleRequest{UserId: user, Role: role})
		if roleErr != nil {
			t.Fatalf("set execution owner's role: %v", roleErr)
		}
	}
	setRole(string(iampub.RoleAdmin))
	sh.prepareProviders(ctx, admin, tenant)
	sh.private = append(sh.private, user, tenant, target)
	sh.writeScript()
	other := sh.open(ctx, admin, tenant, sh.foreign, uuid.NewV7().String(), sh.healthy, "")
	sh.waitForConversation(ctx, admin, tenant, sh.foreign, other, func(item *agent.ChatItem) bool {
		return item.GetUser().GetMessageId() == other
	})
	sh.open(ctx, member, tenant, sh.conv, sh.opening, sh.provider, target)
	sh.executionID = sh.waitExecutionID(ctx, admin, tenant, target)
	browser := NewBrowser(t, connector)
	browser.Client.Jar, browser.Client.Timeout = member.Cookies, 0
	link.runTerminal(ctx, sh, browser, member, tenant, setRole)
	sh.checkProgress(ctx, member, tenant)
	sh.checkUnchanged(ctx, admin, tenant, sh.foreign, other)
	sh.checkSpawnedProgress(ctx, member, tenant)
	sh.checkTerminalOutput(ctx, admin, connector, tenant, target)
}

func (link *AgentCLILink) runTerminal(ctx context.Context, sh *agentCLIShell, browser, member Browser, tenant string, setRole func(string)) {
	t := sh.t
	t.Helper()
	streams := agentsessionv1connect.NewAgentStreamServiceClient(rpckit.NewClient(browser.Client, browser.Origin.String()))
	states, err := streams.Observe(BrowserTenantContext(ctx, browser, tenant), &agent.ObserveRequest{ConversationId: sh.conv})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = states.Close() }()
	parked := sh.parkedAfter(states, sh.opening, 0)
	link.checkShell(ctx, sh, parked, member, tenant, setRole)
	sh.finish(states, parked.GetTurnClock())
}

func (link *AgentCLILink) checkShell(ctx context.Context, sh *agentCLIShell, parked *agent.ConversationState, member Browser, tenant string, setRole func(string)) {
	t := sh.t
	sh.step(ctx, 'v')
	sh.checkValidation()
	if link.requests.Load() != 0 {
		t.Fatal("reserved file input or invalid syntax reached ToolService")
	}
	sh.step(ctx, 'a')
	sh.checkQueries(parked)
	sh.waitForConversation(ctx, member, tenant, sh.spawned, sh.first, func(item *agent.ChatItem) bool {
		return sh.isExecutionInput(item, cliPrivateInput)
	})
	sh.interruptProbe(ctx)
	sh.step(ctx, 'p')
	if sh.output("closed.err") != "" {
		t.Fatal("broken stdout exposed a diagnostic")
	}
	setRole(string(iampub.RoleMember))
	sh.step(ctx, 'm')
	sh.checkAccess()
	sh.waitSpawnedIdle(ctx, member, tenant)
	sh.step(ctx, 's')
	sh.waitSubmittedConversation(ctx, member, tenant)
	sh.step(ctx, 'r')
	sh.checkSubmittedRead()
	before := link.requests.Load()
	link.loseNext.Store(true)
	sh.step(ctx, 'u')
	if link.loseNext.Load() || link.requests.Load()-before != 1 || sh.output("lost") != "" || sh.output("lost.err") != cliUnknown {
		t.Fatal("lost progress receipt was replayed or reported as a known result")
	}
}

func (sh *agentCLIShell) interruptProbe(ctx context.Context) {
	gate := sh.stub.ArmHold()
	defer gate.Unlock()
	sh.step(ctx, 'i')
	gate.WaitStarted(sh.t)
	sh.step(ctx, 'c')
	gate.waitCanceled(sh.t)
	if sh.output("interrupted") != "" || sh.output("interrupted.err") != cliUnknown {
		sh.t.Fatal("interrupted probe unexpectedly returned a result")
	}
}

func (sh *agentCLIShell) finish(states agentsessionv1connect.AgentStreamServiceObserveClientStream, clock int64) {
	t := sh.t
	sh.release()
	for {
		frame, receiveErr := states.Receive()
		if receiveErr != nil {
			t.Fatalf("observe terminal completion: %v", receiveErr)
		}
		state := frame.GetState()
		if state.GetTurnOpen() && state.GetActiveMessageId() != sh.opening {
			t.Fatal("progress replaced the original active message")
		}
		if !state.GetTurnOpen() {
			// Resuming a parked execution takes a new writer lease. Its fence
			// must advance even though the active user message has not changed.
			if state.GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS || state.GetTurnClock() <= clock ||
				len(state.GetPendingTools()) != 0 || sh.calls.Load() != 2 {
				t.Fatalf("progress changed the original turn or triggered extra inference: outcome=%v clock=%d (parked=%d) pending=%d calls=%d",
					state.GetOutcome(), state.GetTurnClock(), clock, len(state.GetPendingTools()), sh.calls.Load())
			}
			break
		}
	}
}

func (sh *agentCLIShell) prepareProviders(ctx context.Context, admin Browser, tenant string) {
	t := sh.t
	upstream := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sh.calls.Load() == 0 {
			sh.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || sh.calls.Add(1) != 2 || !bytes.Contains(body, []byte("cli-finished")) || bytes.Contains(body, []byte("wt_")) {
			t.Error("expected exactly one completed terminal result without credentials")
			http.Error(w, "unexpected follow-up", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	upstream.Start()
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(rpckit.NewClient(admin.Client, admin.Origin.String()))
	create := func(req *llm.CreateProviderRequest) string {
		req.Enabled, req.AuthMode = new(true), llm.AuthMode_AUTH_MODE_NONE
		res, err := providers.CreateProvider(BrowserTenantContext(ctx, admin, tenant), req)
		return Must(t, res, err).GetProvider().GetId()
	}
	sh.provider = create(&llm.CreateProviderRequest{
		DisplayName: "private-provider-label",
		Models:      []*llm.ModelSpec{{Id: cliPrivateModel, ContextWindow: new(int64(256000)), SupportsTools: new(true)}, {Id: "private-alternate", SupportsTools: new(false)}},
		ProtocolConfig: &llm.CreateProviderRequest_ChatCompletions{ChatCompletions: &llm.ChatCompletionsProviderConfig{
			BaseUrl: upstream.URL + "/v1", DefaultModel: cliPrivateModel,
		}},
	})
	stub := StartAgentCLIStubLLM(t, AgentCLIStubLLMOptions{})
	sh.stub = stub
	responses := func(label, url string) string {
		return create(&llm.CreateProviderRequest{
			DisplayName: label, Models: []*llm.ModelSpec{{Id: cliDefaultModel, ContextWindow: new(int64(256000))}},
			ProtocolConfig: &llm.CreateProviderRequest_Responses{Responses: &llm.ResponsesProviderConfig{BaseUrl: url, DefaultModel: cliDefaultModel}},
		})
	}
	sh.healthy = responses("Healthy probe", stub.OKBaseURL())
	sh.failing = responses("Failing probe", stub.FailBaseURL())
	sh.private = []string{
		sh.foreign, "environment-canary", "mc_wk_", "mc_ng_", "mc_nta_", "mc_ntc_", "mc_ntl_", "wt_", "invalid api key", upstream.URL, stub.url,
	}
}

func (sh *agentCLIShell) open(ctx context.Context, b Browser, tenant, conv, msg, provider, target string) string {
	sh.t.Helper()
	input := &agent.ChatInput{ProviderId: provider, Model: cliDefaultModel, Text: cliPrivateInput}
	if target != "" {
		input.WorkspaceId, input.WorkingDirectory, input.Model = &target, new("project"), cliPrivateModel
	}
	receipt, err := cliChat(b).SubmitControl(BrowserTenantContext(ctx, b, tenant), &agent.SubmitControlRequest{
		ConversationId: conv, MessageId: msg, Action: &agent.SubmitControlRequest_Input{Input: input},
	})
	if Must(sh.t, receipt, err).GetMessageId() != msg || receipt.GetConversationId() != conv {
		sh.t.Fatal("unexpected opening receipt")
	}
	return msg
}

func (sh *agentCLIShell) isExecutionInput(item *agent.ChatItem, text string) bool {
	event := item.GetExternalEvent()
	return event.GetSource() == cliExecutionSource && event.GetEventId() == sh.executionID && event.GetText() == text
}

func (sh *agentCLIShell) waitForConversation(ctx context.Context, b Browser, tenant, conv, msg string, opening func(*agent.ChatItem) bool) {
	sh.t.Helper()
	chat := cliChat(b)
	Eventually(sh.t, "independent conversation completes", func() bool {
		page, err := chat.GetConversation(BrowserTenantContext(ctx, b, tenant), &agent.GetConversationRequest{
			ConversationId: conv, CheckMessageIds: []string{msg},
		})
		return err == nil && page.GetState().GetOutcome() == agent.ChatOutcome_CHAT_OUTCOME_SUCCESS &&
			page.GetState().GetTurnClock() == 1 && slices.Equal(page.GetRecordedMessageIds(), []string{msg}) &&
			len(page.GetItems()) == 3 && opening(page.GetItems()[0])
	})
}

// Let the worker finish the sibling note first. A submission that meets its
// brief ownership of the closed turn is correctly rejected as a conflict.
func (sh *agentCLIShell) waitSpawnedIdle(ctx context.Context, member Browser, tenant string) {
	sh.t.Helper()
	chat := cliChat(member)
	Eventually(sh.t, "sibling progress settles", func() bool {
		page, err := chat.GetConversation(BrowserTenantContext(ctx, member, tenant), &agent.GetConversationRequest{ConversationId: sh.spawned})
		return err == nil && !page.GetState().GetTurnOpen()
	})
}

func (sh *agentCLIShell) waitSubmittedConversation(ctx context.Context, member Browser, tenant string) {
	sh.t.Helper()
	chat := cliChat(member)
	Eventually(sh.t, "submitted conversation completes", func() bool {
		page, err := chat.GetConversation(BrowserTenantContext(ctx, member, tenant), &agent.GetConversationRequest{
			ConversationId: sh.spawned, CheckMessageIds: []string{sh.submitted},
		})
		return err == nil && page.GetState().GetOutcome() == agent.ChatOutcome_CHAT_OUTCOME_SUCCESS &&
			page.GetState().GetTurnClock() == 2 && slices.Equal(page.GetRecordedMessageIds(), []string{sh.submitted})
	})
}

func (sh *agentCLIShell) checkSpawnedProgress(ctx context.Context, member Browser, tenant string) {
	t := sh.t
	page, err := cliChat(member).GetConversation(BrowserTenantContext(ctx, member, tenant), &agent.GetConversationRequest{ConversationId: sh.spawned})
	items := Must(t, page, err).GetItems()
	if len(items) < 3 || !sh.isExecutionInput(items[0], cliPrivateInput) {
		t.Fatal("spawned conversation lost its opening input or origin")
	}
	if !slices.ContainsFunc(items, func(item *agent.ChatItem) bool { return sh.isExecutionInput(item, cliSubmittedInput) }) {
		t.Fatal("spawned conversation lost the submitted input or origin")
	}
	if slices.ContainsFunc(items, func(item *agent.ChatItem) bool { return item.GetUser() != nil }) {
		t.Fatal("execution input was projected as a user message")
	}
}

func (sh *agentCLIShell) checkUnchanged(ctx context.Context, b Browser, tenant, conv, msg string) {
	sh.t.Helper()
	page, err := cliChat(b).GetConversation(BrowserTenantContext(ctx, b, tenant), &agent.GetConversationRequest{ConversationId: conv})
	items := Must(sh.t, page, err).GetItems()
	if len(items) != 3 || items[0].GetUser().GetMessageId() != msg || items[0].GetUser().GetText() != cliPrivateInput ||
		items[1].GetFinalText() != sh.stub.reply.ReplyText || items[2].GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS ||
		page.GetState().GetTurnOpen() || page.GetState().GetTurnClock() != 1 {
		sh.t.Fatal("a rejected write altered a different conversation")
	}
}

func (sh *agentCLIShell) release() {
	if _, err := sh.gate.WriteString("go\n"); err != nil {
		sh.t.Fatal(err)
	}
}

func (sh *agentCLIShell) step(ctx context.Context, phase byte) {
	sh.t.Helper()
	sh.release()
	stop := context.AfterFunc(ctx, func() { _, _ = sh.ready.WriteString("!") })
	defer stop()
	var signal [1]byte
	if _, err := io.ReadFull(sh.ready, signal[:]); err != nil || signal[0] != phase {
		// Report only a numeric script position, not arguments or output.
		var line, exit int
		if data, readErr := sh.root.ReadFile("step"); readErr == nil {
			_, _ = fmt.Sscan(string(data), &line, &exit)
		}
		sh.t.Fatalf("managed shell failed before phase %c, command=%d exit=%d", phase, line, exit)
	}
}

// Keep command arguments and private files out of shared terminal history.
// Each barrier separates local validation, privileged reads, downgraded
// dispatch and the one write whose reply the connector must discard.
func (sh *agentCLIShell) writeScript() {
	t := sh.t
	noLogin := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("execution used the user's server instead of its grant")
		w.WriteHeader(http.StatusForbidden)
	}))
	noLogin.Start()
	script := fmt.Sprintf(`set -eu
exec 3<gate 2>shell.err
trap 'printf ! >ready' EXIT
read -r go <&3
stty -echo -opost
test -S "$MEMOHD_TOOL_SOCKET"
test "$MEMOH_NO_PROFILE" = 1
test -z "${MEMOH_TOKEN+x}${MEMOHD_TOKEN+x}"
if /usr/bin/env | /usr/bin/grep -Eq 'mc_(wk|ng|nta|ntc|ntl)_'; then exit 91; fi
export MEMOH_SERVER=%s MEMOH_TOKEN=environment-canary
provider=%s
healthy=%s
failing=%s
current=%s
opening=%s
foreign=%s
spawned=%s
first=%s
submitted=%s
note=%s
lost=%s
text=%s
second=%s
n=0
run() {
  n=$((n+1))
  file=$1 want=$2 rc=0
  shift 2
  "$@" >"$file" 2>"$file.err" || rc=$?
  printf '%%d %%d\n' "$n" "$rc" >step
  test "$rc" -eq "$want"
  if test "$want" -le 1; then test ! -s "$file.err"; else test ! -s "$file"; fi
}
barrier() {
  printf '%%s' "$1" >ready
  read -r go <&3
}
mkfifo private-file
run file-spawn 65 memoh session spawn --agent "$spawned" --message-id "$first" --provider "$healthy" --file private-file
run file-submit 65 ./memoh agent commit --message-id "$first" --file workspace:private-file
run both 64 memoh agent commit --message-id "$first" --message private-input --file private-file
run bad-clock 64 memoh session spawn --agent "$spawned" --message-id "$first" --provider "$healthy" --expected-turn-clock 1 --message private-input
run zero 64 memoh agent submit --message-id "$first" --expected-turn-clock 0 --message private-input
run login 64 ./memoh auth login
run management 64 ./memoh config login
barrier v
`, noLogin.URL, sh.provider, sh.healthy, sh.failing, sh.conv, sh.opening, sh.foreign, sh.spawned,
		sh.first, sh.submitted, sh.noteID, sh.lostID, sh.question, sh.note)
	script += cliAdminScript + cliProbeScript + cliClosedPipeScript + cliMemberScript
	if err := sh.root.WriteFile("checks", []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (sh *agentCLIShell) output(name string) string {
	sh.t.Helper()
	raw, err := sh.root.ReadFile(name)
	if err != nil {
		sh.t.Fatal(err)
	}
	for _, secret := range sh.private {
		if bytes.Contains(raw, []byte(secret)) {
			sh.t.Fatalf("private data in managed %s", name)
		}
	}
	return string(raw)
}

func (sh *agentCLIShell) checkProgress(ctx context.Context, member Browser, tenant string) {
	t := sh.t
	chat := cliChat(member)
	page, err := chat.GetConversation(BrowserTenantContext(ctx, member, tenant), &agent.GetConversationRequest{
		ConversationId: sh.conv, CheckMessageIds: []string{sh.opening, sh.noteID, sh.lostID},
	})
	if !slices.Equal(Must(t, page, err).GetRecordedMessageIds(), []string{sh.opening}) {
		t.Fatal("progress became user input")
	}
	var notes []string
	for _, item := range page.GetItems() {
		group := item.GetWork()
		if group.GetProgressCount() == 0 {
			continue
		}
		work, workErr := chat.GetChatWork(BrowserTenantContext(ctx, member, tenant), &agent.GetChatWorkRequest{
			ConversationId: sh.conv, ExpectedRevertClock: page.GetState().GetRevertClock(), First: group.GetFirst(), Last: group.GetLast(),
		})
		for _, row := range Must(t, work, workErr).GetItems() {
			if text := row.GetProgress(); text != "" {
				notes = append(notes, text)
			}
		}
	}
	if !slices.Equal(notes, []string{sh.question, sh.note}) {
		t.Fatalf("expected both progress notes exactly once, in order: count=%d first=%d second=%d",
			len(notes), slices.Index(notes, sh.question), slices.Index(notes, sh.note))
	}
}

func (sh *agentCLIShell) checkTerminalOutput(ctx context.Context, admin Browser, connector *httptest.Server, tenant, target string) {
	t := sh.t
	// Shell job-control diagnostics vary by platform. Check them for private
	// material without forwarding them to the shared terminal or test log.
	sh.output("shell.err")
	history := workspacev1connect.NewExecutionServiceClient(rpckit.NewClient(admin.Client, admin.Origin.String()))
	page, err := history.ListExecutions(BrowserTenantContext(ctx, admin, tenant), &ws.ListExecutionsRequest{WorkspaceId: target})
	if len(Must(t, page, err).GetItems()) != 1 || page.GetNextPageToken() != "" ||
		page.GetItems()[0].GetExecutionId() != sh.executionID {
		t.Fatal("expected one execution on the selected machine")
	}
	viewer := NewBrowser(t, connector)
	viewer.Client.Jar = admin.Cookies
	processes := workspacev1connect.NewProcessControlServiceClient(rpckit.NewClient(viewer.Client, connector.URL))
	checkManagedAskOutput(BrowserTenantContext(ctx, viewer, tenant), t, processes, target, sh.executionID, "cli-finished\n")
}

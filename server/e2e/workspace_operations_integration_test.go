//go:build linux || darwin

package e2e_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"golang.org/x/sys/unix"

	agent "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	llm "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/clientconnector"
	agentsession "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// The provider reuses its call ID. Only tool receipts supply the execution
// identity and the two byte positions for the next request.
type workspaceOperationModel struct {
	t                   *testing.T
	requests            atomic.Int32
	execution           atomic.Pointer[string]
	startArgs           string
	steps               []workspaceOperationStep
	answer              string
	stopReady           chan struct{}
	writeReady          chan struct{}
	toolCLI             bool
	losePatchReply      bool
	loseWriteStdinReply bool
}

type workspaceOperationStep struct {
	name               string
	data               string
	patch, patchResult string
	yieldMS            int
	timedOut, isError  bool
	inputOutcome       string
	exitCode           *int32
	stdout             workspaceOperationRange
}

type workspaceOperationRange struct {
	Data       string
	Encoding   string
	Offset     int64
	NextOffset int64
	EOF        bool
	HasMore    bool
}

type workspaceOperationReport struct {
	ExecutionID string  `json:"execution_id"`
	Phase       string  `json:"phase"`
	ExitCode    *int32  `json:"exit_code"`
	Signal      string  `json:"signal"`
	TimedOut    bool    `json:"timed_out"`
	Outcome     string  `json:"outcome"`
	Error       string  `json:"error"`
	Stdout      *string `json:"stdout"`
	Encoding    string  `json:"stdout_encoding"`
	Stderr      string  `json:"stderr"`
	Offset      *int64  `json:"offset"`
	NextOffset  int64   `json:"next_offset"`
	EOF         bool    `json:"eof"`
	HasMore     bool    `json:"has_more"`
	Lost        bool    `json:"lost"`
	Unavailable bool    `json:"unavailable"`
}

func TestWorkspaceOperationResumesAgentTurn(t *testing.T) {
	const checkArgs = `{"script":"stty -opost; printf x >> starts; cat result; cat diagnostic >&2","name":"check","tty":true}`
	t.Run("default yield returns the finished command", func(t *testing.T) {
		out, diagnostic := "ok: "+rand.Text()+"\n", "\xff"+rand.Text()
		merged := out + diagnostic
		model := &workspaceOperationModel{
			t: t, answer: "Check exited with 0.",
			startArgs: checkArgs,
			steps: []workspaceOperationStep{{
				name: "spawn_script", exitCode: new(int32(0)),
				stdout: workspaceOperationRange{Data: base64.StdEncoding.EncodeToString([]byte(merged)), Encoding: "base64", NextOffset: int64(len(merged)), EOF: true},
			}},
		}
		runWorkspaceOperation(t, model, out, diagnostic)
	})
	t.Run("valid UTF-8 with NUL survives tool history and model replay", func(t *testing.T) {
		const limit = agentsession.MaxClientOutputBytes
		out := "a\x00b" + rand.Text()
		tail := "end:\x00\u00e9" + rand.Text()
		diagnostic := strings.Repeat("e", limit) + tail
		merged := out + diagnostic
		model := &workspaceOperationModel{
			t: t, answer: "Check exited with 0.",
			startArgs: checkArgs,
			steps: []workspaceOperationStep{
				{
					name: "spawn_script", exitCode: new(int32(0)),
					stdout: workspaceOperationRange{Data: base64.StdEncoding.EncodeToString([]byte(merged[:limit])), Encoding: "base64", NextOffset: limit, HasMore: true},
				},
				{
					name: "read_output", exitCode: new(int32(0)),
					stdout: workspaceOperationRange{Data: base64.StdEncoding.EncodeToString([]byte(merged[limit:])), Encoding: "base64", Offset: limit, NextOffset: int64(len(merged)), EOF: true},
				},
			},
		}
		runWorkspaceOperation(t, model, out, diagnostic)
	})
	t.Run("yield then resume and drain merged output", func(t *testing.T) {
		const limit = agentsession.MaxClientOutputBytes
		out := strings.Repeat("o", limit) + "done: " + rand.Text() + "\n"
		diagnostic := strings.Repeat("e", limit) + "failed: " + rand.Text() + "\n"
		merged := out + diagnostic
		model := &workspaceOperationModel{
			t: t, answer: "Check exited with 23.",
			startArgs: `{"script":"stty -opost; printf x >> starts; n=0; until test -f release; do n=$((n+1)); test $n -lt 1200 || exit 99; sleep 0.05; done; cat result; cat diagnostic >&2; exit 23","name":"check","tty":true,"yield_time_ms":0}`,
			steps: []workspaceOperationStep{
				{name: "spawn_script"},
				{name: "await_event", yieldMS: 1, timedOut: true},
				{
					name: "await_event", yieldMS: 300_000, exitCode: new(int32(23)), isError: true,
					stdout: workspaceOperationRange{Data: merged[:limit], NextOffset: limit, HasMore: true},
				},
				{
					name: "read_output", exitCode: new(int32(23)),
					stdout: workspaceOperationRange{Data: merged[limit : 2*limit], Offset: limit, NextOffset: 2 * limit, HasMore: true},
				},
				{
					name: "read_output", exitCode: new(int32(23)),
					stdout: workspaceOperationRange{Data: merged[2*limit:], Offset: 2 * limit, NextOffset: int64(len(merged)), EOF: true},
				},
				{
					name: "await_event", exitCode: new(int32(23)), isError: true,
					stdout: workspaceOperationRange{Offset: int64(len(merged)), NextOffset: int64(len(merged)), EOF: true},
				},
			},
		}
		runWorkspaceOperation(t, model, out, diagnostic)
	})
}

func TestWorkspaceOperationWritesStdin(t *testing.T) {
	model := &workspaceOperationModel{
		t: t, answer: "Input delivered.", writeReady: make(chan struct{}),
		startArgs: `{"script":"stty -echo -opost; printf x >> starts; : > ready; IFS= read -r line; printf 'got:%s' \"$line\"","name":"check","tty":true,"yield_time_ms":0}`,
		steps: []workspaceOperationStep{
			{name: "spawn_script"},
			{name: "write_stdin", data: "Ada", inputOutcome: agentsession.InputOutcomeOK},
			{name: "write_stdin", data: "\n", inputOutcome: agentsession.InputOutcomeOK},
			{
				name: "await_event", yieldMS: 300_000, exitCode: new(int32(0)),
				stdout: workspaceOperationRange{Data: "got:Ada", NextOffset: 7, EOF: true},
			},
		},
	}
	runWorkspaceOperation(t, model, "", "")
}

func TestWorkspaceOperationLosesWriteStdinReply(t *testing.T) {
	model := &workspaceOperationModel{
		t: t, answer: "Input outcome unknown.", writeReady: make(chan struct{}), loseWriteStdinReply: true,
		startArgs: `{"script":"stty -echo -opost; printf x >> starts; : > ready; IFS= read -r line; printf 'got:%s' \"$line\"","name":"check","tty":true,"yield_time_ms":0}`,
		steps: []workspaceOperationStep{
			{name: "spawn_script"},
			{name: "write_stdin", data: "Ada\n", inputOutcome: agentsession.InputOutcomeUnknown, isError: true},
			{
				name: "await_event", yieldMS: 300_000, exitCode: new(int32(0)),
				stdout: workspaceOperationRange{Data: "got:Ada", NextOffset: 7, EOF: true},
			},
		},
	}
	runWorkspaceOperation(t, model, "", "")
}

func loseWorkspaceWriteStdinReply(t *testing.T, connector http.Handler) string {
	t.Helper()
	var attempts atomic.Int32
	t.Cleanup(func() {
		if n := attempts.Load(); n != 1 {
			t.Errorf("expected one write_stdin request and no retry, got %d", n)
		}
	})
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure {
			connector.ServeHTTP(w, r)
			return
		}
		attempts.Add(1)
		reply := httptest.NewRecorder()
		connector.ServeHTTP(reply, r)
		if reply.Code != http.StatusOK || reply.Body.Len() == 0 {
			t.Errorf("expected a completed write_stdin reply before disconnect, status %d", reply.Code)
		}
		panic(http.ErrAbortHandler)
	}))
	server.Start()
	return server.URL
}

func TestWorkspaceOperationStopsExecution(t *testing.T) {
	const limit = agentsession.MaxClientOutputBytes
	out := strings.Repeat("o", limit) + "out: " + rand.Text()
	diagnostic := strings.Repeat("e", limit) + "diagnostic: " + rand.Text()
	merged := out + diagnostic
	model := &workspaceOperationModel{
		t: t, answer: "Check stopped.", stopReady: make(chan struct{}),
		startArgs: `{"script":"stty -opost; exec 3<gate || exit 96; printf x >> starts; read -r go <&3 || exit 98; cat result && cat diagnostic >&2 || exit 97; echo $$ > ready; read -r done <&3; exit 99","name":"check","tty":true,"yield_time_ms":0}`,
		steps: []workspaceOperationStep{
			{name: "spawn_script"},
			{name: "stop_execution"},
			{
				name: "await_event", isError: true,
				stdout: workspaceOperationRange{Data: merged[:limit], NextOffset: limit, HasMore: true},
			},
			{
				name:   "read_output",
				stdout: workspaceOperationRange{Data: merged[limit : 2*limit], Offset: limit, NextOffset: 2 * limit, HasMore: true},
			},
			{
				name:   "read_output",
				stdout: workspaceOperationRange{Data: merged[2*limit:], Offset: 2 * limit, NextOffset: int64(len(merged)), EOF: true},
			},
		},
	}
	runWorkspaceOperation(t, model, out, diagnostic)
}

func checkAnonymousOperations(t *testing.T, internal *httptest.Server) {
	t.Helper()
	client := operationsv1connect.NewWorkspaceOperationsServiceClient(rpckit.NewClient(internal.Client(), internal.URL))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	denied := func(_ any, err error) {
		t.Helper()
		harness.AssertCode(t, err, connect.CodeUnauthenticated, "")
	}
	denied(client.WorkspaceCapabilities(ctx, &operationsv1.WorkspaceCapabilitiesRequest{}))
	denied(client.StartExecution(ctx, &operationsv1.StartExecutionRequest{}))
	denied(client.InspectExecution(ctx, &operationsv1.InspectExecutionRequest{}))
	denied(client.StopExecution(ctx, &operationsv1.StopExecutionRequest{}))
	denied(client.WriteStdin(ctx, &operationsv1.WriteStdinRequest{}))
	denied(client.ReadOutput(ctx, &operationsv1.ReadOutputRequest{}))
	denied(client.ApplyPatch(ctx, &operationsv1.ApplyPatchRequest{}))
}

func workspaceOperationHosts(t *testing.T) (*harness.OSSApp, *harness.OSSApp, func(bool, bool)) {
	t.Helper()
	stack := harness.Start(t)
	stack.API.IAM.LocalPassword.Enabled = true
	stack.API.LLMRequests.AllowInsecureCustomBaseURL = true
	stack.API.Security.SecretKey = config.NewSecret(rand.Text() + rand.Text())
	api := workspaceOperationHost(t, stack, bootstrap.Extension{Role: app.RoleBusinessAPI})
	internal := httptest.NewUnstartedServer(nil)
	t.Cleanup(internal.Close)
	stack.API.InternalRPC.HTTP.Addr = internal.Listener.Addr().String()
	workload := config.NewSecret(rand.Text() + rand.Text())
	connector := workspaceOperationHost(t, stack, bootstrap.Extension{
		Role: app.RoleClientConnector, WorkspaceOperationsServer: clientconnector.ServerConfig{SharedSecret: workload},
	})
	internal.Config.Handler = connector.Servers.InternalRPC.Handler
	internal.Start()
	checkAnonymousOperations(t, internal)
	start := func(losePatchReply, loseWriteStdinReply bool) {
		t.Helper()
		endpoint := internal.URL
		if losePatchReply {
			endpoint = loseWorkspacePatchReply(t, internal.Config.Handler)
		} else if loseWriteStdinReply {
			endpoint = loseWorkspaceWriteStdinReply(t, internal.Config.Handler)
		}
		startWorkspaceOperationWorkers(t, stack, clientconnector.ClientConfig{BaseURL: endpoint, SharedSecret: workload})
	}
	return api, connector, start
}

func runWorkspaceOperation(t *testing.T, model *workspaceOperationModel, stdout, stderr string) (string, string) {
	t.Helper()
	api, connector, start := workspaceOperationHosts(t)
	admin := api.NewBrowser(t)
	owner := registerPasswordUser(t, admin, "operator@example.com", selfHostInitialPassword, "Operator", "")
	tenant := owner.GetActiveTenantId()
	asAdmin := harness.BrowserTenantContext(t.Context(), admin, tenant)
	adminRPC := rpckit.NewClient(admin.Client, api.Public.URL)
	bin := buildWorkspaceBinary(t, "./cli/memoh")
	files := model.steps[0].name == "apply_patch"
	other, untouched := workspaceOperationMachine(t, connector, admin, tenant, bin, "other", files)
	target, project := workspaceOperationMachine(t, connector, admin, tenant, bin, "target", files)
	// Keep the unpredictable bytes out of both the prompt and the command.
	for name, data := range map[string]string{"result": stdout, "diagnostic": stderr} {
		if writeErr := os.WriteFile(filepath.Join(project, name), []byte(data), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		if files {
			if writeErr := os.WriteFile(filepath.Join(untouched, name), []byte(data), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
		}
	}
	upstream := httptest.NewTestServer(t, model)
	upstream.Start()
	providers := llmrequestsv1connect.NewLlmProviderServiceClient(adminRPC)
	created, err := providers.CreateProvider(asAdmin, &llm.CreateProviderRequest{
		DisplayName: "Local model", Enabled: new(true), AuthMode: llm.AuthMode_AUTH_MODE_NONE,
		Models: []*llm.ModelSpec{{Id: "local-model", ContextWindow: new(int64(256000)), SupportsTools: new(true)}},
		ProtocolConfig: &llm.CreateProviderRequest_ChatCompletions{ChatCompletions: &llm.ChatCompletionsProviderConfig{
			BaseUrl: upstream.URL + "/v1", DefaultModel: "local-model",
		}},
	})
	provider := harness.Must(t, created, err).GetProvider()
	// A different member runs the tools. Neither registration nor credential
	// issuance makes the provisioning user the initiator.
	browser, member := inviteWorkspaceMember(t, api, admin, tenant, "operator-member")
	ctx := harness.BrowserTenantContext(t.Context(), browser, tenant)
	rpc := rpckit.NewClient(browser.Client, api.Public.URL)
	start(model.losePatchReply, model.loseWriteStdinReply)
	chat := agentsessionv1connect.NewAgentChatServiceClient(rpc)
	request := &agent.SubmitControlRequest{
		ConversationId: uuid.NewV7().String(), MessageId: uuid.NewV7().String(),
		Action: &agent.SubmitControlRequest_Input{Input: &agent.ChatInput{
			ProviderId: provider.GetId(), Model: "local-model", Text: "Run the project check and report its exit code.",
			WorkspaceId: &target, WorkingDirectory: new("project"),
		}},
	}
	var gate *os.File
	release := func() {
		if writeErr := os.WriteFile(filepath.Join(project, "release"), nil, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	if model.toolCLI {
		request.GetInput().Text = "Check the workspace tool CLI before and after access changes."
		cli := buildWorkspaceBinary(t, "./cli/memoh")
		release = prepareToolCLI(asAdmin, t, workspacev1connect.NewWorkspaceServiceClient(adminRPC), target, project, cli, model)
	}
	if files {
		request.GetInput().Text = "Patch the project and run the check only if the patch succeeds."
	}
	if model.stopReady != nil {
		request.GetInput().Text = "Start the check, stop it, confirm it ended and read the remaining output."
		gate = workspaceOperationGate(t, project)
	}
	accepted, err := chat.SubmitControl(ctx, request)
	if harness.Must(t, accepted, err).GetMessageId() != request.GetMessageId() || accepted.GetConversationId() != request.GetConversationId() {
		t.Fatal("input receipt changed the conversation or message")
	}

	var pid int
	if gate != nil {
		pid = model.allowStop(t, gate, project)
	}
	if model.writeReady != nil {
		go func() {
			waitFor(t, "pty stty -echo before write_stdin", func() bool {
				_, statErr := os.Stat(filepath.Join(project, "ready"))
				return statErr == nil || t.Failed()
			})
			close(model.writeReady)
		}()
	}
	parked := observeWorkspaceOperation(t, connector, browser, tenant, request, model, release)
	executions := workspacev1connect.NewExecutionServiceClient(rpc)
	if got, want := int(model.requests.Load()), len(model.steps)+1; got != want {
		t.Fatalf("model requests = %d, want %d", got, want)
	}
	starts := 0
	for _, step := range model.steps {
		if step.name == "spawn_script" {
			starts++
		}
	}
	for id, count := range map[string]int{other: 0, target: starts} {
		page, err := executions.ListExecutions(ctx, &ws.ListExecutionsRequest{WorkspaceId: id})
		if len(harness.Must(t, page, err).GetItems()) != count || page.GetNextPageToken() != "" {
			t.Fatalf("expected %d execution(s) on %s", count, id)
		}
	}
	if starts == 0 {
		if model.execution.Load() != nil {
			t.Fatal("patch produced an execution identity")
		}
		checkWorkspaceOperationHistory(ctx, t, chat, request, parked, "", model)
		return project, untouched
	}
	finished := recoverExecution(ctx, t, executions, target, member.String(), ws.ExecutionPhase_EXECUTION_PHASE_FINISHED)
	if finished.GetDisplayName() != "check" {
		t.Fatalf("unexpected execution: %v", finished)
	}
	if gate != nil {
		if finished.GetTerminationReason() != ws.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_KILL || finished.ExitCode != nil || finished.GetSignal() != "" {
			t.Fatalf("expected a confirmed kill without an invented exit status: %v", finished)
		}
		if !errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			t.Fatal("the original shell survived the reported termination")
		}
	} else if finished.ExitCode == nil || finished.GetExitCode() != *model.steps[len(model.steps)-1].exitCode {
		t.Fatalf("unexpected execution: %v", finished)
	}
	if data, err := os.ReadFile(filepath.Join(project, "starts")); err != nil || string(data) != "x" {
		t.Fatalf("target start markers = %q, err = %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(untouched, "starts")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("command touched the other project")
	}
	if id := model.execution.Load(); id == nil || *id != finished.GetExecutionId() {
		t.Fatal("model did not receive the original actor's execution")
	}
	checkWorkspaceOperationHistory(ctx, t, chat, request, parked, finished.GetExecutionId(), model)
	return project, untouched
}

// The shell holds one read descriptor across both barriers. Closing the only
// writer releases either read on failure, even if the daemon has gone away.
func workspaceOperationGate(t *testing.T, project string) *os.File {
	t.Helper()
	path := filepath.Join(project, "gate")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	gate, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := func() {
		// A late shell must fail to open the FIFO, not wait for a new writer.
		_ = os.Remove(path)
		_ = gate.Close()
	}
	deadline := time.AfterFunc(2*memohdTimeout, release)
	t.Cleanup(func() {
		if deadline.Stop() {
			release()
		}
	})
	return gate
}

func observeWorkspaceOperation(t *testing.T, connector *harness.OSSApp, browser harness.Browser, tenant string, request *agent.SubmitControlRequest, model *workspaceOperationModel, release func()) *agent.ConversationState {
	t.Helper()
	// Observe only after the first wait has settled, so a queued frame from
	// the short wait cannot release the command. The second deadline is longer
	// than the observation window: only a wakeup can finish the turn in time.
	wantPark := model.steps[0].name == "spawn_script" && model.steps[0].exitCode == nil && model.stopReady == nil && model.steps[1].name == "await_event"
	if wantPark {
		waitFor(t, "model to receive the expired wait", func() bool { return model.requests.Load() >= 3 || t.Failed() })
	}
	streamBrowser := connector.NewBrowser(t)
	streamBrowser.Client.Jar = browser.Cookies
	streamBrowser.Client.Timeout = 0
	streams := agentsessionv1connect.NewAgentStreamServiceClient(rpckit.NewClient(streamBrowser.Client, connector.Public.URL))
	watch, cancel := context.WithTimeout(t.Context(), memohdTimeout)
	defer cancel()
	states, err := streams.Observe(harness.BrowserTenantContext(watch, streamBrowser, tenant), &agent.ObserveRequest{ConversationId: request.GetConversationId()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = states.Close() }()
	var parked *agent.ConversationState
	for {
		frame, receiveErr := states.Receive()
		if receiveErr != nil {
			t.Fatalf("watch turn after %d model requests: %v", model.requests.Load(), receiveErr)
		}
		state := frame.GetState()
		if !state.GetTurnOpen() {
			if state.GetConversationId() != request.GetConversationId() || state.GetOutcome() != agent.ChatOutcome_CHAT_OUTCOME_SUCCESS || len(state.GetPendingTools()) != 0 ||
				wantPark && (parked == nil || state.GetTurnClock() <= parked.GetTurnClock()) {
				t.Fatalf("unexpected turn completion after %d model requests: %v", model.requests.Load(), state.GetOutcome())
			}
			return parked
		}
		if wantPark && parked == nil && state.GetStage() == "await_pending" && state.GetPhase() == "queued" {
			if state.GetActiveMessageId() != request.GetMessageId() || len(state.GetPendingTools()) != 1 || state.GetPendingTools()[0].GetName() != "await_event" || model.requests.Load() != 3 {
				t.Fatalf("wrong invocation parked: %v", state)
			}
			parked = state
			release()
		}
	}
}

func workspaceOperationHost(t *testing.T, stack harness.Stack, role bootstrap.Extension) *harness.OSSApp {
	t.Helper()
	deps := harness.OpenAPI(t, stack.API)
	asm, err := bootstrap.AssembleWithExtension(stack.API, deps, role)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	servers := bootstrap.NewHTTPServers(stack.API, asm, nil)
	public := httptest.NewTestServer(t, servers.Public.Handler)
	public.Start()
	return &harness.OSSApp{Stack: stack, Assembly: asm, Servers: servers, Public: public}
}

func startWorkspaceOperationWorkers(t *testing.T, stack harness.Stack, remote clientconnector.ClientConfig) {
	t.Helper()
	cache, err := redis.Open(stack.API.Redis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	drain := func(worker *jobs.DrainStop) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
			defer cancel()
			if waitErr := worker.Wait(ctx); waitErr != nil {
				t.Errorf("drain worker: %v", waitErr)
			}
		})
	}
	pool := stack.DB.OpenRolePool(t, dbtest.RoleWorker, stack.WorkerDB.MaxConns)
	queue, err := jobs.NewEnqueuer(pool)
	if err != nil {
		t.Fatal(err)
	}
	base := jobs.DefaultWorkerConfig()
	base.FetchPollInterval, base.FetchCooldown = 50*time.Millisecond, 25*time.Millisecond
	base.DrainTimeout = 5 * time.Second
	platform, err := bootstrap.AssembleWorkers(bootstrap.InfraDeps{
		Pool: pool, WorkerPool: pool, SystemReader: pool, Enqueuer: queue, Redis: cache, Worker: &base,
		Env: stack.API.Env, Security: &stack.API.Security, I18N: &stack.API.I18N, IAM: &stack.API.IAM, Notifications: &stack.API.Notifications,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = platform.Close() })
	events, err := jobs.NewWorkerClient(pool, platform.Registry, base)
	if err != nil {
		t.Fatal(err)
	}
	if startErr := events.Start(context.WithoutCancel(t.Context())); startErr != nil {
		t.Fatal(startErr)
	}
	drain(jobs.NewDrainStop(events, nil))

	cfg := bootstrap.DefaultAgentWorkerConfig()
	cfg.Env, cfg.Security, cfg.Redis = stack.API.Env, stack.API.Security, stack.API.Redis
	cfg.DB, cfg.LLMRequests, cfg.WorkspaceOperations = stack.WorkerDB, stack.API.LLMRequests, remote
	cfg.AgentWorker.FetchPollInterval, cfg.AgentWorker.FetchCooldown = base.FetchPollInterval, base.FetchCooldown
	cfg.AgentWorker.DrainTimeout = base.DrainTimeout
	worker, err := bootstrap.AssembleAgentWorker(cfg, bootstrap.AgentWorkerDeps{
		Pool: stack.DB.OpenRolePool(t, dbtest.RoleWorker, cfg.DB.MaxConns), Redis: cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Close() })
	stop, err := worker.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	drain(stop)
}

func workspaceBrowserActor(t *testing.T, connector *harness.OSSApp, browser harness.Browser, tenant string) context.Context {
	t.Helper()
	local := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: true})
	req := httptest.NewRequestWithContext(local, http.MethodGet, connector.Public.URL, nil)
	req.Header.Set(httpkit.DefaultTenantHeader, tenant)
	for _, cookie := range browser.Cookies.Cookies(req.URL) {
		req.AddCookie(cookie)
	}
	auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SessionCookieName: connector.Stack.API.IAM.SessionCookieName,
		TenantHeader:      connector.Stack.API.Edge.TenantHeader,
		SingleTenant:      connector.Stack.API.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
	}, connector.Assembly.IAM.CredentialResolver())
	principal, err := auth.Authenticate(req)
	if err != nil {
		t.Fatal(err)
	}
	return authctx.WithContext(t.Context(), principal.Context)
}

func workspaceOperationMachine(t *testing.T, connector *harness.OSSApp, browser harness.Browser, tenant, bin, name string, files bool) (string, string) {
	t.Helper()
	rpc := rpckit.NewClient(browser.Client, browser.Origin.String())
	ctx := harness.BrowserTenantContext(t.Context(), browser, tenant)
	created, err := workspacev1connect.NewWorkspaceServiceClient(rpc).RegisterMachine(ctx, &ws.RegisterMachineRequest{
		Name: name, OwnerScope: ws.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT,
	})
	id := harness.Must(t, created, err).GetWorkspace().GetId()
	issued, err := workspacev1connect.NewMachineCredentialServiceClient(rpc).IssueWorkspaceCredential(ctx, &ws.IssueWorkspaceCredentialRequest{WorkspaceId: id})
	f := memohdFixture{workspaceID: id, credential: harness.Must(t, issued, err), bin: bin, stateDir: t.TempDir()}
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if mkdirErr := os.Mkdir(project, 0o700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	option := "--workdir"
	if files {
		option = "--file-root"
	}
	daemon := f.startAt(t, connector.Public.URL, option, root)

	// Only the connector can see the live Link. Check readiness with the
	// signed-in browser's principal, without spawning a probe process.
	read := workspaceBrowserActor(t, connector, browser, tenant)
	key, err := workspace.ParseWorkspaceID(id)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := connector.Assembly.Workspace.API().Open(read, key)
	if err != nil {
		t.Fatal(err)
	}
	environment := requireProcessCapability[workspace.EnvironmentReader](t, handle)
	waitFor(t, name+" Link", func() bool {
		select {
		case <-daemon.done:
			t.Fatalf("%s daemon exited with status %d", name, daemon.cmd.ProcessState.ExitCode())
		default:
		}
		info, err := environment.Environment(read)
		if err != nil {
			t.Fatal(err)
		}
		return info.Availability == workspace.Online && info.Process && (!files || info.Files)
	})
	return id, project
}

func (r workspaceOperationReport) check(id string, want workspaceOperationStep) string {
	if want.name == "write_stdin" {
		wantErr := want.inputOutcome == agentsession.InputOutcomeFailed
		if id == "" || r.ExecutionID != id || r.Outcome != want.inputOutcome || r.Phase != "" || r.ExitCode != nil || r.Stdout != nil || (r.Error != "") != wantErr {
			return "wrong write_stdin outcome"
		}
		return ""
	}
	if id == "" || r.ExecutionID != id || r.Signal != "" || r.TimedOut != want.timedOut || (r.Error != "") != want.isError {
		return "wrong execution identity, wait or failure status"
	}
	switch {
	case want.name == "stop_execution":
		// The final event may win the race with the stop response.
		if (r.Phase != "running" && r.Phase != "finished") || r.ExitCode != nil || r.Stdout != nil {
			return "expected a stop receipt without output or an exit code"
		}
		return ""
	case want.exitCode == nil && want.name == "await_event" && want.timedOut:
		if r.Phase != "running" || r.ExitCode != nil {
			return "expected a confirmed running execution"
		}
	case want.exitCode == nil && want.name == "spawn_script":
		if r.Phase != "running" || r.ExitCode != nil {
			return "expected a confirmed running execution"
		}
	case want.exitCode == nil:
		if r.Phase != "finished" || r.ExitCode != nil {
			return "expected a confirmed termination without an exit code"
		}
	case r.Phase != "finished" || r.ExitCode == nil || *r.ExitCode != *want.exitCode:
		return "wrong terminal phase or exit code"
	}
	if r.Stdout == nil || r.Stderr != "" || r.Offset != nil || r.Lost || r.Unavailable {
		return "expected complete merged output without a gap"
	}
	// An omitted offset means that the range starts where the call asked.
	if (workspaceOperationRange{Data: *r.Stdout, Encoding: r.Encoding, Offset: want.stdout.Offset, NextOffset: r.NextOffset, EOF: r.EOF, HasMore: r.HasMore}) != want.stdout {
		return "wrong stdout bytes, encoding, offset, cursor or status"
	}
	return ""
}

func (m *workspaceOperationModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role    string         `json:"role"`
			CallID  string         `json:"tool_call_id"`
			Content jsontext.Value `json:"content"`
			Calls   []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	reject := func(reason string) {
		m.t.Error(reason)
		http.Error(w, reason, http.StatusBadRequest)
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.UnmarshalRead(r.Body, &req) != nil || req.Model != "local-model" || !req.Stream {
		reject("unexpected model request")
		return
	}
	index := int(m.requests.Add(1)) - 1
	if index > len(m.steps) {
		reject("unexpected extra inference")
		return
	}
	var reports []workspaceOperationReport
	var pending bool
	for _, message := range req.Messages {
		i := len(reports)
		if len(message.Calls) != 0 {
			if pending || i >= index || message.Role != "assistant" || len(message.Calls) != 1 || message.Calls[0].ID != "call_1" || message.Calls[0].Function.Name != m.steps[i].name {
				reject("unexpected or replayed tool invocation")
				return
			}
			pending = true
		}
		if message.Role != "tool" {
			continue
		}
		var content string
		if !pending || message.CallID != "call_1" || json.Unmarshal(message.Content, &content) != nil {
			reject("missing or mispaired tool result")
			return
		}
		pending = false
		report, problem := m.checkReport(content, m.steps[i], "")
		if problem != "" {
			reject(fmt.Sprintf("model request %d, tool %d: %s", index+1, i+1, problem))
			return
		}
		reports = append(reports, report)
	}
	if pending || len(reports) != index {
		reject("unexpected number of model tool results")
		return
	}
	if index == len(m.steps) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n", m.answer)
		return
	}
	tool, args := m.steps[index].name, m.arguments(reports)
	if tool == "stop_execution" {
		select {
		case <-m.stopReady:
		case <-r.Context().Done():
			return
		case <-m.t.Context().Done():
			return
		}
	}
	if tool == "write_stdin" && m.writeReady != nil {
		select {
		case <-m.writeReady:
		case <-r.Context().Done():
			return
		case <-m.t.Context().Done():
			return
		}
	}
	for _, definition := range req.Tools {
		if definition.Function.Name == tool {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":%q}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", tool, args)
			return
		}
	}
	reject("model was not offered " + tool)
}

func (m *workspaceOperationModel) checkReport(raw string, want workspaceOperationStep, execution string) (workspaceOperationReport, string) {
	var report workspaceOperationReport
	if want.name == "apply_patch" {
		return report, want.checkPatch(raw)
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		return report, "invalid execution result JSON"
	}
	if execution == "" {
		if want.name == "spawn_script" {
			m.execution.CompareAndSwap(nil, &report.ExecutionID)
		}
		if id := m.execution.Load(); id != nil {
			execution = *id
		}
	}
	return report, report.check(execution, want)
}

func (m *workspaceOperationModel) allowStop(t *testing.T, gate *os.File, project string) int {
	t.Helper()
	// Keep the zero-yield receipt empty, then let both writes complete before
	// the provider can issue stop_execution. The PID never enters tool input.
	waitFor(t, "the start receipt", func() bool { return m.execution.Load() != nil || t.Failed() })
	if _, err := gate.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	var pid int
	waitFor(t, "both pipes to be written", func() bool {
		raw, err := os.ReadFile(filepath.Join(project, "ready"))
		if err != nil || !strings.HasSuffix(string(raw), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && pid > 0
	})
	if err := unix.Kill(pid, 0); err != nil {
		t.Fatalf("shell not running before stop: %v", err)
	}
	close(m.stopReady)
	return pid
}

func (m *workspaceOperationModel) arguments(reports []workspaceOperationReport) string {
	next := m.steps[len(reports)]
	switch next.name {
	case "apply_patch":
		return fmt.Sprintf(`{"name":"apply patch","patch":%q}`, next.patch)
	case "spawn_script":
		return m.startArgs
	}
	last := reports[len(reports)-1]
	args := fmt.Sprintf(`{"execution_id":%q`, last.ExecutionID)
	if next.name == "stop_execution" {
		return args + `,"name":"stop check"}`
	}
	if next.name == "write_stdin" {
		return fmt.Sprintf(`%s,"name":"send input","data":%q}`, args, next.data)
	}
	if next.name == "await_event" {
		args += `,"message":"wait for check"`
	} else {
		args += `,"name":"read check output"`
	}
	if ms := next.yieldMS; ms != 0 {
		args += fmt.Sprintf(`,"yield_time_ms":%d`, ms)
	}
	var offset int64
	for _, r := range slices.Backward(reports) {
		if r.Stdout != nil {
			offset = r.NextOffset
			break
		}
	}
	if offset != 0 {
		args += fmt.Sprintf(`,"offset":%d`, offset)
	}
	if next.name == "await_event" || next.name == "read_output" {
		args += fmt.Sprintf(`,"max_output_tokens":%d`, agentsession.MaxOutputTokensLimit)
	}
	return args + "}"
}

func checkWorkspaceOperationHistory(ctx context.Context, t *testing.T, chat agentsessionv1connect.AgentChatServiceClient, input *agent.SubmitControlRequest, parked *agent.ConversationState, execution string, model *workspaceOperationModel) {
	t.Helper()
	page, err := chat.GetConversation(ctx, &agent.GetConversationRequest{ConversationId: input.GetConversationId(), CheckMessageIds: []string{input.GetMessageId()}})
	if !slices.Equal(harness.Must(t, page, err).GetRecordedMessageIds(), []string{input.GetMessageId()}) || page.GetNextBefore() != nil {
		t.Fatal("missing original input receipt or unexpected extra history")
	}
	var tools []*agent.ChatTool
	var users, answers []string
	for _, item := range page.GetItems() {
		if user := item.GetUser(); user != nil {
			users = append(users, user.GetMessageId())
		}
		if answer := item.GetFinalText(); answer != "" {
			answers = append(answers, answer)
		}
		if group := item.GetWork(); group != nil {
			work, err := chat.GetChatWork(ctx, &agent.GetChatWorkRequest{
				ConversationId: input.GetConversationId(), ExpectedRevertClock: page.GetState().GetRevertClock(),
				First: group.GetFirst(), Last: group.GetLast(),
			})
			if harness.Must(t, work, err).GetNextFirst() != nil {
				t.Fatal("unexpected additional work")
			}
			for _, entry := range work.GetItems() {
				if tool := entry.GetTool(); tool != nil {
					tools = append(tools, tool)
				}
			}
		}
	}
	if !slices.Equal(users, []string{input.GetMessageId()}) || !slices.Equal(answers, []string{model.answer}) || len(tools) != len(model.steps) {
		t.Fatalf("unexpected history: %d inputs, %d tool results, %d answers", len(users), len(tools), len(answers))
	}
	seen := make(map[string]bool)
	reports := make([]workspaceOperationReport, 0, len(tools))
	for i, tool := range tools {
		want := model.steps[i]
		id := tool.GetInstanceId()
		if id == "" || seen[id] || tool.GetName() != want.name || tool.GetIsError() != want.isError {
			t.Fatalf("history tool %d: wrong instance, name or error status", i+1)
		}
		seen[id] = true
		if parked != nil && i == 2 && id != parked.GetPendingTools()[0].GetInstanceId() {
			t.Fatal("the result did not settle the exact parked instance")
		}
		args, expected := jsontext.Value(tool.GetArgumentsJson()), jsontext.Value(model.arguments(reports))
		if args.Canonicalize() != nil || expected.Canonicalize() != nil || !slices.Equal(args, expected) {
			t.Fatalf("history tool %d: wrong invocation arguments", i+1)
		}
		report, problem := model.checkReport(tool.GetResultJson(), want, execution)
		if problem != "" {
			t.Fatalf("history tool %d: %s", i+1, problem)
		}
		reports = append(reports, report)
	}
}

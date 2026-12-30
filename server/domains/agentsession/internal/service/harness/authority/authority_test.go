package authority

import (
	"encoding/json/jsontext"
	"errors"
	"maps"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	workspaceID = "wks_01h2xcejqtf2nbrexx3vqjhp41"
	executionID = "exec_01h2xcejqtf2nbrexx3vqjhp42"
)

func startIntentEqual(a, b public.StartIntent) bool {
	return a.ActorID == b.ActorID && a.Script == b.Script && a.Interpreter == b.Interpreter && a.TTY == b.TTY && a.Directory == b.Directory &&
		a.DisplayName == b.DisplayName && maps.Equal(a.Env, b.Env)
}

func TestExecutionToolArguments(t *testing.T) {
	for raw, want := range map[string]StartArgs{
		`{"script":"  pwd  ","name":"Check working dir"}`:                                                       {Script: "  pwd  ", Name: "Check working dir", YieldTimeMS: 10_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"pwd","name":"Run pwd","yield_time_ms":0}`:                                                   {Script: "pwd", Name: "Run pwd", NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"pwd","name":"Run daemon","yield_time_ms":0,"notify_on_exit":false}`:                         {Script: "pwd", Name: "Run daemon", NotifyOnExit: false, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"pwd","yield_time_ms":1,"name":"dir"}`:                                                       {Script: "pwd", Name: "dir", YieldTimeMS: 1, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"pwd","name":"Long wait","yield_time_ms":300000}`:                                            {Script: "pwd", Name: "Long wait", YieldTimeMS: 300_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"pwd","name":"Timeout wait","timeout":120}`:                                                  {Script: "pwd", Name: "Timeout wait", YieldTimeMS: 120_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"print(1)","name":"Run py","interpreter":"python","workdir":"sub","max_output_tokens":2000}`: {Script: "print(1)", Interpreter: "python", Workdir: "sub", Name: "Run py", YieldTimeMS: 10_000, NotifyOnExit: true, MaxOutputTokens: 2000},
		`{"script":"echo hi","name":"Run bash","shell":"bash","tty":true}`:                                      {Script: "echo hi", Interpreter: "bash", TTY: true, Name: "Run bash", YieldTimeMS: 10_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"SELECT 1;","name":"Run SQL","executor":"pgsql"}`:                                            {Script: "SELECT 1;", Interpreter: "pgsql", Name: "Run SQL", YieldTimeMS: 10_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"env","name":"Inspect env","env":{"FOO":"bar","EMPTY":""}}`:                                  {Script: "env", Name: "Inspect env", Env: map[string]string{"FOO": "bar", "EMPTY": ""}, YieldTimeMS: 10_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens},
		`{"script":"env","name":"Check memoh env","env":{"MEMOH_SERVER":"https://example.org","MEMOH_TENANT":"selected","MEMOH_TEAM":"team"}}`: {
			Script: "env", Name: "Check memoh env", Env: map[string]string{"MEMOH_SERVER": "https://example.org", "MEMOH_TENANT": "selected", "MEMOH_TEAM": "team"}, YieldTimeMS: 10_000, NotifyOnExit: true, MaxOutputTokens: public.DefaultMaxOutputTokens,
		},
	} {
		if args, err := ParseStart(jsontext.Value(raw)); err != nil || !reflect.DeepEqual(args, want) {
			t.Errorf("start %s: %+v, %v", raw, args, err)
		}
	}
	for _, raw := range []string{
		`{}`, `{"cmd":"pwd"}`, `{"script":"pwd"}`, `{"script":"pwd","name":""}`, `{"script":"pwd","name":"   "}`,
		`{"script":"pwd","name":"line1\nline2"}`, `{"script":"pwd","name":"bad\tname"}`,
		`{"script":"  ","name":"x"}`, `{"script":null,"name":"x"}`, `{"script":"x\u0000","name":"x"}`, `{"script":"x","script":"y","name":"x"}`,
		`{"script":"x","name":"x","notify_on_exit":null}`, `{"script":"x","name":"x","notify_on_exit":"false"}`, `{"script":"x","name":"x","notify_on_exit":0}`,
		`{"script":"x","name":"x","env":null}`, `{"script":"x","name":"x","env":{"":"v"}}`, `{"script":"x","name":"x","env":{"A=B":"v"}}`,
		`{"script":"x","name":"x","env":{"A":null}}`, `{"script":"x","name":"x","env":{"A":"x\u0000"}}`, `{"script":"x","name":"x","env":{"A\u0000":"v"}}`,
		`{"script":"x","name":"x","env":[]}`, `{"script":"x","name":"x","env":{"A":"1","A":"2"}}`,
		`{"script":"x","name":"x","env":{"Path":"a","PATH":"b"}}`, `{"script":"x","name":"x","env":{"memohd_tool_socket":"x"}}`,
		`{"script":"x","name":"x","env":{"MEMOH_TOKEN":"x"}}`, `{"script":"x","name":"x","env":{"Memoh_Config":"x"}}`,
		`{"script":"x","name":"x","env":{"memoh_profile":"x"}}`, `{"script":"x","name":"x","env":{"memoh_NO_PROFILE":"0"}}`,
		`{"script":"x","name":"x","timeout":null}`, `{"script":"x","name":"x","timeout":-1}`, `{"script":"x","name":"x","timeout":0.5}`,
		`{"script":"x","name":"x","timeout":301}`, `{"script":"x","name":"x","timeout":1,"yield_time_ms":1000}`,
		`{"script":"x","name":"x","interpreter":"bash","shell":"zsh"}`, `{"command":"x","name":"x"}`, `{"script":"x","command":"x","name":"x"}`,
		`{"script":"x","name":"x","tty":null}`, `{"script":"x","name":"x","tty":"true"}`, `{"script":"x","name":"x","max_output_tokens":0}`,
		`{"script":"x","name":"x","executor":"pgsql","interpreter":"bash"}`,
		`{"script":"x","name":"x","wait_seconds":1}`, `{"script":"x","name":"x","offset":0}`,
		`{"script":"x","name":"x","stdout_offset":0}`, `{"script":"x","name":"x","stderr_offset":0}`,
		`{"script":"x","name":"x","yield_time_ms":null}`, `{"script":"x","name":"x","yield_time_ms":-1}`, `{"script":"x","name":"x","yield_time_ms":0.5}`,
		`{"script":"x","name":"x","yield_time_ms":300001}`, `{"script":"x","name":"x","yield_time_ms":"1"}`, `{"script":"x","name":"x","yield_time_ms":9223372036854775808}`,
		`{"script":"x","name":null}`, `{"script":"x","name":2}`, `{"script":"x","name":"x","actor_id":"other"}`,
		`{"script":"x","name":"x","workspace_id":"other"}`, `{"script":"x","name":"x","cwd":"/"}`, `{"script":"x","name":"x","dispatch_id":"chosen"}`,
		`{"script":"x","name":"x","worker_fence":"chosen"}`,
	} {
		if _, err := ParseStart(jsontext.Value(raw)); err == nil {
			t.Errorf("accepted start %s", raw)
		}
	}
	const wait = `{"execution_id":"` + executionID + `","message":"Wait for build"`
	if args, err := ParseAwait(jsontext.Value(wait + `}`)); err != nil || args != (AwaitArgs{ExecutionID: executionID, Message: "Wait for build", YieldTimeMS: 30_000, MaxOutputTokens: public.DefaultMaxOutputTokens}) {
		t.Fatalf("default wait: %+v, %v", args, err)
	}
	if args, err := ParseAwait(jsontext.Value(wait + `,"yield_time_ms":1}`)); err != nil || args != (AwaitArgs{ExecutionID: executionID, Message: "Wait for build", YieldTimeMS: 1, MaxOutputTokens: public.DefaultMaxOutputTokens}) {
		t.Fatalf("minimum wait: %+v, %v", args, err)
	}
	for _, raw := range []string{
		`{"execution_id":"` + executionID + `"}`,
		`{"execution_id":"` + executionID + `","message":""}`,
		`{"execution_id":"` + executionID + `","message":"line1\nline2"}`,
		wait + `,"yield_time_ms":300001}`, wait + `,"timeout":1}`, wait + `,"wait_seconds":1}`,
		wait + `,"yield_time_ms":null}`, wait + `,"yield_time_ms":0}`, wait + `,"yield_time_ms":-1}`,
		wait + `,"yield_time_ms":1.5}`, wait + `,"yield_time_ms":"1"}`, wait + `,"yield_time_ms":9223372036854775808}`,
		wait + `,"yield_time_ms":1,"event_ids":[]}`, `{"execution_id":"` + workspaceID + `","message":"Wait","yield_time_ms":1}`,
		wait + `,"yield_time_ms":1,"worker_fence":"chosen"}`,
		`{"execution_id":"exec_00000000000000000000000000","message":"Wait","yield_time_ms":1}`,
	} {
		if _, err := ParseAwait(jsontext.Value(raw)); err == nil {
			t.Errorf("accepted wait %s", raw)
		}
	}
}

func TestExecutionOutputArguments(t *testing.T) {
	const request = `{"execution_id":"` + executionID + `"`
	for fields, offset := range map[string]int64{
		``:                              0,
		`,"offset":17`:                  17,
		`,"offset":9223372036854775807`: math.MaxInt64,
		`,"offset":9007199254740993`:    9007199254740993,
	} {
		read, err := ParseReadOutput(jsontext.Value(request + `,"name":"Read build logs"` + fields + `}`))
		if err != nil || read != (ReadOutputArgs{ExecutionID: executionID, Name: "Read build logs", Offset: offset, MaxOutputTokens: public.DefaultMaxOutputTokens}) {
			t.Errorf("read %s: %+v, %v", fields, read, err)
		}
		wait, err := ParseAwait(jsontext.Value(request + `,"message":"Wait for build"` + fields + `,"yield_time_ms":300000}`))
		want := AwaitArgs{ExecutionID: executionID, Message: "Wait for build", YieldTimeMS: 300_000, Offset: offset, MaxOutputTokens: public.DefaultMaxOutputTokens}
		if err != nil || wait != want {
			t.Errorf("wait %s: %+v, %v", fields, wait, err)
		}
	}
	for _, raw := range []string{
		`{}`, `{"execution_id":null,"name":"Read"}`, `{"execution_id":"` + executionID + `"}`,
		`{"execution_id":"` + executionID + `","name":"bad\nname"}`,
		`{"execution_id":"` + workspaceID + `","name":"Read"}`,
		`{"execution_id":"exec_00000000000000000000000000","name":"Read"}`, request + `,"name":"Read","yield_time_ms":0}`,
	} {
		if _, err := ParseReadOutput(jsontext.Value(raw)); err == nil {
			t.Errorf("accepted read %s", raw)
		}
	}
	for _, fields := range []string{
		`"offset":null`, `"offset":-1`, `"offset":1.5`, `"offset":"1"`, `"offset":0,"offset":1`,
		`"offset":9223372036854775808`, `"stdout_offset":0`, `"stderr_offset":0`,
		`"script":"x"`, `"cmd":"x"`, `"actor_id":"other"`, `"workspace_id":"other"`, `"timeout":1`, `"wait_seconds":1`,
	} {
		if _, err := ParseReadOutput(jsontext.Value(request + `,"name":"Read",` + fields + `}`)); err == nil {
			t.Errorf("read accepted %s", fields)
		}
		if _, err := ParseAwait(jsontext.Value(request + `,"message":"Wait","yield_time_ms":1,` + fields + `}`)); err == nil {
			t.Errorf("wait accepted %s", fields)
		}
	}
}

func TestResolveWorkdirBoundaries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		bound, req, want string
		wantErr          bool
	}{
		{".", "", ".", false},
		{".", ".", ".", false},
		{".", "sub/dir", "sub/dir", false},
		{".", "../outside", "", true},
		{".", "/abs/path", "", true},
		{"/repo/app", "", "/repo/app", false},
		{"/repo/app", "sub", "/repo/app/sub", false},
		{"/repo/app", "/repo/app/sub", "/repo/app/sub", false},
		{"/repo/app", "/repo/other", "", true},
		{"/repo/app", "../other", "", true},
	} {
		got, err := ResolveWorkdir(tc.bound, tc.req)
		if (err != nil) != tc.wantErr || (!tc.wantErr && got != tc.want) {
			t.Errorf("ResolveWorkdir(%q, %q) = (%q, %v), want (%q, err=%t)", tc.bound, tc.req, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestWriteStdinArguments(t *testing.T) {
	t.Parallel()
	const request = `{"execution_id":"` + executionID + `"`
	for raw, want := range map[string]string{
		request + `,"name":"Confirm prompt","data":"yes\n"}`: "yes\n",
		request + `,"name":"Send spaces","data":"  "}`:       "  ",
		request + `,"name":"Send utf8","data":"é"}`:          "é",
	} {
		got, err := ParseWriteStdin(jsontext.Value(raw))
		if err != nil || got.ExecutionID != executionID || got.Data != want || got.Name == "" {
			t.Errorf("write_stdin %s: %+v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{
		`{}`, `null`, request + `}`, request + `,"data":"yes\n"}`,
		request + `,"name":"","data":"x"}`, request + `,"name":"a\nb","data":"x"}`,
		request + `,"name":"Send","data":""}`, request + `,"name":"Send","data":null}`,
		request + `,"name":"Send","data":1}`, request + `,"name":"Send","data":"a\u0000b"}`, request + `,"name":"Send","data":"\ud800"}`,
		request + `,"name":"Send","data":"x","data":"y"}`, request + `,"name":"Send","data":"x","extra":1}`,
		request + `,"name":"Send","data":"x","actor_id":"other"}`, request + `,"name":"Send","data":"x","yield_time_ms":1}`,
		`{"execution_id":"` + workspaceID + `","name":"Send","data":"x"}`,
		`{"execution_id":"exec_00000000000000000000000000","name":"Send","data":"x"}`,
	} {
		if _, err := ParseWriteStdin(jsontext.Value(raw)); err == nil {
			t.Errorf("accepted write_stdin %s", raw)
		}
	}
}

func TestStopExecutionArguments(t *testing.T) {
	t.Parallel()
	const request = `{"execution_id":"` + executionID + `"`
	if got, err := ParseStop(jsontext.Value(request + `,"name":"Stop server"}`)); err != nil || got != (StopArgs{ExecutionID: executionID, Name: "Stop server"}) {
		t.Fatalf("stop: %+v, %v", got, err)
	}
	for _, raw := range []string{
		`null`, `{}`, `[]`, `{"execution_id":"` + executionID + `"}`,
		request + `,"name":""}`, request + `,"name":"a\nb"}`,
		`{"execution_id":null,"name":"Stop"}`, `{"execution_id":1,"name":"Stop"}`, `{"execution_id":"","name":"Stop"}`,
		`{"execution_id":"` + workspaceID + `","name":"Stop"}`, `{"execution_id":"exec_00000000000000000000000000","name":"Stop"}`,
		`{"execution_id":"` + executionID + ` ","name":"Stop"}`, `{"ExecutionID":"` + executionID + `","name":"Stop"}`,
		request + `,"name":"Stop","execution_id":"` + executionID + `"}`, request + `,"name":"Stop"} {}`,
	} {
		if got, err := ParseStop(jsontext.Value(raw)); err == nil || got != (StopArgs{}) {
			t.Errorf("invalid stop %s returned %+v, %v", raw, got, err)
		}
	}
	for _, field := range []string{
		`"pid":42`, `"actor_id":"other"`, `"workspace_id":"other"`, `"cwd":"/"`, `"directory":"/"`,
		`"cmd":"pwd"`, `"script":"pwd"`, `"dispatch_id":"other"`, `"instance_id":"other"`, `"worker_fence":"other"`,
		`"offset":0`, `"stdout_offset":0`, `"stderr_offset":0`, `"yield_time_ms":0`, `"signal":"TERM"`, `"timeout":null`,
	} {
		if got, err := ParseStop(jsontext.Value(request + `,"name":"Stop",` + field + `}`)); err == nil || got != (StopArgs{}) {
			t.Errorf("stop with %s returned %+v, %v", field, got, err)
		}
	}
}

func TestApplyPatchArguments(t *testing.T) {
	t.Parallel()
	limit := strings.Repeat("\u00e9", 1<<19)
	for raw, want := range map[string]string{
		`{"name":"Patch a","patch":"  a\r\n+b\n"}`: "  a\r\n+b\n",
		`{"name":"Patch esc","patch":"\\u0000"}`:   `\u0000`,
		`{"name":"Large","patch":"` + limit + `"}`: limit,
	} {
		args, err := domain.ParsePatchArguments(jsontext.Value(raw))
		if err != nil || args != want {
			t.Fatalf("did not preserve %d decoded bytes: %v", len(want), err)
		}
	}
	for i, raw := range []string{
		``, `null`, `[]`, `{}`, `{"patch":"x"}`, `{"name":"","patch":"x"}`, `{"name":"a\nb","patch":"x"}`,
		`{"name":"Edit","Patch":"x"}`, `{"name":"Edit","patch":null}`, `{"name":"Edit","patch":false}`, `{"name":"Edit","patch":""}`,
		`{"name":"Edit","patch":"x","patch":"y"}`, `{"name":"Edit","patch":"x","\u0070atch":"x"}`, `{"name":"Edit","patch":"x"} {}`,
		`{"name":"Edit","patch":"x","directory":"other"}`, `{"name":"Edit","patch":"x","workspace_id":null}`, `{"name":"Edit","patch":"x","actor_id":"a"}`,
		`{"name":"Edit","patch":"x","execution_id":"e"}`, `{"name":"Edit","patch":"x","yield_time_ms":1}`, `{"name":"Edit","patch":"x\u0000y"}`,
		`{"name":"Edit","patch":"\ud800"}`, `{"name":"Edit","patch":"` + "\xff" + `"}`, `{"name":"Edit","patch":"` + limit + `a"}`,
	} {
		args, err := domain.ParsePatchArguments(jsontext.Value(raw))
		if err == nil || err.Error() != "invalid apply_patch arguments" || args != "" {
			t.Fatalf("invalid patch case %d must return only a generic error", i)
		}
	}
}

func startRequest(t *testing.T) (public.ExecutionRequest, store.TurnOwner, store.TurnSnapshotResult) {
	t.Helper()
	owner := store.TurnOwner{ActorID: uuid.NewV7(), ConversationID: uuid.NewV7()}
	tenant := uuid.NewV7()
	id, err := turncontrol.SessionID(tenant, owner.ActorID, owner.ConversationID.String())
	if err != nil {
		t.Fatal(err)
	}
	space, err := workspace.ParseWorkspaceID(workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := workspace.ParseExecutionID(executionID)
	if err != nil {
		t.Fatal(err)
	}
	req := public.ExecutionRequest{
		TenantID: tenant, SessionID: id, WorkspaceID: space, InstanceID: domain.NewToolInstanceID(),
		DispatchID: uuid.NewV7().String(), WorkerFence: store.TurnLease{Token: uuid.NewV4().String()}.WorkerFence(),
		ExecutionID: execution,
	}
	call := domain.PendingToolCall{
		CallID: "short", InstanceID: req.InstanceID, Kind: domain.PendingCallKindStartExecution, Name: "spawn_script",
		WorkspaceID: workspaceID, ExecutionID: executionID, DispatchID: req.DispatchID,
		Arguments: jsontext.Value(`{"script":"pwd","env":{"FOO":"bar"},"name":"location","yield_time_ms":0}`),
	}
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "model",
		Cwd: &domain.WorkspaceCwd{EnvironmentID: workspaceID, Path: "project"},
	}
	return req, owner, store.TurnSnapshotResult{
		Session:  domain.Session{ID: id, TenantID: tenant, TurnOpen: true},
		State:    domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{call}},
		Settings: domain.CommitRecord{Payload: settings}, HasSettings: true,
	}
}

func TestConnectIntentNeedsExactPendingToolButNoWorkspace(t *testing.T) {
	t.Parallel()
	start, owner, snapshot := startRequest(t)
	req := public.WorkspaceConnectRequest{
		TenantID: start.TenantID, SessionID: start.SessionID, InstanceID: start.InstanceID, WorkerFence: start.WorkerFence,
		ActorID: uuid.NewV7(), Name: "untrusted", Workdir: "untrusted", PowerShell: true,
	}
	snapshot.HasSettings = false
	snapshot.Settings = domain.CommitRecord{}
	call := domain.PendingToolCall{
		Kind: domain.PendingCallKindTool, Name: domain.WorkspaceConnectToolName, InstanceID: req.InstanceID, CallID: "provider",
		Arguments: jsontext.Value(`{"name":"device","workdir":" /project "}`),
	}
	snapshot.State.PendingCalls = []domain.PendingToolCall{call}
	got, err := connectIntent(req, owner, snapshot)
	if err != nil || got.ActorID != owner.ActorID || got.Name != "device" || got.Workdir != "/project" || got.PowerShell {
		t.Fatalf("expected persisted enrollment intent: %v", err)
	}
	for _, change := range []func(*domain.PendingToolCall){
		func(c *domain.PendingToolCall) { c.Name = "other" },
		func(c *domain.PendingToolCall) { c.InstanceID = domain.NewToolInstanceID() },
		func(c *domain.PendingToolCall) { c.Arguments = jsontext.Value(`{"name":"dev","extra":true}`) },
	} {
		bad := call
		change(&bad)
		snapshot.State.PendingCalls = []domain.PendingToolCall{bad}
		_, err = connectIntent(req, owner, snapshot)
		requireDenied(t, err)
	}
	snapshot.State.PendingCalls = []domain.PendingToolCall{call}
	snapshot.Session.TurnOpen = false
	_, err = connectIntent(req, owner, snapshot)
	requireDenied(t, err)
}

func requireDenied(t *testing.T, err error) {
	t.Helper()
	appErr, ok := errors.AsType[*apperr.Error](err)
	if !ok || appErr.Kind != apperr.KindPermissionDenied {
		t.Fatalf("expected permission denied, got %v", err)
	}
}

func requireNoIntent[T comparable](t *testing.T, got T, err error) {
	t.Helper()
	requireDenied(t, err)
	var zero T
	if got != zero {
		t.Fatal("denial exposed client intent")
	}
}

func TestWorkspaceOperationRequiresWorkerFence(t *testing.T) {
	req, _, _ := startRequest(t)
	if !req.Valid() || !req.Invocation.Valid() || !bindingFor(req.Invocation).Valid() {
		t.Fatal("rejected a lease digest")
	}
	for _, invalid := range []string{"", uuid.NewV4().String(), req.WorkerFence[:63], req.WorkerFence + "0", "z" + req.WorkerFence[1:]} {
		other := req
		other.WorkerFence = invalid
		if other.Valid() || other.Invocation.Valid() || bindingFor(other.Invocation).Valid() {
			t.Fatal("accepted an invalid worker fence")
		}
	}
}

func TestClientBindingRequiresAuthenticatedWorkspace(t *testing.T) {
	req, owner, snapshot := startRequest(t)
	snapshot.State = domain.AgentState{}
	binding := bindingFor(req.Invocation)
	got, err := resolveBinding(binding, owner, snapshot)
	if err != nil || got.owner != owner || got.directory != "project" || got.session != snapshot.Session {
		t.Fatalf("binding without pending tools: %v", err)
	}
	type fixture struct {
		req      public.BindingRequest
		owner    store.TurnOwner
		snapshot store.TurnSnapshotResult
	}
	for name, change := range map[string]func(*fixture){
		"tenant":       func(f *fixture) { f.req.TenantID = uuid.NewV7() },
		"session":      func(f *fixture) { f.req.SessionID = public.NewSessionID() },
		"workspace":    func(f *fixture) { f.req.WorkspaceID = workspace.NewWorkspaceID() },
		"actor":        func(f *fixture) { f.owner.ActorID = uuid.NewV7() },
		"conversation": func(f *fixture) { f.owner.ConversationID = uuid.NewV7() },
		"closed turn":  func(f *fixture) { f.snapshot.Session.TurnOpen = false },
		"no settings":  func(f *fixture) { f.snapshot.HasSettings = false },
		"unbound":      func(f *fixture) { f.snapshot.Settings.Payload = domain.LlmSettingsSnapshotPayload{} },
		"invalid cwd": func(f *fixture) {
			f.snapshot.Settings.Payload = domain.LlmSettingsSnapshotPayload{Cwd: &domain.WorkspaceCwd{EnvironmentID: workspaceID, Path: "project\x00other"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture{req: binding, owner: owner, snapshot: snapshot}
			change(&f)
			deniedBinding, bindErr := resolveBinding(f.req, f.owner, f.snapshot)
			requireNoIntent(t, deniedBinding, bindErr)
		})
	}
}

func TestWorkspaceOperationPatchUsesOnlyBoundInput(t *testing.T) {
	req, owner, snapshot := startRequest(t)
	inv := req.Invocation
	call := &snapshot.State.PendingCalls[0]
	call.Kind, call.Name, call.ExecutionID = domain.PendingCallKindApplyPatch, "apply_patch", ""
	call.Arguments = jsontext.Value(`{"name":"Update file","patch":"original\n"}`)
	binding, err := resolveBinding(bindingFor(inv), owner, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	patch := func() (public.PatchIntent, error) {
		pending, lookupErr := pendingCall(inv, snapshot.State.PendingCalls)
		if lookupErr != nil {
			return public.PatchIntent{}, lookupErr
		}
		return verifiedInvocation{verifiedBinding: binding, call: pending}.patch()
	}
	want := public.PatchIntent{ActorID: owner.ActorID, Directory: "project", Patch: "original\n"}
	if got, patchErr := patch(); !inv.Valid() || patchErr != nil || got != want {
		t.Fatalf("patch did not resolve the bound actor, directory and text: %v", patchErr)
	}
	if (public.ExecutionRequest{Invocation: inv}).Valid() {
		t.Fatal("accepted an empty execution ID")
	}
	v := verifiedInvocation{verifiedBinding: binding, call: *call}
	start, err := v.start()
	requireDenied(t, err)
	if !startIntentEqual(start, public.StartIntent{}) {
		t.Fatal("denial exposed start intent")
	}
	output, err := v.output()
	requireNoIntent(t, output, err)
	actor, err := v.stop()
	requireNoIntent(t, actor, err)
	actor, err = v.inspect()
	requireNoIntent(t, actor, err)
	for _, change := range []func(*public.Invocation){
		func(x *public.Invocation) { x.WorkerFence = "" },
		func(x *public.Invocation) { x.InstanceID = x.DispatchID[:8] },
		func(x *public.Invocation) { x.DispatchID = "" },
		func(x *public.Invocation) { x.WorkspaceID = workspace.WorkspaceID{} },
	} {
		other := inv
		change(&other)
		if other.Valid() {
			t.Fatal("accepted a malformed patch invocation")
		}
	}
	original := *call
	for _, change := range []func(*domain.PendingToolCall){
		func(c *domain.PendingToolCall) { c.WorkspaceID = "wks_01h2xcejqtf2nbrexx3vqjhp43" },
		func(c *domain.PendingToolCall) { c.ExecutionID = executionID },
		func(c *domain.PendingToolCall) { c.DispatchID = domain.NewToolInstanceID() },
		func(c *domain.PendingToolCall) { c.InstanceID = domain.NewToolInstanceID() },
		func(c *domain.PendingToolCall) { c.Kind = domain.PendingCallKindTool },
		func(c *domain.PendingToolCall) { c.Arguments = jsontext.Value(`{"patch":"x","directory":"other"}`) },
	} {
		*call = original
		change(call)
		got, patchErr := patch()
		requireNoIntent(t, got, patchErr)
	}
}

func TestWorkspaceOperationOnlyResolvesCurrentInvocation(t *testing.T) {
	req, owner, snapshot := startRequest(t)
	binding, err := resolveBinding(bindingFor(req.Invocation), owner, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	call, err := pendingCall(req.Invocation, snapshot.State.PendingCalls)
	if err != nil {
		t.Fatal(err)
	}
	v := verifiedInvocation{verifiedBinding: binding, call: call}
	want := public.StartIntent{ActorID: owner.ActorID, Script: "pwd", Env: map[string]string{"FOO": "bar"}, Directory: "project", DisplayName: "location"}
	if got, startErr := v.start(); !req.Valid() || startErr != nil || !startIntentEqual(got, want) {
		t.Fatalf("start: %+v, %v", got, startErr)
	}
	actor, err := v.inspect()
	requireNoIntent(t, actor, err)
	patch, err := v.patch()
	requireNoIntent(t, patch, err)
	for name, change := range map[string]func(*public.Invocation){
		"provider ID instead of instance": func(x *public.Invocation) { x.InstanceID = "short" },
		"reused provider ID":              func(x *public.Invocation) { x.InstanceID = domain.NewToolInstanceID() },
		"dispatch":                        func(x *public.Invocation) { x.DispatchID = uuid.NewV7().String() },
		"workspace":                       func(x *public.Invocation) { x.WorkspaceID = workspace.NewWorkspaceID() },
	} {
		t.Run(name, func(t *testing.T) {
			other := req.Invocation
			change(&other)
			_, lookupErr := pendingCall(other, snapshot.State.PendingCalls)
			requireDenied(t, lookupErr)
		})
	}
	for _, kind := range []domain.PendingCallKind{"", "unknown", domain.PendingCallKindTool} {
		snapshot.State.PendingCalls[0].Kind = kind
		_, lookupErr := pendingCall(req.Invocation, snapshot.State.PendingCalls)
		requireDenied(t, lookupErr)
	}
}

func TestWorkspaceOperationWaitNeverRestarts(t *testing.T) {
	_, owner, snapshot := startRequest(t)
	v := verifiedInvocation{owner: owner, call: snapshot.State.PendingCalls[0]}
	v.call.Kind = domain.PendingCallKindAwaitExecution
	start, err := v.start()
	requireDenied(t, err)
	if !startIntentEqual(start, public.StartIntent{}) {
		t.Fatal("denial exposed start intent")
	}
	if actor, inspectErr := v.inspect(); inspectErr != nil || actor != owner.ActorID {
		t.Fatalf("inspect after start: %+v, %v", actor, inspectErr)
	}
	v.call.Kind, v.call.Name = domain.PendingCallKindAwaitEvent, "await_event"
	v.call.TimeoutAt = new(time.Now().Add(time.Second))
	v.call.Arguments = jsontext.Value(`{"execution_id":"` + executionID + `","message":"Wait for script","yield_time_ms":1000,"offset":9}`)
	if actor, inspectErr := v.inspect(); inspectErr != nil || actor != owner.ActorID {
		t.Fatalf("inspect explicit wait: %+v, %v", actor, inspectErr)
	}
	want := public.OutputIntent{ActorID: owner.ActorID, Offset: 9}
	if got, readErr := v.output(); readErr != nil || got != want {
		t.Fatalf("read explicit wait: %+v, %v", got, readErr)
	}
	v.call.ExecutionID = "exec_01h2xcejqtf2nbrexx3vqjhp43"
	actor, err := v.inspect()
	requireNoIntent(t, actor, err)
	output, err := v.output()
	requireNoIntent(t, output, err)
}

func TestWorkspaceOperationStopRequiresDedicatedDispatch(t *testing.T) {
	t.Parallel()
	req, owner, snapshot := startRequest(t)
	start := snapshot.State.PendingCalls[0]
	stop := domain.PendingToolCall{
		Kind: domain.PendingCallKindStopExecution, Name: "stop_execution", CallID: start.CallID,
		InstanceID: domain.NewToolInstanceID(), DispatchID: uuid.NewV7().String(),
		WorkspaceID: workspaceID, ExecutionID: executionID, Arguments: jsontext.Value(`{"execution_id":"` + executionID + `","name":"Stop script"}`),
	}
	binding := verifiedBinding{owner: owner}
	for _, kind := range []domain.PendingCallKind{domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution, domain.PendingCallKindAwaitEvent, domain.PendingCallKindReadOutput} {
		sibling := start
		sibling.Kind = kind
		if kind == domain.PendingCallKindAwaitEvent || kind == domain.PendingCallKindReadOutput {
			sibling.Name, sibling.Arguments = string(kind), stop.Arguments
		}
		if kind == domain.PendingCallKindAwaitEvent {
			sibling.TimeoutAt = new(time.Now().Add(time.Second))
		}
		snapshot.State.PendingCalls = []domain.PendingToolCall{sibling, stop}
		call, err := pendingCall(req.Invocation, snapshot.State.PendingCalls)
		if err != nil {
			t.Fatal(err)
		}
		actor, err := (verifiedInvocation{verifiedBinding: binding, call: call}).stop()
		requireNoIntent(t, actor, err)
	}
	req.InstanceID, req.DispatchID = stop.InstanceID, stop.DispatchID
	v := verifiedInvocation{verifiedBinding: binding, call: stop}
	deniedStart, err := v.start()
	requireDenied(t, err)
	if !startIntentEqual(deniedStart, public.StartIntent{}) {
		t.Fatal("denial exposed start intent")
	}
	output, err := v.output()
	requireNoIntent(t, output, err)
	patch, err := v.patch()
	requireNoIntent(t, patch, err)
	for name, resolve := range map[string]func(verifiedInvocation) (uuid.UUID, error){
		"stop": verifiedInvocation.stop, "inspect": verifiedInvocation.inspect,
	} {
		if got, resolveErr := resolve(v); !req.Valid() || resolveErr != nil || got != owner.ActorID {
			t.Fatalf("%s must only resolve the actor: %+v, %v", name, got, resolveErr)
		}
		for _, change := range []func(*domain.PendingToolCall){
			func(c *domain.PendingToolCall) { c.Name = "read_output" },
			func(c *domain.PendingToolCall) { c.InstanceID = start.InstanceID },
			func(c *domain.PendingToolCall) { c.DispatchID = start.DispatchID },
			func(c *domain.PendingToolCall) { c.ExecutionID = "exec_01h2xcejqtf2nbrexx3vqjhp43" },
			func(c *domain.PendingToolCall) { c.WorkspaceID = "wks_01h2xcejqtf2nbrexx3vqjhp43" },
			func(c *domain.PendingToolCall) {
				c.Arguments = jsontext.Value(`{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp43"}`)
			},
			func(c *domain.PendingToolCall) {
				c.Arguments = jsontext.Value(`{"execution_id":"` + executionID + `","cmd":"pwd"}`)
			},
		} {
			snapshot.State.PendingCalls[1] = stop
			change(&snapshot.State.PendingCalls[1])
			call, lookupErr := pendingCall(req.Invocation, snapshot.State.PendingCalls)
			if lookupErr != nil {
				requireDenied(t, lookupErr)
				continue
			}
			got, resolveErr := resolve(verifiedInvocation{verifiedBinding: binding, call: call})
			requireNoIntent(t, got, resolveErr)
		}
	}
}

func TestWorkspaceOperationReadOutputUsesExactDispatch(t *testing.T) {
	req, owner, snapshot := startRequest(t)
	v := verifiedInvocation{owner: owner, call: snapshot.State.PendingCalls[0]}
	for _, kind := range []domain.PendingCallKind{domain.PendingCallKindStartExecution, domain.PendingCallKindAwaitExecution} {
		v.call.Kind = kind
		if got, err := v.output(); err != nil || got != (public.OutputIntent{ActorID: owner.ActorID}) {
			t.Fatalf("read %s exposed start intent: %+v, %v", kind, got, err)
		}
	}
	read := domain.PendingToolCall{
		Kind: domain.PendingCallKindReadOutput, Name: "read_output", CallID: "read",
		InstanceID: domain.NewToolInstanceID(), DispatchID: uuid.NewV7().String(),
		WorkspaceID: workspaceID, ExecutionID: executionID,
		Arguments: jsontext.Value(`{"execution_id":"` + executionID + `","name":"Read logs","offset":41}`),
	}
	snapshot.State.PendingCalls = append(snapshot.State.PendingCalls, read)
	req.InstanceID = read.InstanceID
	_, err := pendingCall(req.Invocation, snapshot.State.PendingCalls) // The sibling's dispatch cannot authorize this read.
	requireDenied(t, err)
	req.DispatchID = read.DispatchID
	v.call, err = pendingCall(req.Invocation, snapshot.State.PendingCalls)
	if err != nil {
		t.Fatal(err)
	}
	want := public.OutputIntent{ActorID: owner.ActorID, Offset: 41}
	if got, outputErr := v.output(); outputErr != nil || got != want {
		t.Fatalf("read: %+v, %v", got, outputErr)
	}
	start, err := v.start()
	requireDenied(t, err)
	if !startIntentEqual(start, public.StartIntent{}) {
		t.Fatal("denial exposed start intent")
	}
	actor, err := v.inspect()
	requireNoIntent(t, actor, err)
	actor, err = v.stop()
	requireNoIntent(t, actor, err)
	snapshot.State.PendingCalls[1].Name = "await_event"
	_, err = pendingCall(req.Invocation, snapshot.State.PendingCalls)
	requireDenied(t, err)
	for _, raw := range []string{
		`{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp43"}`,
		`{"execution_id":"` + executionID + `","offset":null}`,
		`{"execution_id":"` + executionID + `","script":"pwd"}`,
	} {
		v.call.Arguments = jsontext.Value(raw)
		got, readErr := v.output()
		requireNoIntent(t, got, readErr)
	}
}

func TestWorkspaceOperationWriteStdinUsesExactDispatch(t *testing.T) {
	t.Parallel()
	req, owner, snapshot := startRequest(t)
	write := domain.PendingToolCall{
		Kind: domain.PendingCallKindWriteStdin, Name: "write_stdin", CallID: "write",
		InstanceID: domain.NewToolInstanceID(), DispatchID: uuid.NewV7().String(),
		WorkspaceID: workspaceID, ExecutionID: executionID,
		Arguments: jsontext.Value(`{"execution_id":"` + executionID + `","name":"Send input","data":"hello"}`),
	}
	snapshot.State.PendingCalls = append(snapshot.State.PendingCalls, write)
	req.InstanceID, req.DispatchID = write.InstanceID, write.DispatchID
	call, err := pendingCall(req.Invocation, snapshot.State.PendingCalls)
	if err != nil {
		t.Fatal(err)
	}
	v := verifiedInvocation{owner: owner, call: call}
	got, err := v.input()
	if err != nil || got.ActorID != owner.ActorID || string(got.Data) != "hello" {
		t.Fatalf("write_stdin intent: %+v, %v", got, err)
	}
	start, err := v.start()
	requireDenied(t, err)
	if !startIntentEqual(start, public.StartIntent{}) {
		t.Fatal("write_stdin exposed start intent")
	}
	output, err := v.output()
	requireNoIntent(t, output, err)
	actor, err := v.inspect()
	requireNoIntent(t, actor, err)
	actor, err = v.stop()
	requireNoIntent(t, actor, err)
	patch, err := v.patch()
	requireNoIntent(t, patch, err)
	for _, raw := range []string{
		`{"execution_id":"exec_01h2xcejqtf2nbrexx3vqjhp43","data":"hello"}`,
		`{"execution_id":"` + executionID + `","data":""}`,
		`{"execution_id":"` + executionID + `","data":"hello","extra":1}`,
	} {
		v.call.Arguments = jsontext.Value(raw)
		bad, badErr := v.input()
		requireDenied(t, badErr)
		if bad.ActorID != uuid.Nil() || len(bad.Data) != 0 {
			t.Fatal("denied write_stdin exposed intent")
		}
	}
}

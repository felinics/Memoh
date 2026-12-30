package runner

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

type ordinaryBatchMachine struct {
	domain.AgentStateMachine
	state       domain.AgentState
	singleCalls []domain.PendingToolCall
	singleRes   []domain.ToolResult
	batches     [][]store.PendingToolSettlement
	commits     int64
}

func (m *ordinaryBatchMachine) CompleteToolCall(_ context.Context, call domain.PendingToolCall, res domain.ToolResult) (int64, error) {
	m.commits++
	m.singleCalls = append(m.singleCalls, call)
	m.singleRes = append(m.singleRes, res)
	m.dropCalls(call)
	return m.commits, nil
}

func (m *ordinaryBatchMachine) CompleteToolCalls(_ context.Context, settlements []store.PendingToolSettlement) (int64, error) {
	m.commits++
	m.batches = append(m.batches, append([]store.PendingToolSettlement(nil), settlements...))
	for _, st := range settlements {
		m.dropCalls(st.ExpectedCall)
	}
	return m.commits, nil
}

func (m *ordinaryBatchMachine) dropCalls(target domain.PendingToolCall) {
	rem := m.state.PendingCalls[:0]
	for _, c := range m.state.PendingCalls {
		if c.InstanceID == target.InstanceID && c.CallID == target.CallID {
			continue
		}
		rem = append(rem, c)
	}
	m.state.PendingCalls = rem
	if len(rem) == 0 {
		m.state.Stage = domain.StateStageToolCompleted
		return
	}
	for _, c := range rem {
		if !c.IsAwaitCall() {
			m.state.Stage = domain.StateStageToolPending
			return
		}
	}
	m.state.Stage = domain.StateStageAwaitPending
}

func TestWorkspaceConnectToolSchema(t *testing.T) {
	t.Parallel()
	tool := workspaceConnectTool()
	if tool.Name != workspaceConnectToolName {
		t.Fatalf("tool name = %q, want %q", tool.Name, workspaceConnectToolName)
	}
	if domain.ToolKind(tool.Name) != domain.PendingCallKindTool {
		t.Fatalf("ToolKind(%q) = %q, want %q", tool.Name, domain.ToolKind(tool.Name), domain.PendingCallKindTool)
	}
	var schema struct {
		Type       string                    `json:"type"`
		Properties map[string]jsontext.Value `json:"properties"`
		Required   []string                  `json:"required"`
		Additional *bool                     `json:"additionalProperties"`
	}
	if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
		t.Fatalf("unmarshal workspace_connect schema: %v", err)
	}
	if schema.Type != "object" || len(schema.Properties) != 3 || len(schema.Required) != 1 || schema.Required[0] != "name" || schema.Additional == nil || *schema.Additional {
		t.Fatalf("unexpected workspace_connect schema: %+v", schema)
	}
	if _, ok := schema.Properties["name"]; !ok {
		t.Fatal("schema missing required name property")
	}
	if _, ok := schema.Properties["powershell"]; !ok {
		t.Fatal("missing PowerShell option")
	}
	if _, ok := schema.Properties["workdir"]; !ok {
		t.Fatal("schema missing optional workdir property")
	}
}

func TestWorkspaceConnectOrdinaryResultValidationAndUnwired(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()

	// Without an issuer wired, returns a clear error directing to /settings/workspaces.
	for _, raw := range []string{`{"name":"dev-mac"}`, `{"name":"dev-mac","workdir":"/work"}`, ` { "name" : "Connect local workspace" } `} {
		call := domain.PendingToolCall{InstanceID: "i1", CallID: "c1", Name: workspaceConnectToolName, Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(raw)}
		res := ordinaryToolResult(tenant, call)
		if err := res.Validate(); err != nil || !res.IsError {
			t.Fatalf("args=%q: expected error when unwired, got %+v err=%v", raw, res, err)
		}
		var out workspaceConnectOutput
		if err := json.Unmarshal(res.Output, &out); err != nil {
			t.Fatalf("args=%q: unmarshal output: %v", raw, err)
		}
		if out.Error != workspaceConnectUnavailable {
			t.Fatalf("args=%q: error = %q, want %q", raw, out.Error, workspaceConnectUnavailable)
		}
	}

	// Reject unknown fields and non-object JSON without echoing values.
	for _, raw := range []string{
		``,
		`   `,
		`{}`,
		`{"name":""}`,
		`{"name":"line1\nline2"}`,
		`null`,
		`[]`,
		`"text"`,
		`{} {}`,
		`{"server":"https://evil.example"}`,
		`{"team":"tnt_01j00000000000000000000000"}`,
		`{"user_code":"SECRET-CODE"}`,
		`{"approve":true}`,
		`{"name":"Connect","approve":true}`,
		`{"name":"Connect","powershell":"yes"}`,
	} {
		call := domain.PendingToolCall{InstanceID: "i1", CallID: "c1", Name: workspaceConnectToolName, Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(raw)}
		res := ordinaryToolResult(tenant, call)
		if err := res.Validate(); err != nil || !res.IsError {
			t.Fatalf("args=%q: expected error, got %+v err=%v", raw, res, err)
		}
		var out workspaceConnectOutput
		if err := json.Unmarshal(res.Output, &out); err != nil {
			t.Fatalf("args=%q: unmarshal error output: %v", raw, err)
		}
		if out.Command != "" || out.TenantID != "" || out.Error != workspaceConnectInvalidArgs {
			t.Fatalf("args=%q: unexpected error output %+v", raw, out)
		}
		for _, leaked := range []string{"evil.example", "tnt_01j00000000000000000000000", "SECRET-CODE"} {
			if strings.Contains(string(res.Output), leaked) {
				t.Fatalf("args=%q: error output leaked %q", raw, leaked)
			}
		}
	}

	// Reject secret markers in name and workdir without echoing values.
	for _, raw := range []string{
		`{"name":"mc_enr_live_secret"}`,
		`{"name":"mc_wk_live_secret"}`,
		`{"name":"Connect","workdir":"/work/mc_enr_live_secret"}`,
		`{"name":"Connect","workdir":"/work/mc_wk_live_secret"}`,
	} {
		call := domain.PendingToolCall{InstanceID: "i1", CallID: "c1", Name: workspaceConnectToolName, Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(raw)}
		res := ordinaryToolResult(tenant, call)
		if err := res.Validate(); err != nil || !res.IsError {
			t.Fatalf("args=%q: expected error, got %+v err=%v", raw, res, err)
		}
		if strings.Contains(string(res.Output), "mc_enr_") || strings.Contains(string(res.Output), "mc_wk_") {
			t.Fatalf("args=%q: error output leaked secret marker: %s", raw, string(res.Output))
		}
	}

	call := domain.PendingToolCall{InstanceID: "i1", CallID: "c1", Name: workspaceConnectToolName, Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"name":"Get connect command"}`)}
	res := ordinaryToolResult(uuid.Nil(), call)
	if err := res.Validate(); err != nil || !res.IsError {
		t.Fatalf("nil tenant: expected error, got %+v err=%v", res, err)
	}
	var missing workspaceConnectOutput
	if err := json.Unmarshal(res.Output, &missing); err != nil || missing.Error != workspaceConnectMissingTenant {
		t.Fatalf("nil tenant: unexpected output %+v err=%v", missing, err)
	}
}

func TestWorkspaceConnectSingleBatchAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant := uuid.NewV7()
	actor := uuid.NewV7()
	wantTeam := iampub.FormatTenantID(tenant)
	wantTarget := clientdist.InstallTarget{
		BaseURL:          "https://releases.example.test/cli",
		Version:          "2.3.4",
		POSIXScriptSHA:   strings.Repeat("a", 64),
		WindowsScriptSHA: strings.Repeat("b", 64),
	}
	wantCmd, err := connectcommand.FormatPowerShell(wantTarget, "http://localhost:18080", "/repo", false)
	if err != nil {
		t.Fatal(err)
	}

	var gotReq public.WorkspaceConnectRequest
	issuer := func(_ context.Context, req public.WorkspaceConnectRequest) (public.WorkspaceConnectCommand, error) {
		gotReq = req
		return public.WorkspaceConnectCommand{
			Command:      wantCmd,
			ServerOrigin: "http://localhost:18080",
			Name:         req.Name,
		}, nil
	}

	wcCall := domain.PendingToolCall{
		InstanceID: "i-wc", CallID: "c-wc", Name: workspaceConnectToolName,
		Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"name":"dev-box","workdir":"/repo","powershell":true}`),
	}

	// Single settlement with explicit session actor override in test via issuer + direct turn helper.
	singleTurn := &turn{
		session:                domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		lease:                  store.TurnLease{TurnKey: store.TurnKey{TenantID: tenant}},
		requestIndex:           1,
		workspaceConnectIssuer: issuer,
		sessionActorOverride:   actor,
	}
	singleMachine := &ordinaryBatchMachine{
		state: domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{wcCall}},
	}
	if err := singleTurn.step(ctx, singleMachine, singleMachine.state); err != nil {
		t.Fatalf("single step: %v", err)
	}
	if len(singleMachine.batches) != 0 || len(singleMachine.singleCalls) != 1 {
		t.Fatalf("single calls=%+v batches=%d", singleMachine.singleCalls, len(singleMachine.batches))
	}
	var singleOut map[string]any
	if err := json.Unmarshal(singleMachine.singleRes[0].Output, &singleOut); err != nil || singleMachine.singleRes[0].IsError {
		t.Fatalf("single result = %+v (err=%v)", singleOut, err)
	}
	if singleOut["command"] != wantCmd || singleOut["tenant_id"] != wantTeam || singleOut["server_origin"] != "http://localhost:18080" || singleOut["next_step"] != connectcommand.AgentNextStep {
		t.Fatalf("single output = %+v", singleOut)
	}
	for _, forbidden := range []string{"enrollment_id", "expires_at", "token", "credential_token"} {
		if _, exists := singleOut[forbidden]; exists {
			t.Fatalf("workspace_connect output must omit %q: %+v", forbidden, singleOut)
		}
	}
	if gotReq.TenantID != tenant || gotReq.ActorID != actor || gotReq.Name != "dev-box" || gotReq.Workdir != "/repo" || !gotReq.PowerShell {
		t.Fatalf("issuer request = %+v", gotReq)
	}
	if gotReq.SessionID != singleTurn.session.ID || gotReq.InstanceID != wcCall.InstanceID || gotReq.WorkerFence != singleTurn.lease.WorkerFence() {
		t.Fatal("issuer missing pending call identity")
	}

	// Runner must reject legacy secret-bearing responses carrying enrollment metadata.
	legacyIssuer := func(_ context.Context, req public.WorkspaceConnectRequest) (public.WorkspaceConnectCommand, error) {
		return public.WorkspaceConnectCommand{
			EnrollmentID: "wen_01j9bjq7rkf0tbgt3a5c7w2ncd",
			Command:      wantCmd,
			ServerOrigin: "http://localhost:18080",
			Name:         req.Name,
		}, nil
	}
	legacyTurn := &turn{
		session:                domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		lease:                  store.TurnLease{TurnKey: store.TurnKey{TenantID: tenant}},
		requestIndex:           1,
		workspaceConnectIssuer: legacyIssuer,
		sessionActorOverride:   actor,
	}
	legacyMachine := &ordinaryBatchMachine{
		state: domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{wcCall}},
	}
	if err := legacyTurn.step(ctx, legacyMachine, legacyMachine.state); err != nil {
		t.Fatalf("legacy step: %v", err)
	}
	if len(legacyMachine.singleRes) != 1 || !legacyMachine.singleRes[0].IsError || strings.Contains(string(legacyMachine.singleRes[0].Output), "wen_") {
		t.Fatalf("legacy enrollment response must fail closed without leaking ID: %+v", legacyMachine.singleRes)
	}

	// Mismatched lease tenant fails closed.
	mismatchTurn := &turn{
		session:                domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		lease:                  store.TurnLease{TurnKey: store.TurnKey{TenantID: uuid.NewV7()}},
		requestIndex:           1,
		workspaceConnectIssuer: issuer,
		sessionActorOverride:   actor,
	}
	mismatchMachine := &ordinaryBatchMachine{
		state: domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{wcCall}},
	}
	if err := mismatchTurn.step(ctx, mismatchMachine, mismatchMachine.state); err != nil {
		t.Fatalf("mismatch step: %v", err)
	}
	if len(mismatchMachine.singleRes) != 1 || !mismatchMachine.singleRes[0].IsError {
		t.Fatalf("mismatched tenant must fail closed: %+v", mismatchMachine.singleRes)
	}

	// Batch settlement with valid workspace_connect, invalid workspace_connect, unknown tool, and invalid await_event.
	invalidWC := domain.PendingToolCall{
		InstanceID: "i-wc-bad", CallID: "c-wc-bad", Name: workspaceConnectToolName,
		Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{"approve":true}`),
	}
	unknownCall := domain.PendingToolCall{
		InstanceID: "i-unk", CallID: "c-unk", Name: "unknown",
		Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{}`),
	}
	invalidAwait := domain.PendingToolCall{
		InstanceID: "i-aw-bad", CallID: "c-aw-bad", Name: domain.AwaitEventToolName,
		Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{}`),
	}
	wantBatch := []domain.PendingToolCall{wcCall, invalidWC, unknownCall, invalidAwait}
	batchTurn := &turn{
		session:                domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		lease:                  store.TurnLease{TurnKey: store.TurnKey{TenantID: tenant}},
		requestIndex:           1,
		workspaceConnectIssuer: issuer,
		sessionActorOverride:   actor,
	}
	batchMachine := &ordinaryBatchMachine{
		state: domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: append([]domain.PendingToolCall(nil), wantBatch...)},
	}
	if err := batchTurn.step(ctx, batchMachine, batchMachine.state); err != nil {
		t.Fatalf("batch step: %v", err)
	}
	if len(batchMachine.batches) != 1 || len(batchMachine.batches[0]) != len(wantBatch) {
		t.Fatalf("batches = %+v", batchMachine.batches)
	}
	got := batchMachine.batches[0]
	var batchOut workspaceConnectOutput
	if err := json.Unmarshal(got[0].Result.Output, &batchOut); err != nil || got[0].Result.IsError || batchOut.Command != wantCmd {
		t.Fatalf("batch[0] = %+v (err=%v), want %q", batchOut, err, wantCmd)
	}
	if !got[1].Result.IsError || !got[2].Result.IsError || !got[3].Result.IsError {
		t.Fatalf("expected errors for invalid/unknown/await siblings: %+v", got[1:])
	}

	// Recovery treats unbound workspace_connect as an ordinary pending call to cancel, never park or dispatch.
	pendingState := domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{wcCall}}
	if !needsRecovery(pendingState, false) || !needsRecovery(pendingState, true) || pendingState.CanPark(true) {
		t.Fatalf("workspace_connect pending state must require recovery and never park: %+v", pendingState)
	}
}

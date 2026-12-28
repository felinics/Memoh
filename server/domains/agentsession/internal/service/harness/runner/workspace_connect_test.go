package runner

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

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
	m.removePending(call.InstanceID)
	return m.commits, nil
}

func (m *ordinaryBatchMachine) CompleteToolCalls(_ context.Context, settlements []store.PendingToolSettlement) (int64, error) {
	m.commits++
	m.batches = append(m.batches, settlements)
	for _, s := range settlements {
		m.removePending(s.ExpectedCall.InstanceID)
	}
	return m.commits, nil
}

func (m *ordinaryBatchMachine) removePending(instanceID string) {
	rem := make([]domain.PendingToolCall, 0, len(m.state.PendingCalls))
	for _, c := range m.state.PendingCalls {
		if c.InstanceID != instanceID {
			rem = append(rem, c)
		}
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
	if schema.Type != "object" || len(schema.Properties) != 0 || len(schema.Required) != 0 || schema.Additional == nil || *schema.Additional {
		t.Fatalf("unexpected workspace_connect schema: %+v", schema)
	}
	for _, phrase := range []string{
		"this session's team only",
		"no arguments",
		"/settings/workspaces",
		"workspaces are enabled for this team",
		"team administrator",
		"does not check or claim",
		"pairing request exists",
		"device is online",
		"HTTPS",
		"absolute working directory",
		"current directory",
		"without auto-confirm",
		"trusted browser",
		"pairing codes, proofs, or machine credentials to the model",
	} {
		if !strings.Contains(strings.ToLower(tool.Description), strings.ToLower(phrase)) {
			t.Errorf("tool description missing %q: %q", phrase, tool.Description)
		}
	}
}

func TestWorkspaceConnectOrdinaryResult(t *testing.T) {
	t.Parallel()
	tenant := uuid.NewV7()
	wantTeam := iampub.FormatTenantID(tenant)
	wantCmd := "memoh-client daemon connect --server <https-origin> --team " + wantTeam

	for _, raw := range []string{"", "   ", "{}", " { } "} {
		call := domain.PendingToolCall{InstanceID: "i1", CallID: "c1", Name: workspaceConnectToolName, Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(raw)}
		res := ordinaryToolResult(tenant, call)
		if err := res.Validate(); err != nil || res.IsError {
			t.Fatalf("args=%q: unexpected error result=%+v err=%v", raw, res, err)
		}
		var out workspaceConnectOutput
		if err := json.Unmarshal(res.Output, &out); err != nil {
			t.Fatalf("args=%q: unmarshal output: %v", raw, err)
		}
		if out.Command != wantCmd || out.TenantID != wantTeam || out.Error != "" {
			t.Fatalf("args=%q: got %+v, want command=%q tenant_id=%q", raw, out, wantCmd, wantTeam)
		}
		if !strings.Contains(out.ServerHint, "<https-origin>") || !strings.Contains(strings.ToLower(out.ServerHint), "https origin") {
			t.Fatalf("args=%q: server_hint must tell human to fill trusted HTTPS origin: %q", raw, out.ServerHint)
		}
		for _, forbidden := range []string{"--yes", "localhost", "127.0.0.1", "MEMOHD_TOKEN"} {
			if strings.Contains(string(res.Output), forbidden) {
				t.Errorf("args=%q: output must not contain %q: %s", raw, forbidden, string(res.Output))
			}
		}
		for _, required := range []string{
			"this session's team",
			"does not mean workspaces are enabled or available",
			"pairing request has been started",
			"device is online",
			"confirm in /settings/workspaces that workspaces are enabled for this team",
			"contact a team administrator",
			"absolute working directory",
			"current directory",
			"no auto-confirm",
			"trusted browser",
			"never send pairing codes, proofs, or machine credentials to the model",
		} {
			if !strings.Contains(strings.ToLower(out.NextStep), required) {
				t.Errorf("args=%q: next_step missing %q: %q", raw, required, out.NextStep)
			}
		}
	}

	for _, raw := range []string{
		`null`,
		`[]`,
		`"text"`,
		`{} {}`,
		`{"server":"https://evil.example"}`,
		`{"team":"tnt_01j00000000000000000000000"}`,
		`{"user_code":"SECRET-CODE"}`,
		`{"approve":true}`,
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

	call := domain.PendingToolCall{InstanceID: "i1", CallID: "c1", Name: workspaceConnectToolName, Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{}`)}
	res := ordinaryToolResult(uuid.Nil(), call)
	if err := res.Validate(); err != nil || !res.IsError {
		t.Fatalf("nil tenant: expected error, got %+v err=%v", res, err)
	}
	var missing workspaceConnectOutput
	if err := json.Unmarshal(res.Output, &missing); err != nil || missing.Command != "" || missing.TenantID != "" || missing.Error != workspaceConnectMissingTenant {
		t.Fatalf("nil tenant: unexpected output %+v err=%v", missing, err)
	}
}

func TestWorkspaceConnectSingleBatchAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant := uuid.NewV7()
	wantTeam := iampub.FormatTenantID(tenant)
	wantCmd := "memoh-client daemon connect --server <https-origin> --team " + wantTeam

	wcCall := domain.PendingToolCall{
		InstanceID: "i-wc", CallID: "c-wc", Name: workspaceConnectToolName,
		Kind: domain.PendingCallKindTool, Arguments: jsontext.Value(`{}`),
	}

	// Single settlement without workspace binding or workspace operations.
	singleTurn := &turn{
		session:      domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		lease:        store.TurnLease{TurnKey: store.TurnKey{TenantID: tenant}},
		requestIndex: 1,
	}
	singleMachine := &ordinaryBatchMachine{
		state: domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{wcCall}},
	}
	if err := singleTurn.step(ctx, singleMachine, singleMachine.state); err != nil {
		t.Fatalf("single step: %v", err)
	}
	if len(singleMachine.batches) != 0 || len(singleMachine.singleCalls) != 1 ||
		singleMachine.singleCalls[0].InstanceID != wcCall.InstanceID || singleMachine.singleCalls[0].CallID != wcCall.CallID {
		t.Fatalf("single calls=%+v batches=%d, want single %s/%s", singleMachine.singleCalls, len(singleMachine.batches), wcCall.InstanceID, wcCall.CallID)
	}
	if singleMachine.state.Stage != domain.StateStageToolCompleted || len(singleMachine.state.PendingCalls) != 0 {
		t.Fatalf("single state=%+v, want tool_completed with empty PendingCalls", singleMachine.state)
	}
	var singleOut workspaceConnectOutput
	if err := json.Unmarshal(singleMachine.singleRes[0].Output, &singleOut); err != nil || singleMachine.singleRes[0].IsError || singleOut.Command != wantCmd {
		t.Fatalf("single result = %+v (err=%v), want %q", singleOut, err, wantCmd)
	}

	// Mismatched lease tenant fails closed instead of issuing another tenant's command.
	mismatchTurn := &turn{
		session:      domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		lease:        store.TurnLease{TurnKey: store.TurnKey{TenantID: uuid.NewV7()}},
		requestIndex: 1,
	}
	mismatchMachine := &ordinaryBatchMachine{
		state: domain.AgentState{Stage: domain.StateStageToolPending, PendingCalls: []domain.PendingToolCall{wcCall}},
	}
	if err := mismatchTurn.step(ctx, mismatchMachine, mismatchMachine.state); err != nil {
		t.Fatalf("mismatch step: %v", err)
	}
	if len(mismatchMachine.batches) != 0 || len(mismatchMachine.singleCalls) != 1 ||
		mismatchMachine.singleCalls[0].InstanceID != wcCall.InstanceID || len(mismatchMachine.singleRes) != 1 || !mismatchMachine.singleRes[0].IsError {
		t.Fatalf("mismatched tenant must fail closed on %s: calls=%+v res=%+v", wcCall.InstanceID, mismatchMachine.singleCalls, mismatchMachine.singleRes)
	}
	if mismatchMachine.state.Stage != domain.StateStageToolCompleted || len(mismatchMachine.state.PendingCalls) != 0 {
		t.Fatalf("mismatch state=%+v, want tool_completed with empty PendingCalls", mismatchMachine.state)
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
		session:      domain.Session{TenantID: tenant, ID: public.NewSessionID(), TurnOpen: true},
		requestIndex: 1,
	}
	batchMachine := &ordinaryBatchMachine{
		state: domain.AgentState{
			Stage:        domain.StateStageToolPending,
			PendingCalls: wantBatch,
		},
	}
	if err := batchTurn.step(ctx, batchMachine, batchMachine.state); err != nil {
		t.Fatalf("batch step: %v", err)
	}
	if len(batchMachine.singleCalls) != 0 || len(batchMachine.batches) != 1 || len(batchMachine.batches[0]) != len(wantBatch) {
		t.Fatalf("batch singleCalls=%d settlements=%+v, want 1 batch of %d", len(batchMachine.singleCalls), batchMachine.batches, len(wantBatch))
	}
	if batchMachine.state.Stage != domain.StateStageToolCompleted || len(batchMachine.state.PendingCalls) != 0 {
		t.Fatalf("batch state=%+v, want tool_completed with empty PendingCalls", batchMachine.state)
	}
	got := batchMachine.batches[0]
	for i, s := range got {
		if s.ExpectedCall.InstanceID != wantBatch[i].InstanceID || s.ExpectedCall.CallID != wantBatch[i].CallID {
			t.Fatalf("batch[%d] = %s/%s, want %s/%s", i, s.ExpectedCall.InstanceID, s.ExpectedCall.CallID, wantBatch[i].InstanceID, wantBatch[i].CallID)
		}
		if s.SettlementKind != domain.SettlementExecuted {
			t.Fatalf("call %s settlement kind = %q, want executed", s.ExpectedCall.CallID, s.SettlementKind)
		}
	}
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
	recMachine := &recordingResumeMachine{}
	if err := batchTurn.runRecoveryStep(ctx, recMachine, pendingState); err != nil {
		t.Fatalf("runRecoveryStep: %v", err)
	}
	if len(recMachine.resumed) != 1 || recMachine.resumed[0] != domain.ResumeReasonRecovery {
		t.Fatalf("recovery resumed = %v, want [recovery]", recMachine.resumed)
	}
}

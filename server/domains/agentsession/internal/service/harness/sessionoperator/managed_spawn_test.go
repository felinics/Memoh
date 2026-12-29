package sessionoperator

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/toolcli"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// managedTerminal runs commands as agents started by one member, using only their tool credentials.
type managedTerminal struct {
	t              *testing.T
	svc            *Operator
	tenant, member uuid.UUID
	home, private  workspace.WorkspaceID
	wakes          int
	checked        []string
}

func toolContext(ctx context.Context, tenant uuid.UUID, execution workspace.ExecutionID) context.Context {
	ac := authctxtest.Machine(execution.UUID(), tenant, authctx.CredentialMachine, workspace.PermTool)
	ac.CredentialID = "tool:" + execution.String()
	return authctx.WithContext(ctx, ac)
}

func acpProvider(t *testing.T, id workspace.WorkspaceID) store.ProviderRecord {
	t.Helper()
	config, err := json.Marshal(llm.ACPConfig{
		EnvironmentID: id.String(), Command: "agent", DefaultConfigOverrides: map[string]string{"model": "acp-default"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return store.ProviderRecord{ID: llm.NewProviderID(), Protocol: llm.ProtocolACP, ConfigJSON: config, ModelsJSON: []byte("null"), Enabled: true}
}

func httpProvider() store.ProviderRecord {
	return store.ProviderRecord{
		ID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Enabled: true,
		ConfigJSON: []byte(`{"base_url":"https://api.example.com/v1","default_model":"http-default"}`),
		ModelsJSON: []byte(`[{"id":"http-default","context_window":256000},{"id":"http-other","context_window":256000}]`),
	}
}

func TestFirstInputChecksWhoeverOpensTheConversation(t *testing.T) {
	t.Parallel()
	execution := workspace.NewExecutionID()
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: execution.String()}
	id := workspace.NewWorkspaceID()
	acp, plain := acpProvider(t, id), httpProvider()
	disabled := acp
	disabled.Enabled = false
	tool := toolContext(t.Context(), caller.TenantID, execution)
	customer := customerContext(t.Context(), caller.TenantID, caller.ActorID)

	checked := make([]string, 0, 1)
	wired := new(Operator).
		WithWorkspaceBindingCheck(func(_ context.Context, got workspace.WorkspaceID) error {
			checked = append(checked, "customer:"+got.String())
			return nil
		}).
		WithMemberWorkspaceBindingCheck(func(_ context.Context, tenant, member uuid.UUID, got workspace.WorkspaceID) error {
			if tenant != caller.TenantID || member != caller.ActorID {
				return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "another member")
			}
			checked = append(checked, "member:"+got.String())
			return nil
		})
	open := func(ctx context.Context, svc *Operator, actor uuid.UUID, provider store.ProviderRecord, cmd submission) error {
		view := store.ProviderView{
			ID: provider.ID, Protocol: provider.Protocol, ConfigJSON: provider.ConfigJSON, ModelsJSON: provider.ModelsJSON, Enabled: provider.Enabled,
		}
		if err := svc.prepareFirstFromView(view, actor, uuid.NewV7(), &cmd); err != nil || cmd.workspaceID.IsZero() {
			return err
		}
		return svc.authorizeWorkspace(ctx, caller.TenantID, actor, cmd.workspaceID, !cmd.managedMember)
	}
	managed := func(provider, client string) submission {
		cmd, err := managedSubmission(caller, op.ManagedRequest{
			Path: managedSpawn, MessageID: uuid.NewV7().String(), Message: "start", Provider: provider, ACPClient: client,
		}, nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	direct, err := newSubmission(uuid.NewV7().String(), 0, &op.InputCommand{Text: "start", ProviderID: acp.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		svc      *Operator
		actor    uuid.UUID
		provider store.ProviderRecord
		cmd      submission
		code     string
		checked  []string
	}{
		{"managed ACP client", tool, wired, caller.ActorID, acp, managed("", acp.ID.String()), "", []string{"member:" + id.String()}},
		{"managed ACP provider", tool, wired, caller.ActorID, acp, managed(acp.ID.String(), ""), "", []string{"member:" + id.String()}},
		{"managed HTTP provider", tool, wired, caller.ActorID, plain, managed(plain.ID.String(), ""), "", nil},
		{"another member", tool, wired, uuid.NewV7(), acp, managed("", acp.ID.String()), authctx.CodeForbidden, nil},
		{"no member check", tool, new(Operator), caller.ActorID, acp, managed("", acp.ID.String()), public.CodeStoreFailed, nil},
		{"HTTP provider as ACP client", tool, wired, caller.ActorID, plain, managed("", plain.ID.String()), public.CodeInvalidInput, nil},
		{"disabled ACP client", tool, wired, caller.ActorID, disabled, managed("", acp.ID.String()), llm.CodeProviderDisabled, nil},
		{"no customer check", customer, new(Operator), caller.ActorID, acp, direct, public.CodeStoreFailed, nil},
		{"customer", customer, wired, caller.ActorID, acp, direct, "", []string{"customer:" + id.String()}},
		{"tool credential on a customer input", tool, wired, caller.ActorID, acp, direct, authctx.CodeForbidden, nil},
	} {
		checked = checked[:0]
		openErr := open(tc.ctx, tc.svc, tc.actor, tc.provider, tc.cmd)
		if tc.code != "" {
			_ = apperrtest.RequireCode(t, openErr, tc.code)
		} else if openErr != nil {
			t.Fatalf("%s: %v", tc.name, openErr)
		}
		if !slices.Equal(checked, tc.checked) {
			t.Fatalf("%s: checked %q, want %q", tc.name, checked, tc.checked)
		}
	}
}

// Selecting the same client either way is the same request. A retry must find the receipt of the first attempt.
func TestManagedSpawnSelectorKeepsReceiptIdentity(t *testing.T) {
	t.Parallel()
	caller := op.ManagedAskCaller{TenantID: uuid.NewV7(), ActorID: uuid.NewV7(), ExecutionID: workspace.NewExecutionID().String()}
	id := llm.NewProviderID()
	req := op.ManagedRequest{Path: managedSpawn, MessageID: uuid.NewV7().String(), Message: "start", Model: "m", Provider: id.String()}
	byProvider, err := managedSubmission(caller, req, nil, 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	req.Provider, req.ACPClient = "", id.String()
	byClient, err := managedSubmission(caller, req, nil, 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(&op.InputCommand{Text: "start", ProviderID: id, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "tool:" + caller.ExecutionID + ":4:" + string(input); byProvider.control.Intent != want || byClient.control != byProvider.control {
		t.Fatalf("receipt identity: provider %q, client %q, want %q", byProvider.control.Intent, byClient.control.Intent, want)
	}
}

func newManagedTerminal(t *testing.T) *managedTerminal {
	t.Helper()
	pool := conversationPool(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	m := &managedTerminal{
		t: t, tenant: uuid.NewV7(), member: uuid.NewV7(), home: workspace.NewWorkspaceID(), private: workspace.NewWorkspaceID(),
	}
	m.svc = New(pool, store.New(), turns, func(context.Context, domain.WakeupRequest) error {
		m.wakes++
		return nil
	}, nil).WithWorkspaceBindingCheck(func(_ context.Context, id workspace.WorkspaceID) error {
		m.checked = append(m.checked, "customer:"+id.String())
		return nil
	}).WithMemberWorkspaceBindingCheck(func(_ context.Context, tenant, member uuid.UUID, id workspace.WorkspaceID) error {
		m.checked = append(m.checked, "member:"+id.String())
		if tenant != m.tenant || member != m.member || id == m.private {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "workspace denied")
		}
		return nil
	})
	return m
}

// save stores a provider shared by the tenant, or a personal one when owner is set.
func (m *managedTerminal) save(tenant, owner uuid.UUID, rec store.ProviderRecord) store.ProviderRecord {
	m.t.Helper()
	now := time.Now().UTC()
	rec.TenantID, rec.DisplayName, rec.AuthMode, rec.CreatedAt, rec.UpdatedAt = tenant, rec.ID.String(), llm.AuthModeNone, now, now
	if owner != uuid.Nil() {
		rec.OwnerScope, rec.OwnerUserID = llm.OwnerScopeUser, &owner
	}
	if err := db.WithinTenantActorTx(m.t.Context(), m.svc.pool, tenant, owner, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := m.svc.store.CreateProvider(ctx, tx, rec)
		return err
	}); err != nil {
		m.t.Fatal(err)
	}
	return rec
}

// origin starts an agent in the home workspace, whichever protocol its model uses.
func (m *managedTerminal) origin(provider store.ProviderRecord, model string) (uuid.UUID, func(...string) toolcli.Result) {
	m.t.Helper()
	execution, conversation := workspace.NewExecutionID(), uuid.NewV7()
	id := m.sessionID(conversation.String())
	caller := op.ManagedAskCaller{
		TenantID: m.tenant, ActorID: m.member, SessionID: id.String(), WorkspaceID: m.home.String(), ExecutionID: execution.String(),
	}
	if err := m.svc.pool.WithinTenantTx(m.t.Context(), m.tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, err := seedManagedOrigin(ctx, tx, store.New().WithLease(uuid.NewV7().String()), caller, id, conversation, domain.LlmSettingsSnapshotPayload{
			ProviderID: provider.ID, Protocol: provider.Protocol, Model: model, Cwd: cwdAt(m.home),
		})
		return err
	}); err != nil {
		m.t.Fatal(err)
	}
	return conversation, func(args ...string) toolcli.Result {
		return toolcli.RunManaged(toolContext(m.t.Context(), m.tenant, execution), toolcli.Caller{
			TenantID: m.tenant, WorkspaceID: m.home.UUID(), ExecutionID: execution.UUID(),
			PrincipalID: m.member, MemberID: m.member, Origin: "agent", AgentSessionID: caller.SessionID,
		}, args, nil, nil, agentcli.Access{Session: true}, func(ctx context.Context, req op.ManagedRequest) ([]byte, error) {
			return m.svc.ManagedCommand(ctx, caller, req)
		})
	}
}

func (m *managedTerminal) sessionID(conversation string) public.SessionID {
	m.t.Helper()
	id, err := turncontrol.SessionID(m.tenant, m.member, conversation)
	if err != nil {
		m.t.Fatal(err)
	}
	return id
}

// opened returns the conversation in an admission receipt and its only queued input.
func (m *managedTerminal) opened(name string, result toolcli.Result) (string, turncontrol.Input) {
	m.t.Helper()
	var receipt struct {
		Status         string `json:"status"`
		MessageID      string `json:"message_id"`
		ConversationID string `json:"conversation_id"`
	}
	if result.ExitCode != 0 || json.Unmarshal(result.Stdout, &receipt) != nil || receipt.Status != "admitted" {
		m.t.Fatalf("%s: exit %d, %s%s", name, result.ExitCode, result.Stdout, result.Stderr)
	}
	queue, err := m.svc.turns.Inspect(m.t.Context(), store.TurnKey{TenantID: m.tenant, SessionID: m.sessionID(receipt.ConversationID)})
	if err != nil || len(queue.Pending) != 1 || queue.Pending[0].MessageID != receipt.MessageID {
		m.t.Fatalf("%s: queue %+v, %v", name, queue, err)
	}
	in, _, err := turncontrol.DecodeTurnControl(queue.Pending[0])
	if err != nil || in.Text != "start" {
		m.t.Fatalf("%s: opening input %+v, %v", name, in, err)
	}
	return receipt.ConversationID, in
}

// refused requires an exit code without a receipt or any queued work.
func (m *managedTerminal) refused(name string, run func(...string) toolcli.Result, args []string, code int) {
	m.t.Helper()
	before := m.wakes
	if result := run(args...); result.ExitCode != code || len(result.Stdout) != 0 || m.wakes != before {
		m.t.Fatalf("%s: exit %d, %s%s, wakes=%d", name, result.ExitCode, result.Stdout, result.Stderr, m.wakes-before)
	}
}

func (m *managedTerminal) requireChecks(name string, want ...string) {
	m.t.Helper()
	if !slices.Equal(m.checked, want) {
		m.t.Fatalf("%s: workspace checks %q, want %q", name, m.checked, want)
	}
	m.checked = nil
}

func cwdAt(id workspace.WorkspaceID) *domain.WorkspaceCwd {
	return &domain.WorkspaceCwd{EnvironmentID: id.String(), Path: "."}
}

func requireTarget(t *testing.T, name string, got *domain.LlmSettingsSnapshotPayload, provider store.ProviderRecord, model string, cwd *domain.WorkspaceCwd) {
	t.Helper()
	if got == nil || got.ProviderID != provider.ID || got.Protocol != provider.Protocol || got.Model != model || !agentcore.SameCwd(got.Cwd, cwd) {
		t.Fatalf("%s: settings %+v", name, got)
	}
}

func TestManagedSessionNewOpensConversation(t *testing.T) {
	t.Parallel()
	m := newManagedTerminal(t)
	shared, other := uuid.Nil(), workspace.NewWorkspaceID()
	acp, plain := m.save(m.tenant, shared, acpProvider(t, m.home)), m.save(m.tenant, shared, httpProvider())
	otherACP, personal := m.save(m.tenant, shared, acpProvider(t, other)), m.save(m.tenant, m.member, acpProvider(t, m.home))
	_, fromACP := m.origin(acp, "acp-picked")
	_, fromHTTP := m.origin(plain, "http-other")
	sessionNew := func(flags ...string) []string {
		return append([]string{"session", "new", "--message", "start"}, flags...)
	}
	sessionSpawn := func(flags ...string) []string {
		return append([]string{"session", "spawn", "--agent", uuid.NewV7().String(), "--message", "start"}, flags...)
	}
	for _, tc := range []struct {
		name     string
		run      func(...string) toolcli.Result
		args     []string
		provider store.ProviderRecord
		model    string
		runsIn   *workspace.WorkspaceID
	}{
		{"inherit ACP", fromACP, sessionNew(), acp, "acp-picked", &m.home},
		{"inherit HTTP without its workspace", fromHTTP, sessionNew(), plain, "http-other", nil},
		{"ACP client", fromHTTP, sessionNew("--acp-client", otherACP.ID.String()), otherACP, "acp-default", &other},
		{"ACP client and model", fromACP, sessionNew("--acp-client", otherACP.ID.String(), "--model", "next"), otherACP, "next", &other},
		{"the member's own client", fromHTTP, sessionNew("--acp-client", personal.ID.String()), personal, "acp-default", &m.home},
		{"ACP provider", fromHTTP, sessionNew("--provider", acp.ID.String()), acp, "acp-default", &m.home},
		{"HTTP provider", fromACP, sessionNew("--provider", plain.ID.String()), plain, "http-default", nil},
		{"spawn ACP client", fromHTTP, sessionSpawn("--acp-client", acp.ID.String()), acp, "acp-default", &m.home},
	} {
		conversation, in := m.opened(tc.name, tc.run(tc.args...))
		if in.Actor != m.member || in.Conversation.String() != conversation || in.ManagedRevertClock != nil {
			t.Fatalf("%s: opening input %+v", tc.name, in)
		}
		if tc.runsIn == nil {
			requireTarget(t, tc.name, in.Settings, tc.provider, tc.model, nil)
			m.requireChecks(tc.name)
			continue
		}
		requireTarget(t, tc.name, in.Settings, tc.provider, tc.model, cwdAt(*tc.runsIn))
		m.requireChecks(tc.name, "member:"+tc.runsIn.String())
	}

	privateACP, memberOnly := m.save(m.tenant, shared, acpProvider(t, m.private)), m.save(m.tenant, uuid.NewV7(), acpProvider(t, m.home))
	foreign, disabled := m.save(uuid.NewV7(), shared, acpProvider(t, m.home)), acpProvider(t, m.home)
	disabled.Enabled = false
	disabled = m.save(m.tenant, shared, disabled)
	m.refused("HTTP provider as ACP client", fromACP, sessionNew("--acp-client", plain.ID.String()), 64)
	m.refused("spawn HTTP provider as ACP client", fromACP, sessionSpawn("--acp-client", plain.ID.String()), 64)
	m.refused("another member's client", fromACP, sessionNew("--acp-client", memberOnly.ID.String()), 77)
	m.refused("another tenant's client", fromACP, sessionNew("--acp-client", foreign.ID.String()), 77)
	m.refused("disabled client", fromACP, sessionNew("--acp-client", disabled.ID.String()), 69)
	m.requireChecks("refused before the workspace check")
	m.refused("workspace the member cannot use", fromACP, sessionNew("--acp-client", privateACP.ID.String()), 77)
	m.requireChecks("private workspace", "member:"+m.private.String())
}

func TestManagedSpawnRetryAcrossSelectors(t *testing.T) {
	t.Parallel()
	m := newManagedTerminal(t)
	acp := m.save(m.tenant, uuid.Nil(), acpProvider(t, m.home))
	_, run := m.origin(acp, "acp-picked")
	spawn := func(message, selector string) []string {
		return []string{"session", "spawn", "--agent", "018f8d35-2e33-72ce-a8e9-1a1a8f217046", "--message-id", "018f8d35-2e33-72ce-a8e9-1a1a8f217047", "--message", message, selector, acp.ID.String()}
	}
	first := run(spawn("start", "--provider")...)
	m.opened("first attempt", first)
	retry := run(spawn("start", "--acp-client")...)
	m.opened("retry", retry)
	if !bytes.Equal(first.Stdout, retry.Stdout) {
		t.Fatalf("retry returned another receipt: %s, want %s", retry.Stdout, first.Stdout)
	}
	m.refused("changed message", run, spawn("different", "--acp-client"), 69)
}

func TestSubagentSpawnBindsWorkspace(t *testing.T) {
	t.Parallel()
	m := newManagedTerminal(t)
	shared, other := uuid.Nil(), workspace.NewWorkspaceID()
	acp, plain := m.save(m.tenant, shared, acpProvider(t, m.home)), m.save(m.tenant, shared, httpProvider())
	otherACP, privateACP := m.save(m.tenant, shared, acpProvider(t, other)), m.save(m.tenant, shared, acpProvider(t, m.private))
	_, fromACP := m.origin(acp, "acp-picked")
	parent, fromHTTP := m.origin(plain, "http-other")
	spawn := func(flags ...string) []string {
		return append([]string{"agent", "spawn", "--name", "child", "--message", "start"}, flags...)
	}
	requireChild := func(name, conversation string, provider store.ProviderRecord, model string, runsIn workspace.WorkspaceID) {
		t.Helper()
		var settings domain.LlmSettingsSnapshotPayload
		if err := m.svc.pool.WithinTenantRead(t.Context(), m.tenant, func(ctx context.Context, r db.Reader) error {
			child, err := m.svc.store.GetSession(ctx, r, m.tenant, m.sessionID(conversation))
			if err != nil {
				return err
			}
			settings, err = turncontrol.SettingsAtHead(ctx, m.svc.store, r, child)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		requireTarget(t, name, &settings, provider, model, cwdAt(runsIn))
	}
	for _, tc := range []struct {
		name     string
		run      func(...string) toolcli.Result
		args     []string
		provider store.ProviderRecord
		model    string
		runsIn   workspace.WorkspaceID
	}{
		{"inherit ACP", fromACP, spawn(), acp, "acp-picked", m.home},
		{"inherit HTTP and its workspace", fromHTTP, spawn(), plain, "http-other", m.home},
		{"ACP client", fromHTTP, spawn("--acp-client", otherACP.ID.String()), otherACP, "acp-default", other},
		{"chosen workspace", fromHTTP, spawn("--workspace", other.String()), plain, "http-other", other},
	} {
		conversation, _ := m.opened(tc.name, tc.run(tc.args...))
		requireChild(tc.name, conversation, tc.provider, tc.model, tc.runsIn)
		m.requireChecks(tc.name, "member:"+tc.runsIn.String())
	}
	m.refused("workspace the member cannot use", fromHTTP, spawn("--acp-client", privateACP.ID.String()), 77)
	m.requireChecks("private workspace", "member:"+m.private.String())
	m.refused("HTTP provider as ACP client", fromHTTP, spawn("--acp-client", plain.ID.String()), 64)

	customer := customerContext(t.Context(), m.tenant, m.member)
	resp, err := m.svc.SpawnSubagent(customer, m.tenant, m.member, op.SpawnSubagentRequest{ParentConversationID: parent.String(), Name: "child", Text: "start"})
	if err != nil {
		t.Fatal(err)
	}
	requireChild("customer", resp.ConversationID, plain, "http-other", m.home)
	m.requireChecks("customer", "customer:"+m.home.String())
}

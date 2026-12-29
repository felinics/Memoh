package process

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/cli/toolcli"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type toolMembers struct {
	spi.MemberReader
	check func(tenant, member, principal uuid.UUID, kind, credentialID string) error
}

type chatMembers struct {
	spi.MemberReader
	db.TenantTransactor
	tenant, member uuid.UUID
	allowed        bool
	read, write    bool
	writeErr       error
}

func (m *chatMembers) WithinTenantRead(ctx context.Context, tenant uuid.UUID, fn func(context.Context, db.Reader) error) error {
	if tenant != m.tenant {
		return shared.Forbidden()
	}
	return fn(ctx, db.Tx{})
}

func (m *chatMembers) HasMemberPermissionTx(_ context.Context, _ db.Reader, actor iampub.TenantActor, required authctx.Permission) (bool, error) {
	if actor.TenantID.UUID() != m.tenant || actor.ActorID.UUID() != m.member {
		return false, nil
	}
	switch required {
	case sessionpub.PermChatUse:
		return m.allowed, nil
	case sessionpub.PermProvidersRead:
		return m.read, nil
	case sessionpub.PermProvidersWrite:
		return m.write, m.writeErr
	default:
		return false, nil
	}
}

func TestAgentProviderPermissionsFollowOriginalMember(t *testing.T) {
	t.Parallel()
	m := &chatMembers{tenant: uuid.NewV7(), member: uuid.NewV7(), allowed: true}
	s := New(Dependencies{Base: shared.New(shared.Deps{Members: m, TenantTx: m, Store: store.New()})})
	ctx := authctxtest.WithMachine(t.Context(), uuid.NewV7(), m.tenant, authctx.CredentialMachine, public.PermTool)
	for _, pair := range [][2]bool{{true, false}, {false, true}, {true, true}, {false, false}} {
		m.read, m.write = pair[0], pair[1]
		read, write, err := s.AgentProviderPermissions(ctx, m.tenant, m.member)
		if err != nil || read != m.read || write != m.write {
			t.Fatalf("provider permissions = %t, %t, %v; want %v", read, write, err, pair)
		}
	}
	m.read, m.write = true, true
	if read, write, _ := s.AgentProviderPermissions(ctx, m.tenant, uuid.NewV7()); read || write {
		t.Fatal("permissions transferred to another member")
	}
	m.writeErr = context.DeadlineExceeded
	if read, write, err := s.AgentProviderPermissions(ctx, m.tenant, m.member); err == nil || read || write {
		t.Fatal("a failed lookup returned partial grants")
	}
}

func TestManagedAskRequiresCurrentChatPermissionOfOriginalMember(t *testing.T) {
	t.Parallel()
	m := &chatMembers{tenant: uuid.NewV7(), member: uuid.NewV7(), allowed: true}
	s := New(Dependencies{Base: shared.New(shared.Deps{Members: m, TenantTx: m, Store: store.New()})})
	caller := toolcli.Caller{TenantID: m.tenant, MemberID: m.member, PrincipalID: m.member, Origin: agentOrigin}
	if err := s.CheckToolChat(t.Context(), caller); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*toolcli.Caller){
		func(c *toolcli.Caller) { c.TenantID = uuid.NewV7() },
		func(c *toolcli.Caller) { c.PrincipalID = uuid.NewV7() },
		func(c *toolcli.Caller) { c.MemberID = uuid.NewV7() },
		func(c *toolcli.Caller) { c.Origin = "session" },
		func(c *toolcli.Caller) { c.Origin = "pat" },
		func(c *toolcli.Caller) { c.Origin = "tenant_api_key" },
	} {
		other := caller
		change(&other)
		if err := s.CheckToolChat(t.Context(), other); !hasCode(err, authctx.CodeForbidden) {
			t.Fatal("a different caller received chat permission")
		}
	}
	m.allowed = false
	if err := s.CheckToolChat(t.Context(), caller); !hasCode(err, authctx.CodeForbidden) {
		t.Fatal("a previous permission check authorized delivery")
	}
}

func (m toolMembers) CheckMemberCredential(_ context.Context, tenant, member, principal uuid.UUID, kind authctx.CredentialKind, credentialID string, required authctx.Permission) error {
	if required != public.PermUse {
		return shared.Forbidden()
	}
	return m.check(tenant, member, principal, string(kind), credentialID)
}

func TestToolKeepsOriginalCredentialThroughDelivery(t *testing.T) {
	t.Parallel()
	tenant, member := uuid.NewV7(), uuid.NewV7()
	session := authctxtest.Customer(member, tenant, public.PermUse)
	session.SessionID = iampub.NewSessionID().String()
	session.CredentialID = session.SessionID
	patID, keyID := iampub.NewPersonalAccessTokenID(), iampub.NewTenantAPIKeyID()
	pat := authctxtest.Machine(member, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = patID.String()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), member
	for _, tc := range []struct {
		ac        authctx.AuthContext
		principal uuid.UUID
	}{
		{session, member},
		{pat, patID.UUID()},
		{key, keyID.UUID()},
	} {
		t.Run(string(tc.ac.CredentialKind), func(t *testing.T) {
			ctx := authctx.WithContext(t.Context(), tc.ac)
			scope, actor, err := shared.ExecutionActor(ctx, tenant)
			if err != nil {
				t.Fatal(err)
			}
			attempt := domain.Execution{
				TenantID: tenant, WorkspaceID: public.NewWorkspaceID(), ID: domain.NewExecutionID(),
				Initiator: actor.ActorID, InitiatorType: actor.ActorType,
			}
			checks := 0
			members := toolMembers{check: func(gotTenant, gotMember, principal uuid.UUID, kind, id string) error {
				if gotTenant != tenant || gotMember != member || principal != tc.principal || kind != string(tc.ac.CredentialKind) || id != tc.ac.CredentialID {
					t.Fatal("credential recheck changed the initiating identity")
				}
				checks++
				if checks > 1 {
					return shared.Forbidden()
				}
				return nil
			}}
			s := New(Dependencies{Base: shared.New(shared.Deps{Members: members}), Credentials: members})
			origin, proof := s.newToolOrigin(ctx, attempt, scope, 3, nil)
			_, other := s.newToolOrigin(ctx, attempt, scope, 3, nil)
			if len(proof) != 32 || !origin.Matches(proof) || origin.ProofHash != sha256.Sum256(proof) || len(other) != 32 || origin.Matches(other) {
				t.Fatal("starts did not receive independent proofs")
			}
			attempt.ToolOrigin = origin
			cmd := shared.SpawnCommand{Initiator: actor.ActorID, InitiatorType: actor.ActorType, Scope: scope, AccessRevision: 3, ToolProof: proof}
			if !MatchesSpawnActor(attempt, cmd, nil) {
				t.Fatal("the registered spawn was denied")
			}
			for _, replacement := range [][]byte{nil, other} {
				changed := cmd
				changed.ToolProof = replacement
				if MatchesSpawnActor(attempt, changed, nil) {
					t.Fatal("missing or unrelated spawn proof was accepted")
				}
			}
			cmd.AccessRevision++
			if MatchesSpawnActor(attempt, cmd, nil) {
				t.Fatal("the launch followed a different registration revision")
			}
			access, ok := toolAccess(attempt)
			if !ok || access != (shared.ForwardAccess{Tenant: tenant, Principal: tc.principal, Scope: scope, Revision: 3}) {
				t.Fatal("the original authorization scope changed")
			}
			want := toolcli.Caller{
				TenantID: tenant, WorkspaceID: attempt.WorkspaceID.UUID(), ExecutionID: attempt.ID.UUID(),
				PrincipalID: tc.principal, MemberID: member, Origin: string(tc.ac.CredentialKind),
			}
			if caller, callErr := s.toolCaller(t.Context(), attempt); callErr != nil || caller != want || checks != 1 {
				t.Fatal("tool invocation did not verify the original caller")
			}
			if caller, callErr := s.toolCaller(t.Context(), attempt); !hasCode(callErr, authctx.CodeForbidden) || caller != (toolcli.Caller{}) || checks != 2 {
				t.Fatal("a revoked credential survived delivery")
			}
		})
	}
}

func TestToolRequiresVerifiableLogin(t *testing.T) {
	t.Parallel()
	s := New(Dependencies{Base: shared.New(shared.Deps{Members: toolMembers{}})})
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse)
	scope := domain.Caller{MemberID: ac.ActorID, Session: true}
	attempt := domain.Execution{TenantID: ac.TenantID, Initiator: ac.ActorID, InitiatorType: string(ac.Plane)}
	id := iampub.NewSessionID().String()
	for _, ids := range [][2]string{{}, {id, ""}, {"", id}, {id, iampub.NewSessionID().String()}, {"invalid", "invalid"}} {
		ac.SessionID, ac.CredentialID = ids[0], ids[1]
		ctx := authctx.WithContext(t.Context(), ac)
		if origin, proof := s.newToolOrigin(ctx, attempt, scope, 0, nil); origin != (domain.ToolOrigin{}) || proof != nil {
			t.Fatal("an incomplete login received a proof")
		}
	}
	s.Members = nil
	ac.SessionID, ac.CredentialID = id, id
	if _, proof := s.newToolOrigin(authctx.WithContext(t.Context(), ac), attempt, scope, 0, nil); proof != nil {
		t.Fatal("issued a proof without a live credential checker")
	}
	cmd := shared.SpawnCommand{Initiator: ac.ActorID, InitiatorType: string(ac.Plane), Scope: scope}
	if !MatchesSpawnActor(attempt, cmd, nil) {
		t.Fatal("missing tool support blocked an ordinary launch")
	}
}

func TestToolBindsAgentStartWithoutKeepingWorkerLease(t *testing.T) {
	t.Parallel()
	s := New(Dependencies{Base: shared.New(shared.Deps{})})
	invocation := sessionpub.Invocation{
		TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), SessionID: sessionpub.NewSessionID(),
		InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(), WorkerFence: strings.Repeat("a", 64),
	}
	start := sessionpub.ExecutionRequest{Invocation: invocation, ExecutionID: domain.NewExecutionID()}
	attempt := domain.Execution{
		TenantID: start.TenantID, WorkspaceID: start.WorkspaceID, ID: start.ExecutionID,
		Initiator: uuid.NewV7(), InitiatorType: string(authctx.PlaneCustomer),
	}
	scope := domain.Caller{MemberID: attempt.Initiator, Session: true}
	origin, proof := s.newToolOrigin(t.Context(), attempt, scope, 0, &start)
	if !origin.Matches(proof) || origin.Kind != "agent" || origin.AgentSessionID != start.SessionID.String() || origin.CredentialID != "" {
		t.Fatal("missing agent launch evidence")
	}
	attempt.ToolOrigin = origin
	cmd := shared.SpawnCommand{
		Initiator: attempt.Initiator, InitiatorType: attempt.InitiatorType, Scope: scope, ToolProof: proof,
	}
	if !MatchesSpawnActor(attempt, cmd, &start) {
		t.Fatal("the original dispatch was refused")
	}
	if MatchesSpawnActor(attempt, cmd, nil) {
		t.Fatal("an agent dispatch became a direct login")
	}
	start.SessionID = sessionpub.NewSessionID()
	if MatchesSpawnActor(attempt, cmd, &start) {
		t.Fatal("a different session could take over the dispatch")
	}
	start.WorkerFence = ""
	if _, invalid := s.newToolOrigin(t.Context(), attempt, scope, 0, &start); invalid != nil {
		t.Fatal("an incomplete dispatch received a proof")
	}
	caller, err := s.toolCaller(t.Context(), attempt)
	if err != nil || caller.AgentSessionID != origin.AgentSessionID || caller.PrincipalID != attempt.Initiator || caller.MemberID != attempt.Initiator {
		t.Fatal("the original agent caller depended on a live worker or login")
	}
}

func TestToolStaysOnDispatchedRun(t *testing.T) {
	t.Parallel()
	tenant, ws, id := uuid.NewV7(), public.NewWorkspaceID(), domain.NewExecutionID()
	rec := TerminalRecord{
		State:    TerminalRunning,
		TenantID: tenant, WorkspaceID: ws, ID: id,
		CredentialID: domain.NewCredentialID(), BootSequence: 9, SpawnMayHaveBeenSent: true, CreatedAt: time.Now(),
	}
	if !toolRecordActive(rec, tenant, ws, id) {
		t.Fatal("active dispatched run was rejected")
	}
	for name, change := range map[string]func(*TerminalRecord){
		"tenant":       func(r *TerminalRecord) { r.TenantID = uuid.NewV7() },
		"workspace":    func(r *TerminalRecord) { r.WorkspaceID = public.NewWorkspaceID() },
		"execution":    func(r *TerminalRecord) { r.ID = domain.NewExecutionID() },
		"boot":         func(r *TerminalRecord) { r.BootSequence = 0 },
		"credential":   func(r *TerminalRecord) { r.CredentialID = domain.CredentialID{} },
		"unsent":       func(r *TerminalRecord) { r.SpawnMayHaveBeenSent = false },
		"tool revoked": func(r *TerminalRecord) { r.ToolRevoked = true },
		"registered":   func(r *TerminalRecord) { r.State = TerminalRegistered },
		"finished":     func(r *TerminalRecord) { r.State = TerminalFinished },
		"lost":         func(r *TerminalRecord) { r.State = TerminalLost },
		"canceled":     func(r *TerminalRecord) { r.State = TerminalCanceled },
		"exited":       func(r *TerminalRecord) { r.Result = &domain.ExecutionResult{Result: domain.ResultExit} },
		"revoked":      func(r *TerminalRecord) { r.AccessRevokedAt = &r.CreatedAt },
	} {
		changed := rec
		change(&changed)
		if toolRecordActive(changed, tenant, ws, id) {
			t.Errorf("accepted %s change", name)
		}
	}
}

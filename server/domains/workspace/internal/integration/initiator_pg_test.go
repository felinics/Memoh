package integration_test

import (
	"errors"
	"testing"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

func TestInitiatorSurvivesHandoffAndRevocation(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	user, member := uuid.NewV7(), uuid.NewV7()
	session := authctxtest.Customer(user, p.tenantID, public.PermUse)
	session.CredentialID = iampub.NewSessionID().String()
	starter := authctx.WithContext(t.Context(), session)
	observer := authctxtest.WithCustomer(t.Context(), member, p.tenantID, public.PermUse)
	ws, err := p.svc.Open(starter, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.daemon.onSpawn = func(req process.SpawnRequest) {
		stored := p.storedExecution(t, p.tenantID, req.ExecutionID)
		if !stored.SpawnMayHaveBeenSent || stored.Initiator != user || stored.InitiatorType != string(authctx.PlaneCustomer) {
			t.Fatal("dispatch preceded the committed session identity and send marker")
		}
	}
	proc, err := ws.Command("run-once").Spawn(starter)
	if err != nil {
		t.Fatal(err)
	}
	id := proc.ExecutionID()
	proc.Detach()
	if len(p.daemon.spawns) != 1 {
		t.Fatalf("expected one dispatch, got %d", len(p.daemon.spawns))
	}
	key := spi.ProcessKey{WorkspaceID: p.ID, ExecutionID: p.daemon.spawns[0].ExecutionID}
	p.tenants.removeMember(p.tenantID, user)
	svc := p.withFlags(enabledFlags()).processService
	denied, err := svc.GetProcess(starter, key)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if denied != (spi.ProcessInfo{}) {
		t.Fatal("the initiator retained access after leaving the tenant")
	}
	foreign := authctxtest.WithCustomer(t.Context(), member, uuid.NewV7(), public.PermUse)
	denied, err = svc.GetProcess(foreign, key)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	if denied != (spi.ProcessInfo{}) {
		t.Fatal("cross-tenant lookup exposed the dispatch")
	}
	other, err := svc.Open(observer, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := other.Attach(observer, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Detach()
	pending, err := svc.GetProcess(observer, key)
	if err != nil || pending.Initiator != user || pending.ProcessKey != key || handle.ExecutionID() != id || pending.ExecutionID != id || pending.Outcome != nil {
		t.Fatalf("handoff changed the original dispatch: %v", err)
	}
	requested, err := svc.RequestKill(observer, key)
	if err != nil || requested.Initiator != user || requested.Outcome != nil {
		t.Fatalf("termination request changed the execution facts: %v", err)
	}
	p.tenants.removeMember(p.tenantID, member)
	report := process.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: p.daemon.spawns[0].ExecutionID, BootSequence: p.daemon.spawns[0].BootSequence, EventID: "final",
		Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(17))},
	}
	for range 2 {
		final, recordErr := svc.RecordExit(t.Context(), report)
		if recordErr != nil || final.Initiator != user || final.InitiatorType != string(authctx.PlaneCustomer) || !domain.StoresEvent(final, report.EventID, report.Result) {
			t.Fatalf("the final report did not preserve the original dispatch: %v", recordErr)
		}
	}
	state, err := handle.Wait(observer)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if state != nil {
		t.Fatal("a retained handle delivered the result after revocation")
	}
	p.revoke(t, p.tenantID, p.workspaceFixture)
	p.tenants.restoreMember(p.tenantID, member)
	got, err := svc.GetProcess(observer, key)
	if err != nil || got.Initiator != user || got.ProcessKey != key || !got.CreatedAt.Equal(pending.CreatedAt) || got.AccessRevokedAt != nil ||
		got.Outcome == nil || got.Outcome.Kind != spi.Exited || got.Outcome.ExitCode == nil || *got.Outcome.ExitCode != 17 {
		t.Fatalf("reopening did not recover the original execution and confirmed exit: %v", err)
	}
	if len(p.daemon.spawns) != 1 || p.resultNotices()[id.String()] != 1 {
		t.Fatal("handoff repeated startup or result publication")
	}
}

func TestInitiatorIsTheMachineCredentialAfterALostReply(t *testing.T) {
	key, pat := iampub.NewTenantAPIKeyID(), iampub.NewPersonalAccessTokenID()
	for _, tc := range []struct {
		kind authctx.CredentialKind
		id   string
		want uuid.UUID
	}{
		{authctx.CredentialTenantAPIKey, key.String(), key.UUID()},
		{authctx.CredentialPAT, pat.String(), pat.UUID()},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			machine := authctxtest.Machine(uuid.NewV7(), p.tenantID, tc.kind, public.PermUse)
			machine.CredentialID = tc.id
			if tc.kind == authctx.CredentialTenantAPIKey {
				machine.CredentialIssuerID = uuid.NewV7()
			}
			ctx := authctx.WithContext(t.Context(), machine)
			p.daemon.spawnErr = process.ErrNotConnected
			info, err := p.svc.SpawnProcess(ctx, p.ID, public.CommandSpec{Script: "once"})
			uncertain, ok := errors.AsType[*public.StartUncertainError](err)
			if !ok || info.ExecutionID.IsZero() || info.ExecutionID != uncertain.ExecutionID || !errors.Is(err, public.ErrOutcomeUnknown) || info.Initiator != tc.want || len(p.daemon.spawns) != 1 {
				t.Fatalf("unconfirmed start lost its credential or execution ID: %v", err)
			}
			id := p.daemon.spawns[0].ExecutionID
			stored := p.storedExecution(t, p.tenantID, id)
			if stored.ID != info.ExecutionID || stored.Initiator != tc.want || stored.InitiatorType != string(authctx.PlaneMachine) || stored.CredentialID != p.credentialID {
				t.Fatal("machine initiator confused with user, issuer or daemon credential")
			}
			p.expireAndSweepLost(t, id)
			got, err := p.svc.GetProcess(tenantMember(t.Context(), p.tenantID), info.ProcessKey)
			if err != nil || got.Initiator != tc.want || got.Outcome == nil || got.Outcome.Kind != spi.Lost || len(p.daemon.spawns) != 1 {
				t.Fatalf("replacement changed or replayed the original attempt: %v", err)
			}
		})
	}
}

func TestInitiatorRequiredBeforeDispatch(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	in := process.LaunchInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: domain.NewExecutionID(), Script: "once"}
	key := authctxtest.Machine(uuid.NewV7(), p.tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialIssuerID, key.ActorID = uuid.NewV7(), uuid.Nil()
	pat := authctxtest.Machine(uuid.NewV7(), p.tenantID, authctx.CredentialPAT, public.PermUse)
	foreign := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse)
	for _, ac := range []authctx.AuthContext{key, pat, foreign} {
		got, err := p.svc.Launch(authctx.WithContext(t.Context(), ac), in)
		_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
		if got != (domain.Execution{}) || p.daemon.bootCalls != 0 || len(p.daemon.spawns) != 0 {
			t.Fatal("unverified principal reached the daemon or obtained an execution ID")
		}
	}
	_, err := p.svc.GetExecutionRecord(t.Context(), process.GetExecutionRecordInput{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: in.ExecutionID})
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
}

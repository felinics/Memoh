package integration_test

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type cliProcess struct {
	id    string
	proof []byte
}

func cliStart(cmd *linkv1.Command) cliProcess {
	spec := cmd.GetSpawn().GetSpec()
	return cliProcess{id: cmd.GetExecutionId(), proof: spec.GetToolCredential()}
}

func (run cliProcess) requireAgentOrigin(t *testing.T, stored domain.Execution, r startReservation) {
	t.Helper()
	origin := stored.ToolOrigin
	if run.id != stored.ID.String() || len(run.proof) != sha256.Size || !origin.Matches(run.proof) || origin.Kind != "agent" || origin.MemberID != r.intent.ActorID ||
		origin.AgentSessionID != r.request.SessionID.String() || origin.CredentialID != "" {
		t.Fatal("the original agent session, member and process proof were not bound together")
	}
}

func requireToolAllowed(t *testing.T, svc *process.Service, proof []byte) {
	t.Helper()
	if _, err := svc.ResolveToolCredential(t.Context(), proof); err != nil {
		t.Fatalf("ResolveToolCredential unexpectedly denied: %v", err)
	}
}

func requireToolDenied(t *testing.T, svc *process.Service, proof []byte) {
	t.Helper()
	if _, err := svc.ResolveToolCredential(t.Context(), proof); err == nil {
		t.Fatal("ResolveToolCredential unexpectedly allowed a denied credential")
	}
}

func TestWorkspaceOperationForwardedCLI(t *testing.T) {
	for _, change := range []string{"member access", "holder handoff"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f, tenant := newFixture(t), uuid.NewV7()
			f.tenants.tenant.ID = iampub.TenantIDFromUUID(tenant)
			ws := f.registerWorkspace(t, tenant)
			workspace := ws.ID
			manager := tenantMember(t.Context(), tenant)
			caps := []string{"pty", "exec_v1", "files_v3", "cli_v3"}
			routes := terminalRouteTable(t)
			forward := f.terminalForwarder(routes)
			holder, rpc, stop := startTerminalHolder(t, f, ws, routes, forward)
			guest := holder.connect(t, "shell", caps)
			route, found, err := routes.Lookup(t.Context(), tenant, workspace)
			if err != nil || !found || route.Credential != ws.credentialID || forward.Peers[route.Holder] != rpc {
				t.Fatal("route did not identify the holder", err)
			}
			observed := &observedPeer{HolderServiceClient: rpc}
			forward.Peers[route.Holder] = observed
			base := f.svc.processService.Base
			caller := process.New(process.Dependencies{
				Base: base, Daemon: remoteDaemon(routes, forward), Events: f.events,
				Terminals: f.termAdapter, ToolIndex: f.toolIndex,
				Routes: routes.Lookup,
			})
			id := public.NewExecutionID()
			r := reserveClientAttempt(tenant, workspace, id)
			r.intent.ActorID = f.memberID
			authority := newStartAuthority(r)
			holderOperations(holder.links, holder.Service, authority)
			operations := clientops.New(caller, nil, authority)
			run := startForwardedCLI(t, guest, operations, r, id)
			stored := f.storedExecution(t, tenant, workspace, id)
			run.requireAgentOrigin(t, stored, r)
			if stored.ID != id || stored.WorkspaceID != workspace || stored.CredentialID != ws.credentialID || stored.BootSequence != guest.welcome.GetStartSequence() ||
				stored.Initiator != r.intent.ActorID || stored.InitiatorType != string(authctx.PlaneCustomer) || !stored.SpawnMayHaveBeenSent || !f.terminalRecord(t, tenant, workspace, id).StartConfirmed {
				t.Fatal("forwarded CLI changed the start evidence")
			}
			authority.publish(startReservation{})
			requireToolAllowed(t, holder.Service, run.proof)
			guest.barrier(t)
			if change == "member access" {
				f.tenants.removeMember(tenant, f.memberID)
				requireToolDenied(t, holder.Service, run.proof)
				f.tenants.restoreMember(tenant, f.memberID)
				requireToolAllowed(t, holder.Service, run.proof)
			} else {
				stop()
				nextHolder, _, _ := startTerminalHolder(t, f, ws, routes, forward)
				next := nextHolder.connect(t, "shell", caps, id.String())
				if next.welcome.GetStartSequence() != guest.welcome.GetStartSequence() || next.welcome.GetEpoch() <= guest.welcome.GetEpoch() {
					t.Fatal("handoff did not replace the connection on the original run")
				}
				current, present, lookupErr := routes.Lookup(t.Context(), tenant, workspace)
				if lookupErr != nil || !present || current.Holder == route.Holder || current.Credential != ws.credentialID || current.Epoch != next.welcome.GetEpoch() {
					t.Fatal("the new holder did not publish its own route and epoch", lookupErr)
				}
				requireToolAllowed(t, nextHolder.Service, run.proof)
				guest = next
			}
			guest.finishAndWait(t, &linkServer{TenantID: tenant, Terminals: f.terminals}, workspace, exitReport(id.String(), 23, 0))
			requireToolDenied(t, holder.Service, run.proof)
			if observed.calls != 1 || authority.rejected.Load() != 0 {
				t.Fatal("CLI repeated dispatch or consulted the suspended worker")
			}
			catalog := registry.New(registry.Dependencies{Base: base, Credentials: f.svc.credentialService, CursorSealer: catalogSealer(t, f), Executions: f.termAdapter})
			page, err := catalog.ListExecutions(manager, workspace, 2, "")
			if err != nil || len(page.Items) != 1 || page.Items[0].ID != id.String() || page.Items[0].Phase != public.ExecutionPhaseFinished ||
				page.Items[0].ExitCode == nil || *page.Items[0].ExitCode != 23 {
				t.Fatal("expected the single finished execution", err)
			}
		})
	}
}

func startForwardedCLI(t *testing.T, guest *linkPeer, operations sessionpub.WorkspaceOperations, r startReservation, id domain.ExecutionID) cliProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	done := runClientCall(ctx, operations.StartExecution, r.request)
	var run cliProcess
	select {
	case frame := <-guest.received:
		cmd := frame.GetCommand()
		run = cliStart(cmd)
		if cmd.GetId() == "" || cmd.GetExecutionId() != id.String() || cmd.GetStartSequence() != guest.welcome.GetStartSequence() ||
			len(run.proof) != sha256.Size || cmd.GetSpawn().GetSpec().GetDir() != r.intent.Directory {
			t.Fatal("expected a CLI-enabled command for the reserved execution")
		}
		reply := linkDefaultReply(cmd)
		reply.CommandId = cmd.GetId()
		guest.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: reply}})
	case reply := <-done:
		t.Fatal("start returned without dispatching to the daemon", reply.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case reply := <-done:
		if reply.err != nil || reply.result != (sessionpub.ExecutionResult{ExecutionID: id, Phase: public.ExecutionPhaseRunning}) {
			t.Fatal("daemon reply failed to confirm the original execution", reply.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return run
}

func TestWorkspaceOperationSharedMachineCLI(t *testing.T) {
	for _, change := range []string{
		"unsupported", "disable and enable", "membership", "stop", "exit", "credential", "reconnect", "new boot",
		"later attempt", "different initiator",
	} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			registrar := srv.Member(t.Context())
			actor, _ := authctx.FromContext(srv.Member(t.Context()))
			ws, err := srv.API.RegisterMachine(registrar, registry.RegisterMachineInput{OwnerScope: "tenant", TenantID: srv.TenantID, Name: "portable"})
			if err != nil {
				t.Fatal(err)
			}
			machine := srv.bindForUser(t, registrarID(registrar, t), ws.ID)
			capabilities := []string{"pty", "exec_v1", "cli_v3"}
			if change == "unsupported" {
				capabilities = []string{"pty", "exec_v1"}
			}
			peer, welcome := connectOperationPeer(t, srv, machine, "original", linkDefaultReply, capabilities...)
			id := public.NewExecutionID()
			r := reserveClientAttempt(srv.TenantID, ws.ID, id)
			r.intent.ActorID = actor.ActorID
			authority := newStartAuthority(r)
			operations := holderOperations(srv.links, srv.executions, authority)
			if change == "membership" {
				otherID := public.NewExecutionID()
				foreign := reserveClientAttempt(srv.TenantID, ws.ID, otherID)
				srv.tenants.removeMember(srv.TenantID, foreign.intent.ActorID)
				authority.publish(foreign)
				if got, e := operations.StartExecution(t.Context(), foreign.request); e == nil || got != (sessionpub.ExecutionResult{}) || srv.SpawnCount(otherID) != 0 {
					t.Fatal("a nonmember started a command")
				}
			}
			authority.publish(r)
			got, err := operations.StartExecution(t.Context(), r.request)
			if err != nil || got != (sessionpub.ExecutionResult{ExecutionID: id, Phase: public.ExecutionPhaseRunning}) {
				t.Fatal("shared machine command did not start", err)
			}
			cmd := peer.next(t).GetCommand()
			run := cliStart(cmd)
			if cmd.GetExecutionId() != id.String() || cmd.GetSpawn() == nil || (len(run.proof) == 0) != (change == "unsupported") {
				t.Fatal("unexpected shared machine command or CLI negotiation")
			}
			stored := linkGetExecutionRecord(t, srv, ws.ID, id)
			if stored.ID != id || stored.WorkspaceID != ws.ID || stored.Initiator != actor.ActorID ||
				stored.InitiatorType != string(authctx.PlaneCustomer) || stored.CredentialID != machine.CredentialID || !stored.SpawnMayHaveBeenSent || stored.BootSequence != welcome.GetStartSequence() {
				t.Fatal("shared machine start lost its actor, dispatch claim or machine binding")
			}
			if change == "unsupported" {
				return
			}
			run.requireAgentOrigin(t, stored, r)
			authority.publish(startReservation{})
			requireToolAllowed(t, srv.executions, run.proof)
			switch change {
			case "membership":
				srv.tenants.removeMember(srv.TenantID, actor.ActorID)
			case "later attempt", "different initiator":
				// Reusing the ID on the same boot must not transfer the original grant.
				next := stored
				next.ToolOrigin = domain.ToolOrigin{}
				if change == "later attempt" {
					next.CreatedAt = next.CreatedAt.Add(time.Microsecond)
				} else {
					other, _ := authctx.FromContext(registrar)
					next.Initiator = other.ActorID
				}
				replaceAttempt(t.Context(), t, srv.Redis, next, welcome.GetEpoch())
			case "disable and enable":
				if _, err = srv.API.ChangeWorkspace(registrar, ws.ID, domain.Rename, "renamed"); err != nil {
					t.Fatal(err)
				}
				requireToolAllowed(t, srv.executions, run.proof)
				for _, step := range []domain.Change{domain.Disable, domain.Enable} {
					if _, err = srv.API.ChangeWorkspace(registrar, ws.ID, step, ""); err != nil {
						t.Fatal(err)
					}
				}
			case "stop":
				if _, e := srv.executions.RequestKill(registrar, spi.ProcessKey{WorkspaceID: stored.WorkspaceID, ExecutionID: stored.ID}); e != nil {
					t.Fatal("stop failed", e)
				}
				if kill := peer.next(t).GetCommand(); kill.GetKill() == nil || kill.GetExecutionId() != id.String() {
					t.Fatal("stop reached the wrong execution")
				}
			case "exit":
				peer.finishAndWait(t, srv, ws.ID, exitReport(id.String(), 0, 0))
			case "credential":
				other := credential.New(credential.Dependencies{Base: srv.executions.Base, Events: srv.Events, Environment: iampub.EnvTest})
				if _, err = other.RevokeNativeBinding(machine.device.ctx, srv.TenantID, machine.WorkspaceID, machine.CredentialID); err != nil {
					t.Fatal(err)
				}
				requireToolDenied(t, srv.executions, run.proof)
				replacement := srv.bindForUser(t, registrarID(registrar, t), ws.ID)
				_, w := connectOperationPeer(t, srv, replacement, "original", linkDefaultReply, "pty", "exec_v1", "cli_v3")
				if replacement.CredentialID == machine.CredentialID || w.GetStartSequence() != welcome.GetStartSequence() || w.GetEpoch() <= welcome.GetEpoch() {
					t.Fatal("expected another credential on the original boot")
				}
			case "reconnect", "new boot":
				instance, reason := "original", linkv1.CloseReason_CLOSE_REASON_UNSPECIFIED
				if change == "new boot" {
					instance, reason = "replacement", linkv1.CloseReason_CLOSE_REASON_SUPERSEDED
				}
				_, w := connectOperationPeer(t, srv, machine, instance, linkDefaultReply, "pty", "exec_v1", "cli_v3")
				peer.requireClosedAs(t, reason)
				if (w.GetStartSequence() == welcome.GetStartSequence()) != (change == "reconnect") || (change == "reconnect" && w.GetEpoch() <= welcome.GetEpoch()) {
					t.Fatal("unexpected replacement connection")
				}
			}
			if change == "reconnect" {
				requireToolAllowed(t, srv.executions, run.proof)
				srv.tenants.removeMember(srv.TenantID, actor.ActorID)
			}
			requireToolDenied(t, srv.executions, run.proof)
			if srv.SpawnCount(id) != 1 || authority.rejected.Load() != 0 {
				t.Fatal("CLI replayed the command or consulted a suspended worker")
			}
		})
	}
}

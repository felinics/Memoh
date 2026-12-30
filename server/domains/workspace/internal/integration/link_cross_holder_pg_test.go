package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type spawnNetwork struct {
	caller *linkServer
	holder *daemon.Client
	edge   *rpckittest.EdgeServer
	secret config.Secret
	routes routing.Table
	target shared.Route
	wire   *forwardingv1.ForwardSpawnRequest
	sends  atomic.Int32
}

type observedPeer struct {
	forwardingv1connect.HolderServiceClient
	request *forwardingv1.ForwardSpawnRequest
	calls   int
	mode    string
	before  func()
	after   func(error) error
}

func (p *observedPeer) ForwardSpawn(ctx context.Context, req *forwardingv1.ForwardSpawnRequest) (*forwardingv1.ForwardSpawnResponse, error) {
	p.request = req
	p.calls++
	if p.mode == "capture" {
		return nil, context.DeadlineExceeded
	}
	if p.before != nil {
		p.before()
	}
	resp, err := p.HolderServiceClient.ForwardSpawn(ctx, req)
	if p.after != nil {
		if err = p.after(err); err != nil {
			return nil, err
		}
	}
	if p.mode == "lost RPC reply" && err == nil {
		return nil, context.DeadlineExceeded
	}
	if p.mode == "invalid RPC receipt" && err == nil {
		resp.SealedReply.Ciphertext = "invalid"
	}
	return resp, err
}

func connectSpawnNetwork(t *testing.T, mode string) (*spawnNetwork, process.LaunchInput) {
	t.Helper()
	holderRedis, callerRedis := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, holderRedis, nil)
	table := srv.redisRoutes(holderRedis, 0)
	srv.StartRoutedHolder(t, table)
	n := &spawnNetwork{caller: srv, secret: config.NewSecret(rand.Text()), routes: srv.redisRoutes(callerRedis, 0)}
	id := domain.NewExecutionID()
	script := "echo " + rand.Text()
	dir, value := "/tmp/"+rand.Text(), rand.Text()
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	p.answer = func(command *linkv1.Command) *linkv1.CommandReply {
		if spawn := command.GetSpawn(); spawn != nil {
			n.sends.Add(1)
			spec := spawn.GetSpec()
			if command.GetExecutionId() != id.String() || spec.GetScript() != script ||
				spec.GetTimeoutNanos() != 123456789 || spec.GetDir() != dir || !slices.Equal(spec.GetEnv(), []string{"A=", "EXTRA=" + value}) {
				t.Error("unexpected command delivered to daemon")
			}
		}
		if mode == "failed" {
			return linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_START_FAILED)
		}
		if mode == "uncertain" {
			return linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_UNSPECIFIED)
		}
		return linkDefaultReply(command)
	}
	p.handshake(t, srv.WorkspaceID, "run")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	var err error
	rpc := link.HolderRPC{Routes: table, Receiver: srv.Receiver}
	n.holder = srv.Receiver.Daemon
	n.edge = rpckittest.NewEdgeServer(t, rpc.RegisterInternal,
		rpckittest.WithPlane(commonv1.Plane_PLANE_INTERNAL), rpckittest.WithTLS(),
		rpckittest.WithInterceptors(rpckit.NewInternalServerInterceptor(n.secret)))
	srv.StartRevocationHolder(t, callerRedis)
	if _, err = srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID); err == nil {
		t.Fatal("caller has an unexpected local route")
	}
	var found bool
	n.target, found, err = n.routes.Lookup(t.Context(), srv.TenantID, srv.WorkspaceID)
	if err != nil || !found || n.target.Holder == srv.Receiver.Holder {
		t.Fatalf("missing remote holder: %v, %v", found, err)
	}
	in := process.LaunchInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id, Timeout: 123456789, Script: script, Dir: dir, Env: map[string]string{"A": "", "EXTRA": value}}
	return n, in
}

func newSpawnNetwork(t *testing.T, mode string) *spawnNetwork {
	t.Helper()
	n, in := connectSpawnNetwork(t, mode)
	srv, id := n.caller, in.ExecutionID
	peer := &observedPeer{HolderServiceClient: n.client(n.secret), mode: mode}
	sender := link.Forwarder{Keyring: srv.keyring, RouteCurrent: n.routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{n.target.Holder: peer}}
	caller := srv.RemoteCaller(n.routes, sender)
	result, err := caller.Launch(srv.Member(t.Context()), in)
	switch mode {
	case "ok":
		if err != nil || !result.SpawnMayHaveBeenSent {
			t.Fatalf("forwarded startup: %+v %v", result, err)
		}
	case "failed":
		_ = apperrtest.RequireCode(t, err, public.CodeStartFailed)
	default:
		if ae := apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown); ae.Retryable {
			t.Fatal("ambiguous startup was advertised as retryable")
		}
	}
	if !result.SpawnMayHaveBeenSent {
		t.Fatal("forwarded call incorrectly ruled out delivery")
	}
	stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id)
	if stored.SpawnMayHaveBeenSent != (mode != "capture") || (mode != "failed" && stored.Result != nil) || (mode == "failed" && (stored.Result == nil || stored.Result.Result != domain.ResultStartFailed)) {
		t.Fatalf("unexpected stored startup state: %+v", stored)
	}
	if _, err = caller.GetExecutionRecord(t.Context(), process.GetExecutionRecordInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id}); err != nil || peer.calls != 1 {
		t.Fatalf("repeat creation sent %d calls: %v", peer.calls, err)
	}
	n.wire = peer.request
	target := &forwardingv1.Target{
		HolderId: n.target.Holder.String(), WorkspaceId: srv.WorkspaceID.String(), CredentialId: n.target.Credential.String(),
		StartSequence: n.target.Start, Epoch: n.target.Epoch,
	}
	if !proto.Equal(n.wire.GetTarget(), target) || n.wire.GetTenantId() != srv.TenantID.String() ||
		n.wire.GetExecutionId() != id.String() || n.wire.GetSealedCommand().GetCiphertext() == "" || n.wire.GetExpiresUnixMillis() <= 0 {
		t.Fatal("outbound request changed the selected connection or the command")
	}
	raw, err := proto.Marshal(n.request(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, plain := range []string{in.Script, in.Dir, in.Env["EXTRA"]} {
		if bytes.Contains(raw, []byte(plain)) {
			t.Fatal("plaintext command crossed the forwarding boundary")
		}
	}
	return n
}

func (n *spawnNetwork) request(t *testing.T) *forwardingv1.ForwardSpawnRequest {
	t.Helper()
	return proto.CloneOf(n.wire)
}

func (n *spawnNetwork) client(secret config.Secret) forwardingv1connect.HolderServiceClient {
	cfg := rpckit.DefaultClientConfig(n.edge.URL())
	cfg.SharedSecret = secret
	client := rpckit.NewClientWithInterceptors(n.edge.Client(), n.edge.URL(), []connect.ClientInterceptor{rpckit.NewClientInterceptor(cfg)})
	return forwardingv1connect.NewHolderServiceClient(client)
}

func TestNonHolderDeliversASealedSpawnOverInternalRPC(t *testing.T) {
	for _, mode := range []string{"ok", "failed", "uncertain", "lost RPC reply", "invalid RPC receipt"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			n := newSpawnNetwork(t, mode)
			if n.sends.Load() != 1 {
				t.Fatalf("remote spawn: %d sends", n.sends.Load())
			}
			_, err := n.client(n.secret).ForwardSpawn(t.Context(), n.request(t))
			rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
			if n.sends.Load() != 1 {
				t.Fatal("an internal RPC retry dispatched a second spawn")
			}
		})
	}
}

func TestForwardedSpawnRevocationAcrossClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sends  int32
		result domain.Result
	}{
		{"received", 0, domain.ResultStartFailed},
		{"lost rejection", 0, ""},
		{"competing claim", 1, ""},
		{"canceled", 0, domain.ResultCanceled},
		{"revoked after start", 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n, in := connectSpawnNetwork(t, "ok")
			srv, id := n.caller, in.ExecutionID
			peer := &observedPeer{HolderServiceClient: n.client(n.secret)}
			caller := srv.RemoteCaller(n.routes, link.Forwarder{Keyring: srv.keyring, RouteCurrent: n.routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{n.target.Holder: peer}})
			var original domain.Execution
			peer.before = func() {
				original = linkGetExecutionRecord(t, srv, srv.WorkspaceID, id)
				if original.SpawnMayHaveBeenSent || original.Result != nil || original.ID != id || original.BootSequence != n.target.Start {
					t.Fatal("expected an unclaimed execution before forwarding")
				}
				if tc.name != "revoked after start" {
					srv.tenants.removeMember(original.TenantID, original.Initiator)
				}
			}
			peer.after = func(err error) error {
				if tc.name == "revoked after start" {
					if err != nil || n.sends.Load() != 1 {
						t.Fatal("expected a successful start before revocation", err)
					}
					srv.tenants.removeMember(original.TenantID, original.Initiator)
					_, replayErr := peer.HolderServiceClient.ForwardSpawn(t.Context(), peer.request)
					rpckittest.RequireCode(t, replayErr, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
					return replayErr
				}
				rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
				if linkGetExecutionRecord(t, srv, srv.WorkspaceID, id) != original || n.sends.Load() != 0 {
					t.Fatal("the holder changed the denied attempt")
				}
				switch tc.name {
				case "lost rejection":
					return context.DeadlineExceeded
				case "competing claim":
					srv.tenants.restoreMember(original.TenantID, original.Initiator)
					if _, e := peer.HolderServiceClient.ForwardSpawn(t.Context(), peer.request); e != nil {
						t.Fatal(e)
					}
				case "canceled":
					if _, e := srv.Terminals.Stop(t.Context(), terminals.StopRequest{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, ExecutionID: id, StopID: "stop-" + id.String()}); e != nil {
						t.Fatal(e)
					}
				}
				return err
			}
			prior := srv.Events.Len()
			got, err := caller.Launch(srv.Member(t.Context()), in)
			stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, id)
			if peer.calls != 1 || !stored.SameAttempt(original) || stored.FinalEventID != "" {
				t.Fatal("unexpected retry or execution identity change")
			}
			if tc.name == "received" || tc.name == "canceled" || tc.name == "competing claim" {
				_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
				if got != (domain.Execution{}) {
					t.Fatal("revoked member received an execution")
				}
				if tc.name == "received" {
					srv.tenants.restoreMember(original.TenantID, original.Initiator)
					_, replayErr := peer.HolderServiceClient.ForwardSpawn(t.Context(), peer.request)
					rpckittest.RequireCode(t, replayErr, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
				}
			} else if ae := apperrtest.RequireCode(t, err, public.CodeOutcomeUnknown); ae.Retryable {
				t.Fatal("ambiguous startup was advertised as retryable")
			}
			if stored.SpawnMayHaveBeenSent != (tc.sends != 0) || n.sends.Load() != tc.sends {
				t.Fatal("the late reply changed dispatch evidence")
			}
			notices := srv.Events.Snapshot()[prior:]
			if tc.result == "" {
				if stored.Result != nil || len(notices) != 0 {
					t.Fatal("unconfirmed rejection or conflicting evidence produced a result")
				}
				return
			}
			if tc.name == "canceled" {
				if stored.Result == nil || stored.Result.Result != domain.ResultCanceled {
					t.Fatalf("expected canceled outcome, got %+v", stored.Result)
				}
				return
			}
			if stored.Result == nil || stored.Result.Result != tc.result || stored.Result.FinishedAt.IsZero() || len(notices) != 1 {
				t.Fatal("expected one confirmed outcome and notification")
			}
			notice, ok := notices[0].Data.(public.ProcessResultAvailableV1)
			if !ok || notice.ExecutionID != original.ID.String() || notice.TenantID != original.TenantID || notice.WorkspaceID != original.WorkspaceID.UUID() || !notices[0].Time.Truncate(time.Millisecond).Equal(stored.Result.FinishedAt.Truncate(time.Millisecond)) {
				t.Fatal("result notification does not identify the committed outcome")
			}
		})
	}
}

func TestInternalSpawnRequiresWorkloadTokenAndDeadline(t *testing.T) {
	t.Parallel()
	n := newSpawnNetwork(t, "capture")
	for _, secret := range []config.Secret{{}, config.NewSecret(rand.Text())} {
		_, err := n.client(secret).ForwardSpawn(t.Context(), n.request(t))
		rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, authctx.CodeInvalidInternalToken)
	}
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("X-Memoh-Internal-Token", n.secret.ExposeSecret())
	raw := forwardingv1connect.NewHolderServiceClient(n.edge.ConnectClient())
	_, err := raw.ForwardSpawn(ctx, n.request(t))
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, "")
	if n.sends.Load() != 0 {
		t.Fatal("unauthorized request reached the daemon")
	}
}

func TestInternalSpawnRejectsMismatchesBeforeSending(t *testing.T) {
	t.Parallel()
	n := newSpawnNetwork(t, "capture")
	client := n.client(n.secret)
	for name, mutate := range map[string]func(*forwardingv1.ForwardSpawnRequest){
		"other holder":     func(r *forwardingv1.ForwardSpawnRequest) { r.Target.HolderId = uuid.NewV7().String() },
		"other workspace":  func(r *forwardingv1.ForwardSpawnRequest) { r.Target.WorkspaceId = public.NewWorkspaceID().String() },
		"other credential": func(r *forwardingv1.ForwardSpawnRequest) { r.Target.CredentialId = domain.NewCredentialID().String() },
		"boot":             func(r *forwardingv1.ForwardSpawnRequest) { r.Target.StartSequence++ },
		"epoch":            func(r *forwardingv1.ForwardSpawnRequest) { r.Target.Epoch++ },
		"tenant":           func(r *forwardingv1.ForwardSpawnRequest) { r.TenantId = uuid.NewV7().String() },
		"execution":        func(r *forwardingv1.ForwardSpawnRequest) { r.ExecutionId = domain.NewExecutionID().String() },
		"expiry":           func(r *forwardingv1.ForwardSpawnRequest) { r.ExpiresUnixMillis++ },
		"ciphertext":       func(r *forwardingv1.ForwardSpawnRequest) { r.SealedCommand.Ciphertext = "invalid" },
	} {
		t.Run(name, func(t *testing.T) {
			req := n.request(t)
			mutate(req)
			_, err := client.ForwardSpawn(t.Context(), req)
			rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
		})
	}
	bad := n.request(t)
	bad.SealedCommand = nil
	_, err := client.ForwardSpawn(t.Context(), bad)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	bad = n.request(t)
	bad.Target.HolderId = n.edge.URL()
	_, err = client.ForwardSpawn(t.Context(), bad)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	id, err := domain.ParseExecutionID(n.wire.GetExecutionId())
	if err != nil {
		t.Fatal(err)
	}
	bad = n.request(t)
	bad.ExecutionId = id.UUID().String()
	_, err = client.ForwardSpawn(t.Context(), bad)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	rec, found, err := n.caller.Terminals.Get(t.Context(), n.caller.TenantID, n.caller.WorkspaceID, id)
	if err != nil || !found {
		t.Fatal("missing execution", err)
	}
	if _, err = n.caller.Terminals.Claim(t.Context(), terminals.ClaimRequest{
		TenantID: n.caller.TenantID, WorkspaceID: n.caller.WorkspaceID, ExecutionID: id,
		CredentialID: rec.CredentialID, BootSequence: rec.BootSequence,
		ConnectionEpoch: rec.ConnectionEpoch, AccessRevision: rec.AccessRevision,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = client.ForwardSpawn(t.Context(), n.request(t))
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
	if n.sends.Load() != 0 {
		t.Fatal("mismatched or previously claimed spawn reached the daemon")
	}
}

func TestInternalSpawnRejectsStaleRoutesAndUntrustedHolders(t *testing.T) {
	for _, name := range []string{"missing route", "unconfigured holder", "newer Hello", "revoked in database"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newSpawnNetwork(t, "capture")
			srv := n.caller
			ctx := t.Context()
			peer := &observedPeer{HolderServiceClient: n.client(n.secret)}
			sender := link.Forwarder{Keyring: srv.keyring, RouteCurrent: n.routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{n.target.Holder: peer}}
			var undelivered shared.ForwardedSpawn
			if name == "missing route" || name == "unconfigured holder" {
				undelivered = captureSpawn(t, srv, n.target, domain.NewExecutionID(), "once")
			}
			switch name {
			case "missing route":
				if err := n.routes.Remove(ctx, srv.TenantID, srv.WorkspaceID, n.target); err != nil {
					t.Fatal(err)
				}
			case "unconfigured holder":
				next := openLinkPeer(t, srv, srv.linkWorkspace)
				next.handshake(t, srv.WorkspaceID, "run")
				welcome := next.next(t).GetWelcome()
				target := shared.Route{Holder: srv.Receiver.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
				if target.Holder == n.target.Holder || target.Start != n.target.Start || target.Epoch <= n.target.Epoch {
					t.Fatal("expected a newer connection of the same run on a different holder")
				}
				next.hello(t, target.Start)
				waitForConnectionRoute(t, srv, srv.WorkspaceID)
				if ok, err := n.routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, target); !ok || err != nil {
					t.Fatalf("replacement: %v, %v", ok, err)
				}
			case "newer Hello":
				srv.InterceptSpawn(func(func() error) error { return context.DeadlineExceeded })
				next, boot := linkNewRun(t, srv, "run")
				next.hello(t, boot)
				waitForConnectionRoute(t, srv, srv.WorkspaceID)
			case "revoked in database":
				srv.RevokeElsewhere(t)
			}
			if name == "newer Hello" || name == "revoked in database" {
				current, found, lookupErr := n.routes.Lookup(ctx, srv.TenantID, srv.WorkspaceID)
				boot, bootErr := n.holder.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
				if lookupErr != nil || !found || current != n.target || bootErr != nil || boot.Sequence != n.target.Start || boot.CredentialID != n.target.Credential {
					t.Fatalf("original route and socket must survive until database validation: route=%v, found=%v, boot=%v, errors=%v %v", current, found, boot, lookupErr, bootErr)
				}
			}
			if name == "missing route" || name == "unconfigured holder" {
				if possible, err := sender.ForwardSpawn(ctx, n.target, srv.WorkspaceID, undelivered); possible || !errors.Is(err, process.ErrNotSent) || peer.request != nil {
					t.Fatalf("unexpected peer resolution: %v", err)
				}
			}
			_, err := peer.ForwardSpawn(ctx, n.request(t))
			rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
			if n.sends.Load() != 0 {
				t.Fatal("stale route delivered a command")
			}
		})
	}
}

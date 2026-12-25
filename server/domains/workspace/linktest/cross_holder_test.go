package linktest_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type spawnNetwork struct {
	caller *linktest.Server
	holder *link.Daemon
	edge   *rpckittest.EdgeServer
	secret config.Secret
	routes link.RedisRoutes
	target link.Route
	job    shared.ForwardedSpawn
	sends  atomic.Int32
}

type observedPeer struct {
	forwardingv1connect.SpawnServiceClient
	request *forwardingv1.ForwardSpawnRequest
	calls   int
	mode    string
}

func (p *observedPeer) ForwardSpawn(ctx context.Context, req *forwardingv1.ForwardSpawnRequest) (*forwardingv1.ForwardSpawnResponse, error) {
	p.request = req
	p.calls++
	if p.mode == "capture" {
		return nil, context.DeadlineExceeded
	}
	resp, err := p.SpawnServiceClient.ForwardSpawn(ctx, req)
	if p.mode == "lost RPC reply" && err == nil {
		return nil, context.DeadlineExceeded
	}
	return resp, err
}

func newSpawnNetwork(t *testing.T, mode string) *spawnNetwork {
	t.Helper()
	holderRedis, callerRedis := revocationClients(t)
	srv := linktest.NewWithRevocations(t, holderRedis)
	directory := link.RedisRoutes{Client: holderRedis}
	srv.StartRoutedHolder(t, directory)
	n := &spawnNetwork{caller: srv, secret: config.NewSecret(rand.Text()), routes: link.RedisRoutes{Client: callerRedis}}
	id := domain.NewTerminalID()
	args := []string{"echo", rand.Text()}
	dir, value := "/tmp/"+rand.Text(), rand.Text()
	p := open(t, srv, srv.Workspace)
	p.answer = func(command *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if command.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN {
			n.sends.Add(1)
			if command.GetTerminalId() != id.String() || !slices.Equal(command.GetArgv(), args) ||
				command.GetTimeoutNanos() != 123456789 || command.GetDir() != dir || !slices.Equal(command.GetEnv(), []string{"A=", "EXTRA=" + value}) {
				t.Error("unexpected command delivered to daemon")
			}
		}
		if mode == "failed" {
			return linkv1.ReplyStatus_REPLY_STATUS_START_FAILED, true
		}
		if mode == "uncertain" {
			return linkv1.ReplyStatus_REPLY_STATUS_UNSPECIFIED, true
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
	p.handshake(t, srv.WorkspaceID, "run")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForRoute(t, srv, srv.WorkspaceID)
	var err error
	rpc := link.SpawnRPC{Routes: directory, Receiver: srv.Receiver}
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
	peer := &observedPeer{SpawnServiceClient: n.client(n.secret), mode: mode}
	sender := link.SpawnForwarder{Routes: n.routes, Peers: map[uuid.UUID]forwardingv1connect.SpawnServiceClient{n.target.Holder: peer}}
	in := domain.LaunchInput{TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Timeout: 123456789, Argv: args, Dir: dir, Env: map[string]string{"A": "", "EXTRA": value}}
	caller := srv.RemoteCaller(sender)
	result, err := caller.Launch(srv.Manager(t.Context()), in)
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
	stored := getTerminal(t, srv, id)

	if stored.SpawnMayHaveBeenSent != (mode != "capture") || stored.Result != nil {
		t.Fatalf("unexpected stored startup state: %+v", stored)
	}
	if _, err = caller.GetTerminal(t.Context(), domain.GetTerminalInput{TenantID: srv.TenantID, TerminalID: id}); err != nil || peer.calls != 1 {
		t.Fatalf("repeat creation sent %d calls: %v", peer.calls, err)
	}
	if err = json.Unmarshal(peer.request.GetSealedCommandJson(), &n.job); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(peer.request, n.request(t)) {
		t.Fatal("outbound request changed the selected connection or the command")
	}
	for _, plain := range []string{args[1], dir, value} {
		if bytes.Contains(n.request(t).GetSealedCommandJson(), []byte(plain)) {
			t.Fatal("plaintext command crossed the forwarding boundary")
		}
	}
	return n
}

func (n *spawnNetwork) request(t *testing.T) *forwardingv1.ForwardSpawnRequest {
	t.Helper()
	raw, err := json.Marshal(n.job)
	if err != nil {
		t.Fatal(err)
	}
	return &forwardingv1.ForwardSpawnRequest{HolderId: n.target.Holder.String(), WorkspaceId: n.caller.WorkspaceID.String(), CredentialId: n.target.Credential.String(), StartSequence: n.target.Start, Epoch: n.target.Epoch, SealedCommandJson: raw}
}

func (n *spawnNetwork) client(secret config.Secret) forwardingv1connect.SpawnServiceClient {
	cfg := rpckit.DefaultClientConfig(n.edge.URL())
	cfg.SharedSecret = secret
	client := rpckit.NewClientWithInterceptors(n.edge.Client(), n.edge.URL(), []connect.ClientInterceptor{rpckit.NewClientInterceptor(cfg)})
	return forwardingv1connect.NewSpawnServiceClient(client)
}

func TestNonHolderDeliversASealedSpawnOverInternalRPC(t *testing.T) {
	for _, mode := range []string{"ok", "failed", "uncertain", "lost RPC reply"} {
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

func TestInternalSpawnRequiresWorkloadTokenAndDeadline(t *testing.T) {
	t.Parallel()
	n := newSpawnNetwork(t, "capture")
	for _, secret := range []config.Secret{{}, config.NewSecret(rand.Text())} {
		_, err := n.client(secret).ForwardSpawn(t.Context(), n.request(t))
		rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, authctx.CodeInvalidInternalToken)
	}
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("X-Memoh-Internal-Token", n.secret.ExposeSecret())
	raw := forwardingv1connect.NewSpawnServiceClient(n.edge.ConnectClient())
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
		"other holder":     func(r *forwardingv1.ForwardSpawnRequest) { r.HolderId = uuid.NewV7().String() },
		"other workspace":  func(r *forwardingv1.ForwardSpawnRequest) { r.WorkspaceId = public.NewWorkspaceID().String() },
		"other credential": func(r *forwardingv1.ForwardSpawnRequest) { r.CredentialId = domain.NewCredentialID().String() },
		"boot":             func(r *forwardingv1.ForwardSpawnRequest) { r.StartSequence++ },
		"epoch":            func(r *forwardingv1.ForwardSpawnRequest) { r.Epoch++ },
		"tenant": func(r *forwardingv1.ForwardSpawnRequest) {
			r.SealedCommandJson = bytes.Replace(r.GetSealedCommandJson(), []byte(n.job.TenantID.String()), []byte(uuid.NewV7().String()), 1)
		},
		"terminal": func(r *forwardingv1.ForwardSpawnRequest) {
			r.SealedCommandJson = bytes.Replace(r.GetSealedCommandJson(), []byte(n.job.TerminalID.String()), []byte(uuid.NewV7().String()), 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := n.request(t)
			mutate(req)
			_, err := client.ForwardSpawn(t.Context(), req)
			rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
		})
	}
	bad := n.request(t)
	bad.SealedCommandJson = []byte(`{"argv":["true"]}`)
	_, err := client.ForwardSpawn(t.Context(), bad)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	bad = n.request(t)
	bad.HolderId = n.edge.URL()
	_, err = client.ForwardSpawn(t.Context(), bad)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	n.caller.SetSpawnSent(t, domain.TerminalIDFromUUID(n.job.TerminalID), true)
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
			peer := &observedPeer{SpawnServiceClient: n.client(n.secret)}
			sender := link.SpawnForwarder{Routes: n.routes, Peers: map[uuid.UUID]forwardingv1connect.SpawnServiceClient{n.target.Holder: peer}}
			switch name {
			case "missing route":
				if err := n.routes.Remove(ctx, srv.TenantID, srv.WorkspaceID, n.target); err != nil {
					t.Fatal(err)
				}
			case "unconfigured holder":
				target := n.target
				target.Holder, target.Epoch = uuid.NewV7(), target.Epoch+1
				if ok, err := n.routes.Publish(ctx, srv.TenantID, srv.WorkspaceID, target); !ok || err != nil {
					t.Fatalf("replacement: %v, %v", ok, err)
				}
			case "newer Hello":
				// Leave the Redis hint and the original socket in place. Only PG knows the newer epoch.
				srv.InterceptSpawn(func(func() error) error { return context.DeadlineExceeded })
				next, boot := newRun(t, srv, "run")
				next.hello(t, boot)
				waitForRoute(t, srv, srv.WorkspaceID)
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
				if possible, err := sender.ForwardSpawn(ctx, n.target, srv.WorkspaceID, n.job); possible || !errors.Is(err, process.ErrNotSent) || peer.request != nil {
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

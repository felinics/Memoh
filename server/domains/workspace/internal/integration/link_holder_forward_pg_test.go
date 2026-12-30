package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type callPeer struct {
	forwardingv1connect.HolderServiceClient
	last      *forwardingv1.ForwardCallRequest
	reply     *forwardingv1.ForwardCallResponse
	capture   bool
	dropAfter int
	calls     int
}

func (p *callPeer) ForwardCall(ctx context.Context, req *forwardingv1.ForwardCallRequest) (*forwardingv1.ForwardCallResponse, error) {
	p.calls++
	p.last = req
	if p.capture {
		return nil, context.DeadlineExceeded
	}
	resp, err := p.HolderServiceClient.ForwardCall(ctx, req)
	p.reply = resp
	if p.dropAfter == p.calls && err == nil {
		return nil, context.DeadlineExceeded
	}
	return resp, err
}

func remoteOperations(t *testing.T, setup func(*linkPeer)) (*linkServer, *process.Service, *callPeer) {
	t.Helper()
	srv, client, peer := remoteOperationLink(t, setup)
	return srv, srv.caller(client), peer
}

func remoteOperationLink(t *testing.T, setup func(*linkPeer)) (*linkServer, *daemon.Client, *callPeer) {
	t.Helper()
	cfg, srv, routes := startSpawnHolder(t, "operations")
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	setup(p)
	p.handshake(t, srv.WorkspaceID, "run")
	welcome := p.next(t).GetWelcome()
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	waitForSharedRoute(t, routes, srv, shared.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()})
	peer := &callPeer{HolderServiceClient: cfg.client(t)}
	caller := srv.remoteClient(routes, link.Forwarder{Keyring: srv.keyring, RouteCurrent: routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{cfg.Holder: peer}})
	return srv, caller, peer
}

func TestHolderReadsOriginalOutputAfterDaemonRestart(t *testing.T) {
	t.Parallel()
	cfg, srv, routes := startSpawnHolder(t, "operations")
	first, original := adoptShared(t, srv, routes, "original")
	ctx := srv.Member(t.Context())
	record, err := srv.API.Launch(ctx, srv.Attempt("cat"))
	if err != nil {
		t.Fatal(err)
	}
	event := linkExitEvent(record.ID)
	event.StdoutOffset = new(int64(9))
	first.finishAndWait(t, srv, srv.WorkspaceID, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: event}})

	unfinished, err := srv.API.Launch(ctx, srv.Attempt("cat"))
	if err != nil {
		t.Fatal(err)
	}

	var reads atomic.Int32
	var readBoot atomic.Uint64
	next := openLinkPeer(t, srv, srv.linkWorkspace)
	next.capabilities = []string{"pty", "exec_v1"}
	next.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
		read := cmd.GetReadOutput()
		if read == nil || cmd.GetExecutionId() != record.ID.String() ||
			read.GetOffset() != 5 || read.GetLimit() != 4 {
			t.Error("unexpected command or output range on the new run")
		}
		readBoot.Store(cmd.GetStartSequence())
		reads.Add(1)
		return linkOutputReply([]byte("tail"), 5, true)
	}
	next.handshake(t, srv.WorkspaceID, "restarted")
	welcome := next.next(t).GetWelcome()
	current := shared.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()}
	if current.Start <= original.Start {
		t.Fatal("daemon did not restart")
	}
	next.hello(t, current.Start)
	waitForSharedRoute(t, routes, srv, current)
	waitForConnectionRoute(t, srv, srv.WorkspaceID)

	remote := &callPeer{HolderServiceClient: cfg.client(t)}
	remoteClient := srv.remoteClient(routes, link.Forwarder{Keyring: srv.keyring, RouteCurrent: routes.Current, Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{cfg.Holder: remote}})
	caller := srv.caller(remoteClient)
	key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: record.ID}
	out, err := caller.ReadOutput(ctx, key, 5, 64)
	if !errors.Is(err, public.ErrWorkspaceRestarted) || len(out.Data) != 0 || reads.Load() != 0 || remote.calls != 0 || readBoot.Load() != 0 {
		t.Fatalf("history after restart: %+v, reads=%d, calls=%d, boot=%d, err=%v", out, reads.Load(), remote.calls, readBoot.Load(), err)
	}
	if err = caller.SendInput(ctx, key, []byte("input"), false); !errors.Is(err, io.ErrClosedPipe) || remote.calls != 0 {
		t.Fatalf("finished input after restart: calls=%d, err=%v", remote.calls, err)
	}
	unfinishedKey := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: unfinished.ID}
	if err = caller.SendInput(ctx, unfinishedKey, []byte("input"), false); !errors.Is(err, public.ErrWorkspaceRestarted) || remote.calls != 0 {
		t.Fatalf("unfinished input after restart: calls=%d, err=%v", remote.calls, err)
	}

	other := srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, other)
	foreign := linkLaunchExecution(t, srv, other.WorkspaceID)
	for _, tc := range []struct {
		name  string
		alter func(*domain.Execution)
		calls int
		want  error
	}{
		{"tenant", func(r *domain.Execution) { r.TenantID = uuid.NewV7() }, 0, process.ErrNotConnected},
		{"credential", func(r *domain.Execution) { r.CredentialID = domain.NewCredentialID() }, 0, process.ErrBootChanged},
		{"process boot", func(r *domain.Execution) { r.BootSequence = current.Start }, 1, process.ErrNotConnected},
		{"other workspace's process", func(r *domain.Execution) { r.ID = foreign.ID; r.BootSequence = current.Start }, 1, process.ErrNotConnected},
	} {
		forged := record
		tc.alter(&forged)
		before := remote.calls
		got, readErr := remoteClient.ReadOutput(ctx, process.ReadOutputRequest{
			TenantID: forged.TenantID, WorkspaceID: forged.WorkspaceID, ExecutionID: forged.ID,
			CredentialID: forged.CredentialID, BootSequence: forged.BootSequence, Offset: 5, Limit: 4,
		})
		if !errors.Is(readErr, tc.want) || len(got.Data) != 0 || remote.calls-before != tc.calls {
			t.Errorf("substituted %s: bytes=%d, calls=%d, err=%v", tc.name, len(got.Data), remote.calls-before, readErr)
		}
	}
	if reads.Load() != 0 {
		t.Fatal("a rejected request reached the daemon")
	}
}

func TestHolderRejectsRepeatedMutations(t *testing.T) {
	for _, operation := range []string{"file", "input"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			data, path := rand.Text(), rand.Text()
			var effects atomic.Int32
			srv, caller, peer := remoteOperations(t, func(p *linkPeer) {
				p.capabilities = []string{"pty", "exec_v1", "files_v3"}
				p.fileReply = func(file *linkv1.FileSystemRequest) *linkv1.FileSystemReply {
					if write := file.GetWrite(); operation != "file" || write == nil || write.GetPath() != path || string(write.GetData()) != data {
						t.Error("file request changed")
					}
					effects.Add(1)
					return &linkv1.FileSystemReply{Id: file.GetId(), Status: linkv1.FileStatus_FILE_STATUS_OK}
				}
				p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
					switch op := cmd.GetOperation().(type) {
					case *linkv1.Command_WriteStdin:
						write := op.WriteStdin
						if operation != "input" || string(write.GetData()) != data || write.GetWriteId() == "" {
							t.Error("input changed")
						}
						effects.Add(1)
					case *linkv1.Command_Spawn:
					default:
						t.Error("unexpected command")
					}
					return linkDefaultReply(cmd)
				}
			})
			ctx := srv.Member(t.Context())
			w, err := caller.Open(ctx, srv.WorkspaceID)
			if err != nil {
				t.Fatal(err)
			}
			p, err := w.Command("cat").Spawn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Detach()
			peer.dropAfter = peer.calls + 1
			switch operation {
			case "file":
				peer.dropAfter++
				err = w.Files().WriteFile(ctx, path, []byte(data), 0o600)
			case "input":
				err = p.SendInput(ctx, []byte(data))
			}
			if !errors.Is(err, public.ErrOutcomeUnknown) || effects.Load() != 1 || peer.calls != peer.dropAfter {
				t.Fatalf("unconfirmed effect: %d sends, %v", effects.Load(), err)
			}
			for _, sealed := range []*forwardingv1.Sealed{peer.last.GetSealedCall(), peer.reply.GetSealedReply()} {
				raw, marshalErr := proto.Marshal(sealed)
				if marshalErr != nil || sealed.GetCiphertext() == "" || bytes.Contains(raw, []byte(path)) || bytes.Contains(raw, []byte(data)) {
					t.Fatal("missing seal or clear payload")
				}
			}
			_, err = peer.HolderServiceClient.ForwardCall(ctx, peer.last)
			rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
			if effects.Load() != 1 {
				t.Fatal("replay reached the daemon")
			}
		})
	}
}

func TestHolderRejectsStaleInputBeforeTheFirstSend(t *testing.T) {
	for _, fault := range []string{"revoked", "reconnected", "other run", "other holder", "tampered"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			var writes atomic.Int32
			answer := func(cmd *linkv1.Command) *linkv1.CommandReply {
				if cmd.GetWriteStdin() != nil {
					writes.Add(1)
				}
				return linkDefaultReply(cmd)
			}
			srv, caller, peer := remoteOperations(t, func(p *linkPeer) { p.answer = answer })
			ctx := srv.Member(t.Context())
			info, err := caller.SpawnProcess(ctx, srv.WorkspaceID, public.CommandSpec{Script: "cat"})
			if err != nil {
				t.Fatal(err)
			}
			before := peer.calls
			denied := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), srv.TenantID))
			if err = caller.SendInput(denied, info.ProcessKey, []byte("no"), false); err == nil || peer.calls != before {
				t.Fatal("ingress skipped execute authorization")
			}
			peer.capture = true
			if err = caller.SendInput(ctx, info.ProcessKey, []byte("yes"), false); !errors.Is(err, public.ErrOutcomeUnknown) || peer.calls != before+1 {
				t.Fatal("expected a single intercepted input", err)
			}
			req := proto.CloneOf(peer.last)
			switch fault {
			case "revoked":
				srv.RevokeElsewhere(t)
			case "reconnected", "other run":
				run := "run"
				if fault == "other run" {
					run = "new"
				}
				p, seq := linkNewRunAnswering(t, srv, run, answer)
				p.hello(t, seq)
				linkRequireEventually(t, "new assignment", func() bool {
					b, e := srv.Daemon.CurrentBoot(ctx, srv.TenantID, srv.WorkspaceID)
					return e == nil && (b.Epoch > req.GetTarget().GetEpoch() || b.Sequence > req.GetTarget().GetStartSequence())
				})
			case "other holder":
				req.Target.HolderId = uuid.NewV7().String()
			case "tampered":
				req.SealedCall.Ciphertext = "invalid"
			}
			_, err = peer.HolderServiceClient.ForwardCall(ctx, req)
			rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
			if writes.Load() != 0 {
				t.Fatal("stale input was delivered")
			}
		})
	}
}

package link

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type patchClaimStore struct {
	*process.Service
	agentsessionpublic.ClientAuthority
	invocation agentsessionpublic.Invocation
	intent     agentsessionpublic.PatchIntent
	conn       *serverConn
	claims     int
}

type patchPeer struct {
	linkPeer
	store   *patchClaimStore
	sends   int
	matched bool
}

func (s *patchClaimStore) CheckLinkTarget(_ context.Context, _ shared.ForwardAccess, _ shared.OperationTarget) (domain.Execution, error) {
	return domain.Execution{}, nil
}

func (s *patchClaimStore) ResolvePatch(_ context.Context, e agentsessionpublic.Invocation) (agentsessionpublic.PatchIntent, func(context.Context) error, error) {
	if e != s.invocation {
		return agentsessionpublic.PatchIntent{}, nil, shared.Forbidden()
	}
	return s.intent, func(ctx context.Context) error {
		if e != s.invocation {
			return shared.Forbidden()
		}
		return ctx.Err()
	}, nil
}

func (s *patchClaimStore) ClaimDispatch(_ context.Context, e agentsessionpublic.Invocation) error {
	if s.conn.sendMu.TryLock() {
		s.conn.sendMu.Unlock()
		return errors.New("claim outside the send lock")
	}
	if e != s.invocation || s.claims != 0 {
		return shared.Forbidden()
	}
	s.claims++
	return nil
}

func (p *patchPeer) Send(msg any) error {
	p.sends++
	response, ok := msg.(*linkv1.ConnectResponse)
	req := response.GetFileRequest()
	if !ok || p.store.claims != 1 || req.GetApplyPatch().GetPatch() != patchInput || !slices.Equal(req.GetDirectories(), []string{"project"}) {
		return errors.New("incorrect dispatch")
	}
	p.matched = true
	// An empty success acknowledgement cannot prove the outcome of a patch.
	c := p.store.conn
	deliver(c, c.filePending, req.GetId(), &linkv1.FileSystemReply{Id: req.GetId(), Status: linkv1.FileStatus_FILE_STATUS_OK})
	return nil
}

func clientPatchCall(workspace public.WorkspaceID) holderCall {
	tenant, actor := uuid.NewV7(), uuid.NewV7()
	return holderCall{
		ID: uuid.NewV7(), Expires: time.Now().Add(time.Second).UnixMilli(),
		Access: shared.ForwardAccess{
			Tenant: tenant, Principal: actor, Revision: 3,
			Scope: domain.Caller{MemberID: actor, Session: true},
		},
		Payload: holderFile{
			Request: files.Request{Action: files.ApplyPatch, Directories: []string{"project"}, AccessRevision: 3, Data: []byte(patchInput)},
			ClientPatch: &agentsessionpublic.Invocation{
				TenantID: tenant, WorkspaceID: workspace, SessionID: agentsessionpublic.NewSessionID(),
				InstanceID: uuid.NewV7().String(), DispatchID: uuid.NewV7().String(),
				WorkerFence: strings.Repeat("a", 64),
			},
		},
	}
}

func TestHolderBindsPatchDispatchToOneFileOperation(t *testing.T) {
	t.Parallel()
	keys, workspace := forwardingKeys(t), public.NewWorkspaceID()
	route := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2}
	binding, call := callBinding(workspace, route), clientPatchCall(workspace)
	sealed, err := sealCall(keys, call, workspace, route)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := openCall(keys, sealed, workspace, route)
	file, ok := decoded.Payload.(holderFile)
	if err != nil || !ok || file.ClientPatch == nil {
		t.Fatalf("missing dispatch: %v", err)
	}
	if !reflect.DeepEqual(decoded, call) {
		t.Fatal("holder lost the dispatch or member identity")
	}
	if raw, sealErr := sealCall(keys, call, public.NewWorkspaceID(), route); raw != nil || !errors.Is(sealErr, process.ErrCommandUnreadable) {
		t.Fatal("rebound patch to a different workspace")
	}
	var original forwardingv1.Call
	if err = openPayload(keys, sealed, binding, &original); err != nil {
		t.Fatal(err)
	}
	for name, alter := range map[string]func(*forwardingv1.Call){
		"probe": func(in *forwardingv1.Call) { in.Operation = &forwardingv1.Call_ProbeId{ProbeId: call.ID.String()} },
		"command": func(in *forwardingv1.Call) {
			in.Operation = &forwardingv1.Call_Command{Command: &linkv1.Command{
				Id: call.ID.String(), ExecutionId: domain.NewExecutionID().String(), StartSequence: route.Start,
				Operation: &linkv1.Command_Kill{Kill: &linkv1.KillCommand{}},
			}}
		},
		"write": func(in *forwardingv1.Call) {
			in.GetFile().Operation = &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "file"}}
		},
		"credential as session": func(in *forwardingv1.Call) {
			in.Access.Session = false
			in.Access.PrincipalId = uuid.NewV7().String()
		},
		"another member":        func(in *forwardingv1.Call) { in.Access.MemberId = uuid.NewV7().String() },
		"second directory":      func(in *forwardingv1.Call) { in.GetFile().Directories = []string{"project", "other"} },
		"noncanonical instance": func(in *forwardingv1.Call) { in.ClientPatch.InstanceId = uuid.NewV4().String() },
		"no dispatch":           func(in *forwardingv1.Call) { in.ClientPatch.DispatchId = "" },
		"no lease":              func(in *forwardingv1.Call) { in.ClientPatch.WorkerFence = "" },
	} {
		t.Run(name, func(t *testing.T) {
			in := proto.CloneOf(&original)
			alter(in)
			wire, sealErr := sealPayload(keys, in, binding)
			if sealErr != nil {
				t.Fatal(sealErr)
			}
			if _, openErr := openCall(keys, wire, workspace, route); !errors.Is(openErr, process.ErrCommandUnreadable) {
				t.Fatal("accepted unrelated operation or invalid patch authority")
			}
		})
	}
}

func TestHolderClaimsPatchOnceDespiteAmbiguousReply(t *testing.T) {
	t.Parallel()
	workspace := public.NewWorkspaceID()
	call := clientPatchCall(workspace)
	file, ok := call.Payload.(holderFile)
	if !ok || file.ClientPatch == nil {
		t.Fatal("expected a patch dispatch")
	}
	store := &patchClaimStore{
		Service: process.New(process.Dependencies{}), invocation: *file.ClientPatch,
		intent: agentsessionpublic.PatchIntent{ActorID: call.Access.Principal, Directory: "project", Patch: patchInput},
	}
	handler := clientops.New(store.Service, nil, store)
	defer handler.Drain()
	peer := &patchPeer{store: store}
	peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		svc := NewService(nil, store, nil, Timing{})
		svc.Holder = uuid.NewV7()
		svc.SetClientChecks(handler)
		c := newServerConn(stream, svc, call.Access.Tenant, domain.NewCredentialID())
		defer c.silence.Stop()
		defer c.Close(connections.CloseUnspecified)
		store.conn, c.caps.SupportsFiles = c, true
		svc.registry.Track(c.entry)
		svc.registry.Assign(c.entry, workspace, connection.Assignment{
			StartSequence: 1, Epoch: 2,
			Identity: connection.Identity{TenantID: call.Access.Tenant, WorkspaceID: workspace},
		})
		if !svc.registry.Adopt(c.entry) {
			t.Fatal("could not establish the route")
		}
		send := func(r files.Request) (files.Result, error) {
			return c.fileCall(t.Context(), r, call.operation(c.forwardRoute(svc.Holder), r.AccessRevision))
		}
		wrong := file.Request
		wrong.Directories = []string{"other"}
		if _, err := send(wrong); err == nil || store.claims != 0 || peer.sends != 0 {
			t.Fatal("substituted directory reached the daemon or consumed the claim")
		}
		if out, err := send(file.Request); !errors.Is(err, public.ErrOutcomeUnknown) || out.Patch != nil || store.claims != 1 || peer.sends != 1 || !peer.matched {
			t.Fatalf("ambiguous response: %v, claims %d, sends %d", err, store.claims, peer.sends)
		}
		if _, err := send(file.Request); err == nil || peer.sends != 1 || len(c.filePending) != 0 {
			t.Fatal("repeated dispatch reached the daemon or leaked a waiter")
		}
	}
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, peer)
	if err := rpc.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); err != nil {
		t.Fatal(err)
	}
}

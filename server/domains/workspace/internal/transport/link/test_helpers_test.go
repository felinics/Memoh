package link

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type linkPeer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	connect.ServerStream
	serve     func(linkv1connect.LinkServiceConnectServerStream)
	commands  chan *linkv1.Command
	responses chan *linkv1.ConnectResponse
}

func (p *linkPeer) Receive(any) error { return io.EOF }

func (p *linkPeer) Connect(_ context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	if p.serve != nil {
		p.serve(stream)
	}
	return nil
}

func (p *linkPeer) Send(msg any) error {
	res, ok := msg.(*linkv1.ConnectResponse)
	if !ok {
		return nil
	}
	res = proto.CloneOf(res)
	if cmd := res.GetCommand(); cmd != nil && p.commands != nil {
		p.commands <- cmd
		return nil
	}
	if p.responses != nil {
		p.responses <- res
	}
	return nil
}

func withLinkPeer(t *testing.T, fn func(*testing.T, *serverConn, *linkPeer)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		peer := &linkPeer{commands: make(chan *linkv1.Command, 8), responses: make(chan *linkv1.ConnectResponse, 8)}
		peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
			svc := NewService(nil, nil, nil, Timing{})
			svc.TerminalsEnabled = true
			c := newServerConn(stream, svc, uuid.NewV7(), domain.NewCredentialID())
			defer c.silence.Stop()
			defer c.Close(connections.CloseUnspecified)
			c.caps = connections.Capabilities{SupportsExec: true, SupportsPTY: true, SupportsFiles: true, SupportsCLI: true}
			c.authorize = func(context.Context, *operation, bool) error { return nil }
			svc.registry.Track(c.entry)
			defer svc.registry.Remove(c.entry)
			svc.registry.Assign(c.entry, public.NewWorkspaceID(), connection.Assignment{StartSequence: 7, Epoch: 2})
			if !svc.registry.Adopt(c.entry) {
				t.Fatal("could not adopt test connection")
			}
			fn(t, c, peer)
		}
		rpc := connect.NewServer()
		linkv1connect.RegisterLinkServiceHandler(rpc, peer)
		if err := rpc.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); err != nil {
			t.Fatal(err)
		}
	})
}

func withCommandPeer(t *testing.T, fn func(*testing.T, *serverConn, <-chan *linkv1.Command)) {
	t.Helper()
	withLinkPeer(t, func(t *testing.T, c *serverConn, p *linkPeer) {
		t.Helper()
		fn(t, c, p.commands)
	})
}

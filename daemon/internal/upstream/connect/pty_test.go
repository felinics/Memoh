//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
)

const (
	ptyBoot        = 7
	ptyID          = "exec_01h455vb4pex5vsknk084sn02s"
	ptyWorkspaceID = "wks_pty"
)

type ptyPeer struct {
	ready          chan *ptyLink
	done           <-chan struct{}
	identity       *linkv1.Identity
	version        linkv1.ProtocolVersion
	offered        []string
	capabilities   []string
	welcome        *linkv1.Welcome
	minimumRelease uint64
	refusal        *linkv1.ConnectResponse
	identifyCalls  atomic.Int32
	connectCalls   atomic.Int32
}

type ptyLink struct {
	stream   linkv1connect.LinkServiceConnectServerStream
	incoming chan *linkv1.ConnectRequest
	done     <-chan struct{}
}

func newPTYPeer(ctx context.Context, version linkv1.ProtocolVersion) *ptyPeer {
	identity := func() *linkv1.Identity {
		return &linkv1.Identity{InstallationId: "server", TenantId: "tenant", WorkspaceId: ptyWorkspaceID}
	}
	return &ptyPeer{
		ready:        make(chan *ptyLink),
		done:         ctx.Done(),
		version:      version,
		identity:     identity(),
		offered:      []string{"pty", "exec_v1", "acp_v1", "files_v3", "cli_v3"},
		capabilities: []string{"pty", "exec_v1"},
		welcome:      &linkv1.Welcome{StartSequence: ptyBoot, Epoch: 1, Identity: identity(), ProtocolVersion: version, Capabilities: []string{"pty", "exec_v1"}},
	}
}

func (p *ptyPeer) GetIdentity(_ context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	p.identifyCalls.Add(1)
	if req.GetMinProtocolVersion() != uint32(peerVersion) || req.GetProtocolVersion() != peerVersion || !slices.Equal(req.GetCapabilities(), p.offered) {
		return nil, errors.New("unexpected identity request range or capabilities")
	}
	if req.GetClientRelease() != clientversion.Number() {
		return nil, errors.New("unexpected client release in identity request")
	}
	return &linkv1.GetIdentityResponse{Identity: p.identity, ProtocolVersion: p.version, Capabilities: p.capabilities, MinimumRelease: p.minimumRelease}, nil
}

func (p *ptyPeer) Connect(ctx context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	p.connectCalls.Add(1)
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	handshake := first.GetHandshake()
	if handshake.GetWorkspaceId() != ptyWorkspaceID || !slices.Equal(handshake.GetCapabilities(), p.offered) ||
		handshake.GetMinProtocolVersion() != uint32(peerVersion) || handshake.GetProtocolVersion() != peerVersion {
		return errors.New("unexpected handshake range or capabilities")
	}
	if handshake.GetClientRelease() != clientversion.Number() {
		return errors.New("unexpected client release in handshake")
	}
	if p.refusal != nil {
		return stream.Send(p.refusal)
	}
	if err = stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Welcome{Welcome: p.welcome}}); err != nil {
		return err
	}
	second, err := stream.Receive()
	if err != nil {
		return err
	}
	if second.GetHello().GetStartSequence() != ptyBoot {
		return errors.New("missing Hello")
	}
	link := &ptyLink{stream: stream, incoming: make(chan *linkv1.ConnectRequest), done: p.done}
	select {
	case p.ready <- link:
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return nil
	}
	defer close(link.incoming)
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		select {
		case link.incoming <- msg:
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return nil
		}
	}
}

func (p *ptyPeer) start(t *testing.T) *upstreamconnect.Dialer {
	t.Helper()
	rpc := connectrpc.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, p)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dialer := upstreamconnect.NewDialer(connectrpc.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithWebSocket())), ptyWorkspaceID)
	dialer.SetHeartbeat(50*time.Millisecond, 5*time.Second)
	return dialer
}

func startPTYPeer(ctx context.Context, t *testing.T, version linkv1.ProtocolVersion) (*ptyPeer, *upstreamconnect.Dialer) {
	t.Helper()
	p := newPTYPeer(ctx, version)
	return p, p.start(t)
}

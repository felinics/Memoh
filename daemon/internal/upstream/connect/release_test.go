//go:build linux || darwin

package connect_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	upstreamconnect "github.com/felinics/memoh/v2/daemon/internal/upstream/connect"
)

func (p *ptyPeer) inProcessDialer() *upstreamconnect.Dialer {
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, p)
	return upstreamconnect.NewDialer(connect.NewClient(connectinprocess.New(rpc)), ptyWorkspaceID)
}

func upgradeFrame(minimum uint64) *linkv1.ConnectResponse {
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_UpgradeRequired{
		UpgradeRequired: &linkv1.UpgradeRequired{MinimumRelease: minimum},
	}}
}

func closeFrame(reason linkv1.CloseReason) *linkv1.ConnectResponse {
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Close{Close: &linkv1.Close{Reason: reason}}}
}

func requireUpgrade(t *testing.T, err error) {
	t.Helper()
	required, ok := errors.AsType[*clientversion.RequiredError](err)
	if !ok || required.Minimum != clientversion.Number()+1 || errors.Is(err, upstream.ErrRevoked) || errors.Is(err, upstream.ErrSuperseded) {
		t.Fatalf("got %v, want only a higher minimum release (%d)", err, clientversion.Number()+1)
	}
}

func TestIdentityChecksSelectionBeforeUpgrade(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		version   linkv1.ProtocolVersion
		workspace string
	}{
		{"verified", peerVersion, ptyWorkspaceID},
		{"old protocol", 6, ptyWorkspaceID},
		{"wrong workspace", peerVersion, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newPTYPeer(t.Context(), tc.version)
			peer.identity.WorkspaceId = tc.workspace
			peer.minimumRelease = clientversion.Number() + 1
			id, err := peer.inProcessDialer().Identify(t.Context())
			if id != (upstream.Identity{}) {
				t.Fatal("rejected lookup returned an identity")
			}
			if tc.version == peerVersion && tc.workspace == ptyWorkspaceID {
				requireUpgrade(t, err)
			} else if !errors.Is(err, upstream.ErrIncompatible) {
				t.Fatalf("Identify = %v, want an incompatible selection", err)
			}
		})
	}
}

func TestHandshakeRequiresExplicitNewerRelease(t *testing.T) {
	t.Parallel()
	malformed := upgradeFrame(clientversion.Number() + 1)
	malformed.GetUpgradeRequired().ProtoReflect().SetUnknown([]byte{2 << 3, 1})
	for _, tc := range []struct {
		name  string
		frame *linkv1.ConnectResponse
		want  error
	}{
		{"upgrade", upgradeFrame(clientversion.Number() + 1), nil},
		{"already installed", upgradeFrame(clientversion.Number()), upstream.ErrIncompatible},
		{"unset", upgradeFrame(0), upstream.ErrIncompatible},
		{"unknown option", malformed, upstream.ErrIncompatible},
		{"revoked", closeFrame(linkv1.CloseReason_CLOSE_REASON_REVOKED), upstream.ErrRevoked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newPTYPeer(t.Context(), peerVersion)
			peer.minimumRelease, peer.refusal = clientversion.Number(), tc.frame
			dialer := peer.inProcessDialer()
			if _, err := dialer.Identify(t.Context()); err != nil {
				t.Fatal(err)
			}
			conn, err := dialer.Dial(t.Context(), "instance")
			if conn != nil {
				_ = conn.Close()
				t.Fatal("connected without a Welcome")
			}
			if tc.want == nil {
				requireUpgrade(t, err)
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("Dial = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestHeartbeatUpgradeStopsBufferedDispatch(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	peer := newPTYPeer(ctx, peerVersion)
	dialer := peer.inProcessDialer()
	dialer.SetHeartbeat(10*time.Millisecond, 5*time.Second)
	conn, err := dialer.Dial(ctx, "instance")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq()}); err != nil {
		t.Fatal(err)
	}
	var link *ptyLink
	select {
	case link = <-peer.ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case req := <-link.incoming:
		if hb := req.GetHeartbeat(); hb == nil || hb.GetClientRelease() != clientversion.Number() {
			t.Fatalf("expected heartbeat for release %d", clientversion.Number())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cmd := readOutputCommand(ptyID, 1)
	cmd.Id, cmd.StartSequence = "read", ptyBoot
	read := &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: cmd}}
	malformed := upgradeFrame(clientversion.Number() + 1)
	malformed.ProtoReflect().SetUnknown([]byte{13 << 3, 1})
	for _, msg := range []*linkv1.ConnectResponse{upgradeFrame(0), upgradeFrame(clientversion.Number()), malformed, read} {
		if err = link.stream.Send(msg); err != nil {
			t.Fatal(err)
		}
	}
	if got, recvErr := conn.Recv(ctx); recvErr != nil || got.ID != cmd.GetId() || got.Kind != upstream.CommandReadOutput {
		t.Fatalf("invalid or stale requirement interrupted the link: %v", recvErr)
	}
	cmd.Id = "queued"
	if err = link.stream.Send(read); err != nil {
		t.Fatal(err)
	}
	if err = link.stream.Send(upgradeFrame(clientversion.Number() + 1)); err != nil {
		t.Fatal(err)
	}
	<-conn.Context().Done()
	requireUpgrade(t, context.Cause(conn.Context()))
	got, err := conn.Recv(conn.Context())
	requireUpgrade(t, err)
	if got.ID != "" {
		t.Fatal("buffered command escaped the closed link")
	}
}

func TestLinkCloseDoesNotRequestUpgrade(t *testing.T) {
	t.Parallel()
	for reason, want := range map[linkv1.CloseReason]error{
		linkv1.CloseReason_CLOSE_REASON_REVOKED:         upstream.ErrRevoked,
		linkv1.CloseReason_CLOSE_REASON_SUPERSEDED:      upstream.ErrSuperseded,
		linkv1.CloseReason_CLOSE_REASON_SERVER_SHUTDOWN: upstream.ErrClosed,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			conn, peerLink := openCLILink(t)
			if err := peerLink.stream.Send(closeFrame(reason)); err != nil {
				t.Fatal(err)
			}
			_, err := conn.Recv(t.Context())
			for _, got := range []error{err, context.Cause(conn.Context())} {
				if _, upgrade := errors.AsType[*clientversion.RequiredError](got); upgrade || !errors.Is(got, want) {
					t.Fatalf("link ended with %v, want %v", got, want)
				}
			}
		})
	}
}

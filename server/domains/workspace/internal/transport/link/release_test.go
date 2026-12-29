package link

import (
	"errors"
	"math"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

type releasePeer struct {
	linkPeer
	frames []*linkv1.ConnectResponse
}

func (p *releasePeer) Send(msg any) error {
	frame, ok := msg.(*linkv1.ConnectResponse)
	if !ok {
		return errors.New("expected a Link response")
	}
	p.frames = append(p.frames, frame)
	return nil
}

func (p *releasePeer) run(t *testing.T) {
	t.Helper()
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, p)
	if err := rpc.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, p); err != nil {
		t.Fatal(err)
	}
}

func TestClientReleaseRequiresVerifiedIdentityAndProtocol(t *testing.T) {
	t.Parallel()
	s := NewService(connection.New(shared.New(shared.Deps{}), nil), nil, nil, Timing{})
	s.SetMinimumClientRelease(10)
	for _, tc := range []struct {
		kind    authctx.CredentialKind
		version linkv1.ProtocolVersion
		code    string
	}{
		{authctx.CredentialTenantAPIKey, protocolVersion, authctx.CodeForbidden},
		{authctx.CredentialMachine, protocolVersion - 1, public.CodeProtocolUnsupported},
		{authctx.CredentialMachine, protocolVersion, public.CodeFeatureBlocked},
	} {
		ctx := authctxtest.WithMachine(t.Context(), uuid.NewV7(), uuid.NewV7(), tc.kind, public.PermConnect)
		got, err := s.GetIdentity(ctx, &linkv1.GetIdentityRequest{MinProtocolVersion: uint32(tc.version), ProtocolVersion: tc.version})
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != tc.code || got != nil {
			t.Fatalf("expected %s without an upgrade, got %v, %v", tc.code, got, err)
		}
	}
}

func TestOutdatedHandshakeEndsWithoutAssignment(t *testing.T) {
	t.Parallel()
	base := shared.New(shared.Deps{Flags: flags.NewStore(nil, []flags.ReleaseRule{{
		Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}})})
	s := NewService(connection.New(base, nil), nil, nil, Timing{})
	credential := domain.NewCredentialID()
	if s.requiredRelease(credential, 0) != 0 {
		t.Fatal("default policy requires an upgrade")
	}
	s.SetMinimumClientRelease(math.MaxUint64)
	if s.requiredRelease(domain.CredentialID{}, 0) != 0 || s.requiredRelease(credential, math.MaxUint64) != 0 {
		t.Fatal("empty credential or current client asked to upgrade")
	}
	p := &releasePeer{}
	p.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		c := newServerConn(stream, s, uuid.NewV7(), credential)
		defer c.silence.Stop()
		s.registry.Track(c.entry)
		defer s.registry.Remove(c.entry)
		minimum := s.requiredRelease(credential, math.MaxUint64-1)
		err := c.rejectOutdated(t.Context(), public.NewWorkspaceID(), "new", minimum)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeStoreFailed || c.Closed() || s.registry.IsAssigned(c.entry) {
			t.Fatalf("expected a verified instance before upgrade, got %v", err)
		}
		if err := c.requireUpgrade(minimum, nil); err != nil {
			t.Fatal(err)
		}
		if !c.Closed() || s.registry.IsAssigned(c.entry) {
			t.Fatal("outdated connection remained open or received a boot")
		}
		c.Close(connections.CloseUnspecified)
		c.finish(t.Context(), true)
	}
	p.run(t)
	if len(p.frames) != 1 || p.frames[0].GetUpgradeRequired().GetMinimumRelease() != math.MaxUint64 {
		t.Fatalf("expected only the release floor, got %v", p.frames)
	}
}

func checkUpgradeClose(t *testing.T, want linkv1.CloseReason, shutdown func(*serverConn) linkv1.CloseReason) {
	t.Helper()
	p := &releasePeer{}
	p.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		s := NewService(nil, nil, nil, Timing{})
		c := newServerConn(stream, s, uuid.NewV7(), domain.NewCredentialID())
		defer c.silence.Stop()
		if got := shutdown(c); got != want {
			t.Errorf("expected %v, got %v", want, got)
		}
	}
	p.run(t)
	if len(p.frames) != 1 || p.frames[0].GetClose().GetReason() != want || p.frames[0].GetUpgradeRequired() != nil {
		t.Fatalf("expected only %v, got %v", want, p.frames)
	}
}

func TestReplacementAndRevocationTakePrecedenceOverUpgrade(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		cause  connections.CloseReason
		reason linkv1.CloseReason
	}{
		{public.ErrSuperseded(), connections.CloseSuperseded, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED},
		{public.ErrCredentialRevoked(), connections.CloseRevoked, linkv1.CloseReason_CLOSE_REASON_REVOKED},
	} {
		t.Run(tc.reason.String(), func(t *testing.T) {
			checkUpgradeClose(t, tc.reason, func(c *serverConn) linkv1.CloseReason {
				if err := c.requireUpgrade(10, tc.err); !errors.Is(err, tc.err) || c.Closed() || c.upgradeMinimum != 0 {
					t.Fatalf("upgrade masked handshake rejection %v: %v", tc.err, err)
				}
				if err := c.requireUpgrade(10, nil); err != nil || !c.Closed() {
					t.Fatalf("upgrade did not initiate shutdown: %v", err)
				}
				c.Close(tc.cause)
				return c.finish(t.Context(), c.Closed())
			})
		})
	}
}

func TestQueuedUpgradeYieldsToRegistryClose(t *testing.T) {
	t.Parallel()
	for _, want := range []linkv1.CloseReason{linkv1.CloseReason_CLOSE_REASON_REVOKED, linkv1.CloseReason_CLOSE_REASON_SUPERSEDED} {
		t.Run(want.String(), func(t *testing.T) {
			checkUpgradeClose(t, want, func(c *serverConn) linkv1.CloseReason {
				reg := c.service.registry
				reg.Track(c.entry)
				defer reg.Remove(c.entry)
				reg.Assign(c.entry, public.NewWorkspaceID(), connection.Assignment{StartSequence: 1, Epoch: 1})
				if !reg.Adopt(c.entry) {
					t.Fatal("could not establish route")
				}
				if err := c.requireUpgrade(10, nil); err != nil {
					t.Fatal(err)
				}

				// Hold the writer until the registry has closed this connection.
				c.sendMu.Lock()
				finished := make(chan linkv1.CloseReason, 1)
				go func() { finished <- c.finish(t.Context(), c.Closed()) }()
				if want == linkv1.CloseReason_CLOSE_REASON_REVOKED {
					reg.CloseCredential(c.entry.CredentialID)
				} else {
					next := newServerConn(c.stream, c.service, c.entry.TenantID, c.entry.CredentialID)
					defer next.silence.Stop()
					reg.Track(next.entry)
					defer reg.Remove(next.entry)
					reg.Assign(next.entry, c.entry.WorkspaceID, connection.Assignment{StartSequence: 2, Epoch: 2})
				}
				c.sendMu.Unlock()
				return <-finished
			})
		})
	}
}

func TestHeartbeatPinsReleaseAndRechecksAssignment(t *testing.T) {
	t.Parallel()
	withLinkPeer(t, func(t *testing.T, c *serverConn, peer *linkPeer) {
		t.Helper()
		c.clientRelease = 8
		c.service.connections = connection.New(shared.New(shared.Deps{}), nil)
		peer.responses = make(chan *linkv1.ConnectResponse, 1)
		msg := &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{ClientRelease: math.MaxUint64}}}
		for _, minimum := range []uint64{7, 8, 0} {
			c.service.SetMinimumClientRelease(minimum)
			if err := c.receive(t.Context(), msg); err != nil || len(peer.responses) != 1 || (<-peer.responses).GetHeartbeat() == nil {
				t.Fatalf("minimum %d: expected a heartbeat, got %v", minimum, err)
			}
		}
		// No backing store: even a previously accepted route cannot prove
		// that its credential and epoch are still current.
		c.service.SetMinimumClientRelease(9)
		err := c.receive(t.Context(), msg)
		if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != public.CodeStoreFailed || len(peer.responses) != 0 || c.Closed() {
			t.Fatalf("heartbeat changed the installed release or skipped verification: %v", err)
		}
		c.Close(connections.CloseRevoked)
		if err := c.requireUpgrade(9, nil); err != nil {
			t.Fatal(err)
		}
		if c.terminalResponse(c.finalReason(t.Context())).GetClose().GetReason() != linkv1.CloseReason_CLOSE_REASON_REVOKED {
			t.Fatal("upgrade replaced revocation")
		}
	})
}

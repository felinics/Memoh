package linkhub

import (
	"context"
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type stubPeer struct {
	once sync.Once
	done chan struct{}
}

// Each candidate is a connection with an assignment from the database.
// Registration may be delayed until after another connection has left.
type routeCandidate struct {
	start, epoch uint64
	holder       uuid.UUID
}

type routeFixture struct {
	publish func(routeCandidate) bool
	remove  func(routeCandidate)
	revoke  func()
	current func() routeCandidate
}

func newStubPeer() *stubPeer { return &stubPeer{done: make(chan struct{})} }

func (p *stubPeer) Capabilities() Capabilities { return Capabilities{} }

func (p *stubPeer) Close(CloseReason) { p.once.Do(func() { close(p.done) }) }

func (p *stubPeer) Closed() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *stubPeer) Spawn(context.Context, process.SpawnRequest) error { return nil }

func (p *stubPeer) Kill(context.Context, domain.TerminalID, uint64) error { return nil }

func (p *stubPeer) WriteStdin(context.Context, process.WriteRequest) (domain.WriteOutcome, error) {
	return "", nil
}

func (p *stubPeer) ReadOutput(context.Context, process.ReadOutputRequest) (domain.OutputChunk, error) {
	return domain.OutputChunk{}, nil
}

func (p *stubPeer) FileCall(context.Context, shared.Machine, files.Request) (files.Result, error) {
	return files.Result{}, nil
}

func (p *stubPeer) UpdateViewer(context.Context, domain.Terminal, process.UpdateViewerInput) error {
	return nil
}

func (p *stubPeer) ReadViewer(context.Context, domain.Terminal, uint64) (domain.ViewerFrame, error) {
	return domain.ViewerFrame{}, nil
}

func (p *stubPeer) CheckOutputSource(context.Context, domain.Terminal) error { return nil }

func TestLocalRouteOwnership(t *testing.T) {
	t.Parallel()
	checkRouteOwnership(t, func(_ *testing.T, candidates []routeCandidate) routeFixture {
		reg := NewRegistry()
		workspace, cred := public.NewWorkspaceID(), domain.NewCredentialID()
		entries := map[routeCandidate]*Entry{}
		ids := map[*Entry]routeCandidate{}
		for _, candidate := range candidates {
			e := &Entry{Peer: newStubPeer(), CredentialID: cred}
			reg.Track(e)
			reg.Assign(e, workspace, connection.Assignment{StartSequence: candidate.start, Epoch: candidate.epoch})
			entries[candidate], ids[e] = e, candidate
		}
		return routeFixture{
			publish: func(id routeCandidate) bool { return reg.Adopt(entries[id]) },
			remove:  func(id routeCandidate) { e := entries[id]; e.Peer.Close(CloseUnspecified); reg.Remove(e) },
			revoke:  func() { reg.CloseCredential(cred) },
			current: func() routeCandidate { e, _ := reg.Current(workspace); return ids[e] },
		}
	})
}

func checkRouteOwnership(t *testing.T, makeFixture func(*testing.T, []routeCandidate) routeFixture) {
	t.Helper()
	const large = 1 << 53
	old := routeCandidate{large, large + 3, uuid.NewV7()}
	live := routeCandidate{large + 1, large, uuid.NewV7()}
	next := routeCandidate{large + 1, large + 1, live.holder}
	t.Run("delayed Hello cannot retake an empty route", func(t *testing.T) {
		f := makeFixture(t, []routeCandidate{old, live})
		if !f.publish(live) || f.publish(old) || f.current() != live {
			t.Fatal("higher epoch from earlier start supplanted current run")
		}
		f.remove(live)
		if f.publish(old) || f.publish(live) || f.current() != (routeCandidate{}) {
			t.Fatal("delayed registration resurrected a route")
		}
	})
	t.Run("closing a replaced connection keeps its successor", func(t *testing.T) {
		f := makeFixture(t, []routeCandidate{live, next})
		if !f.publish(live) || !f.publish(next) {
			t.Fatal("failed to replace route")
		}
		f.remove(live)
		if f.current() != next || f.publish(live) {
			t.Fatal("previous connection changed the route")
		}
	})
	t.Run("closing an unregistered reconnect preserves the active route", func(t *testing.T) {
		f := makeFixture(t, []routeCandidate{live, next})
		if !f.publish(live) {
			t.Fatal("initial registration failed")
		}
		f.remove(next)
		if f.current() != live {
			t.Fatal("unregistered connection displaced the active route")
		}
	})
	t.Run("revocation races with a reconnect", func(t *testing.T) {
		f := makeFixture(t, []routeCandidate{live, next})
		if !f.publish(live) {
			t.Fatal("initial registration failed")
		}
		var wg sync.WaitGroup
		wg.Go(func() { f.publish(next) })
		wg.Go(func() { f.remove(live) })
		wg.Go(f.revoke)
		wg.Wait()
		if f.current() != (routeCandidate{}) || f.publish(next) {
			t.Fatal("revoked credential still has a route")
		}
	})
}

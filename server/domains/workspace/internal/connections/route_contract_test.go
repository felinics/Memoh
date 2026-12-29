package connections

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type stubPeer struct {
	Peer
	closed atomic.Bool
}

func (p *stubPeer) Close(CloseReason) { p.closed.Store(true) }
func (p *stubPeer) Closed() bool      { return p.closed.Load() }

func TestLocalRouteOwnership(t *testing.T) {
	t.Parallel()
	const large = 1 << 53
	previous := connection.Assignment{StartSequence: large, Epoch: large + 3}
	active := connection.Assignment{StartSequence: large + 1, Epoch: large}
	reconnect := connection.Assignment{StartSequence: large + 1, Epoch: large + 1}
	workspace, cred := public.NewWorkspaceID(), domain.NewCredentialID()
	assignedPair := func(first, second connection.Assignment) (*Registry, *Entry, *Entry) {
		reg := NewRegistry()
		assign := func(a connection.Assignment) *Entry {
			e := &Entry{Peer: &stubPeer{}, CredentialID: cred}
			reg.Track(e)
			reg.Assign(e, workspace, a)
			return e
		}
		return reg, assign(first), assign(second)
	}
	remove := func(reg *Registry, e *Entry) {
		e.Peer.Close(CloseUnspecified)
		reg.Remove(e)
	}
	t.Run("delayed Hello cannot retake an empty route", func(t *testing.T) {
		reg, old, live := assignedPair(previous, active)
		if !reg.Adopt(live) || reg.Adopt(old) {
			t.Fatal("higher epoch from earlier start supplanted current run")
		}
		if got, ok := reg.Current(workspace); !ok || got != live {
			t.Fatal("delayed registration displaced the active route")
		}
		remove(reg, live)
		if reg.Adopt(old) || reg.Adopt(live) {
			t.Fatal("delayed registration resurrected a route")
		}
		if got, ok := reg.Current(workspace); ok || got != nil {
			t.Fatal("a closed route remained current")
		}
	})
	t.Run("closing a replaced connection keeps its successor", func(t *testing.T) {
		reg, live, next := assignedPair(active, reconnect)
		if !reg.Adopt(live) || !reg.Adopt(next) {
			t.Fatal("failed to replace route")
		}
		remove(reg, live)
		if got, ok := reg.Current(workspace); !ok || got != next || reg.Adopt(live) {
			t.Fatal("previous connection changed the route")
		}
	})
	t.Run("closing an unregistered reconnect preserves the active route", func(t *testing.T) {
		reg, live, next := assignedPair(active, reconnect)
		if !reg.Adopt(live) {
			t.Fatal("initial registration failed")
		}
		remove(reg, next)
		if got, ok := reg.Current(workspace); !ok || got != live {
			t.Fatal("unregistered connection displaced the active route")
		}
	})
	t.Run("revocation races with a reconnect", func(t *testing.T) {
		reg, live, next := assignedPair(active, reconnect)
		if !reg.Adopt(live) {
			t.Fatal("initial registration failed")
		}
		var wg sync.WaitGroup
		wg.Go(func() { reg.Adopt(next) })
		wg.Go(func() { remove(reg, live) })
		wg.Go(func() { reg.CloseCredential(cred) })
		wg.Wait()
		if got, ok := reg.Current(workspace); ok || got != nil || reg.Adopt(next) {
			t.Fatal("revoked credential still has a route")
		}
	})
}

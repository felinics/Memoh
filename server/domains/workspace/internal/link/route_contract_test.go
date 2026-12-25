package link

import (
	"sync"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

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

func TestLocalRouteOwnership(t *testing.T) {
	t.Parallel()
	checkRouteOwnership(t, func(_ *testing.T, candidates []routeCandidate) routeFixture {
		reg := NewRegistry()
		workspace, cred := public.NewWorkspaceID(), domain.NewCredentialID()
		conns := map[routeCandidate]*serverConn{}
		ids := map[*serverConn]routeCandidate{}
		for _, candidate := range candidates {
			c := &serverConn{credentialID: cred, done: make(chan struct{})}
			reg.track(c)
			reg.assign(c, workspace, connection.Assignment{StartSequence: candidate.start, Epoch: candidate.epoch})
			conns[candidate], ids[c] = c, candidate
		}
		return routeFixture{
			publish: func(id routeCandidate) bool { return reg.adopt(conns[id]) },
			remove:  func(id routeCandidate) { c := conns[id]; c.close(0); reg.remove(c) },
			revoke:  func() { reg.CloseCredential(cred) },
			current: func() routeCandidate { c, _ := reg.current(workspace); return ids[c] },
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

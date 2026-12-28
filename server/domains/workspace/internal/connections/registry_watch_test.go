package connections_test

import (
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type dummyWatchPeer struct{ connections.Peer }

func (dummyWatchPeer) Closed() bool                  { return false }
func (dummyWatchPeer) Close(connections.CloseReason) {}

func TestRegistryChangedWakesOnAdopt(t *testing.T) {
	t.Parallel()
	reg := connections.NewRegistry()
	wsID := public.NewWorkspaceID()
	cred := domain.NewCredentialID()
	entry := &connections.Entry{
		Peer: dummyWatchPeer{}, TenantID: uuid.NewV7(), CredentialID: cred, WorkspaceID: wsID,
	}
	ch := reg.Changed(wsID)
	reg.Track(entry)
	reg.Assign(entry, wsID, connection.Assignment{StartSequence: 1, Epoch: 1})
	if !reg.Adopt(entry) {
		t.Fatal("Adopt returned false")
	}
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("Changed channel was not closed on Adopt")
	}
	if _, ok := reg.Current(wsID); !ok {
		t.Fatal("adopted route missing")
	}
}

package wiring

import (
	"crypto/sha256"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestRedisToolIndexPutBatchRestoresAndMatchesLookupKey(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	idx := NewRedisToolIndex(client)
	store := terminals.New(client)
	adapter := NewTerminalStoreAdapter(store, true)
	ctx := t.Context()

	tenant, workspaceID, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	activeID := domain.NewExecutionID()
	stoppedID := domain.NewExecutionID()
	activeHash := sha256.Sum256([]byte("batch-active"))
	stoppedHash := sha256.Sum256([]byte("batch-stopped"))

	registerAndClaim := func(id domain.ExecutionID, hash [sha256.Size]byte) {
		t.Helper()
		if _, err := store.Register(ctx, terminals.RegisterRequest{
			Execution: domain.Execution{
				ID: id, TenantID: tenant, WorkspaceID: workspaceID,
				Initiator: uuid.NewV7(), InitiatorType: "customer",
				CredentialID: cred, BootSequence: 1,
				ToolOrigin: domain.ToolOrigin{ProofHash: hash},
			},
			ConnectionEpoch: 1,
			AccessRevision:  1,
			ExpiresAt:       time.Now().UTC().Add(30 * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Claim(ctx, terminals.ClaimRequest{
			TenantID: tenant, WorkspaceID: workspaceID, ExecutionID: id,
			CredentialID: cred, BootSequence: 1, ConnectionEpoch: 1, AccessRevision: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	registerAndClaim(activeID, activeHash)
	registerAndClaim(stoppedID, stoppedHash)
	if _, err := store.Stop(ctx, terminals.StopRequest{TenantID: tenant, WorkspaceID: workspaceID, ExecutionID: stoppedID, StopID: "stop-1"}); err != nil {
		t.Fatal(err)
	}

	_, _, tools, err := adapter.RenewWithTools(ctx, tenant, workspaceID, cred, 1, 2, []domain.ExecutionID{activeID, stoppedID})
	if err != nil {
		t.Fatalf("RenewWithTools: %v", err)
	}
	if len(tools) != 1 || tools[0].ExecutionID != activeID || tools[0].ProofHash != activeHash {
		t.Fatalf("tools = %+v, want single active entry", tools)
	}
	writes := make([]process.ToolIndexWrite, len(tools))
	for i, tool := range tools {
		writes[i] = process.ToolIndexWrite{
			ProofHash: tool.ProofHash,
			Entry:     process.ToolIndexEntry{TenantID: tenant, WorkspaceID: workspaceID, ExecutionID: tool.ExecutionID},
		}
	}
	if err = idx.PutBatch(ctx, writes, time.Minute); err != nil {
		t.Fatalf("PutBatch: %v", err)
	}
	got, found, err := idx.Lookup(ctx, activeHash)
	want := process.ToolIndexEntry{TenantID: tenant, WorkspaceID: workspaceID, ExecutionID: activeID}
	if err != nil || !found || got != want {
		t.Fatalf("Lookup(active) = (%+v, %t, %v), want (%+v, true, nil)", got, found, err, want)
	}
	if _, found, err = idx.Lookup(ctx, stoppedHash); err != nil || found {
		t.Fatalf("Lookup(stopped) = (found=%t, err=%v), want (false, nil)", found, err)
	}
	if err = idx.PutBatch(ctx, nil, time.Minute); err != nil {
		t.Fatalf("empty PutBatch: %v", err)
	}
}

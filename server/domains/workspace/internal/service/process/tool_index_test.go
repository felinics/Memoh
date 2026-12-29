package process

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type memoryToolIndex struct {
	mu         sync.Mutex
	entries    map[[sha256.Size]byte]ToolIndexEntry
	puts       int
	putBatches int
	deletes    int
}

type renewTerminals struct {
	TerminalStore
	mu      sync.Mutex
	records map[domain.ExecutionID]TerminalRecord
	gets    int
}

func newMemoryToolIndex() *memoryToolIndex {
	return &memoryToolIndex{entries: make(map[[sha256.Size]byte]ToolIndexEntry)}
}

func (m *memoryToolIndex) Put(_ context.Context, hash [sha256.Size]byte, entry ToolIndexEntry, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.puts++
	m.entries[hash] = entry
	return nil
}

func (m *memoryToolIndex) PutBatch(_ context.Context, items []ToolIndexWrite, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.putBatches++
	for _, item := range items {
		m.entries[item.ProofHash] = item.Entry
	}
	return nil
}

func (m *memoryToolIndex) Lookup(_ context.Context, hash [sha256.Size]byte) (ToolIndexEntry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[hash]
	return entry, ok, nil
}

func (m *memoryToolIndex) Delete(_ context.Context, hash [sha256.Size]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletes++
	delete(m.entries, hash)
	return nil
}

func (r *renewTerminals) Enabled() bool { return true }

func (r *renewTerminals) Renew(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, cred domain.CredentialID, boot, epoch uint64, liveIDs []domain.ExecutionID) ([]domain.ExecutionID, []domain.ExecutionID, error) {
	renewed, missed, _, err := r.RenewWithTools(ctx, tenant, ws, cred, boot, epoch, liveIDs)
	return renewed, missed, err
}

func (r *renewTerminals) RenewWithTools(_ context.Context, tenant uuid.UUID, ws public.WorkspaceID, _ domain.CredentialID, _, _ uint64, liveIDs []domain.ExecutionID) ([]domain.ExecutionID, []domain.ExecutionID, []RenewedTool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var zero [sha256.Size]byte
	var renewed, missed []domain.ExecutionID
	var tools []RenewedTool
	for _, id := range liveIDs {
		rec, ok := r.records[id]
		if !ok || rec.TenantID != tenant || rec.WorkspaceID != ws || !rec.IsActive() {
			missed = append(missed, id)
			continue
		}
		renewed = append(renewed, id)
		if !rec.ToolRevoked && rec.ToolOrigin.ProofHash != zero {
			tools = append(tools, RenewedTool{ExecutionID: id, ProofHash: rec.ToolOrigin.ProofHash})
		}
	}
	return renewed, missed, tools, nil
}

func (r *renewTerminals) Get(_ context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (TerminalRecord, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gets++
	rec, ok := r.records[id]
	if !ok || rec.TenantID != tenant || rec.WorkspaceID != ws {
		return TerminalRecord{}, false, nil
	}
	return rec, true, nil
}

func TestRenewExecutionsRebuildsMissingToolIndexInBatchWithoutGet(t *testing.T) {
	t.Parallel()
	tenant, ws, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
	activeID := domain.NewExecutionID()
	revokedID := domain.NewExecutionID()
	finishedID := domain.NewExecutionID()
	activeHash := sha256.Sum256([]byte("active-proof"))
	revokedHash := sha256.Sum256([]byte("revoked-proof"))
	finishedHash := sha256.Sum256([]byte("finished-proof"))
	now := time.Now().UTC()

	store := &renewTerminals{
		records: map[domain.ExecutionID]TerminalRecord{
			activeID: {
				State: TerminalRunning,
				Execution: domain.Execution{
					ID: activeID, TenantID: tenant, WorkspaceID: ws, CredentialID: cred, BootSequence: 3,
					ToolOrigin: domain.ToolOrigin{ProofHash: activeHash},
				},
			},
			revokedID: {
				State: TerminalRunning,
				Execution: domain.Execution{
					ToolRevoked: true,
					ID:          revokedID, TenantID: tenant, WorkspaceID: ws, CredentialID: cred, BootSequence: 3,
					ToolOrigin: domain.ToolOrigin{ProofHash: revokedHash},
				},
			},
			finishedID: {
				State: TerminalFinished,
				Execution: domain.Execution{
					ID: finishedID, TenantID: tenant, WorkspaceID: ws, CredentialID: cred, BootSequence: 3,
					Result:     &domain.ExecutionResult{Result: domain.ResultExit, FinishedAt: now},
					ToolOrigin: domain.ToolOrigin{ProofHash: finishedHash},
				},
			},
		},
	}
	idx := newMemoryToolIndex()
	svc := New(Dependencies{Base: shared.New(shared.Deps{}), Terminals: store, ToolIndex: idx})

	// Missing index for activeID simulates initial Put failure or TTL expiry.
	if err := svc.RenewExecutions(t.Context(), tenant, ws, cred, 3, 2, []domain.ExecutionID{activeID, revokedID, finishedID}); err != nil {
		t.Fatalf("RenewExecutions: %v", err)
	}
	entry, found, err := idx.Lookup(t.Context(), activeHash)
	want := ToolIndexEntry{TenantID: tenant, WorkspaceID: ws, ExecutionID: activeID}
	if err != nil || !found || entry != want {
		t.Fatalf("active tool index = (%+v, %t, %v), want (%+v, true, nil)", entry, found, err, want)
	}
	if _, found, _ = idx.Lookup(t.Context(), revokedHash); found {
		t.Fatal("revoked execution restored its tool index")
	}
	if _, found, _ = idx.Lookup(t.Context(), finishedHash); found {
		t.Fatal("finished execution recreated its tool index")
	}
	if store.gets != 0 || idx.puts != 0 || idx.putBatches != 1 || idx.deletes != 0 {
		t.Fatalf("gets=%d puts=%d putBatches=%d deletes=%d, want 0/0/1/0", store.gets, idx.puts, idx.putBatches, idx.deletes)
	}

	// Once Stop revokes the active execution, later renewals must never restore its index.
	delete(idx.entries, activeHash)
	rec := store.records[activeID]
	rec.ToolRevoked = true
	store.records[activeID] = rec
	if err = svc.RenewExecutions(t.Context(), tenant, ws, cred, 3, 2, []domain.ExecutionID{activeID}); err != nil {
		t.Fatalf("RenewExecutions after stop: %v", err)
	}
	if _, found, _ = idx.Lookup(t.Context(), activeHash); found || store.gets != 0 || idx.putBatches != 1 {
		t.Fatalf("stopped execution restored tool index: found=%t gets=%d putBatches=%d", found, store.gets, idx.putBatches)
	}
}

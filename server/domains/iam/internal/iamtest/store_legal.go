package iamtest

import (
	"context"
	"slices"
	"sync"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var _ ports.LegalAcceptanceRepository = (*LegalAcceptanceRepo)(nil)

// LegalAcceptanceRepo is a thread-safe append-only in-memory LegalAcceptanceRepository for unit tests.
type LegalAcceptanceRepo struct {
	mu    sync.Mutex
	items []public.LegalAcceptance
}

// NewLegalAcceptanceRepo constructs an empty LegalAcceptanceRepo.
func NewLegalAcceptanceRepo() *LegalAcceptanceRepo {
	return &LegalAcceptanceRepo{}
}

// InsertLegalAcceptance records one legal acceptance, enforcing uniqueness on (user_id, document_type, document_version).
func (r *LegalAcceptanceRepo) InsertLegalAcceptance(_ context.Context, _ db.GlobalExec, acceptance public.LegalAcceptance) (public.LegalAcceptance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.items {
		if existing.UserID == acceptance.UserID &&
			existing.DocumentType == acceptance.DocumentType &&
			existing.DocumentVersion == acceptance.DocumentVersion {
			return public.LegalAcceptance{}, apperr.New(apperr.KindConflict, public.CodeStoreFailed, "duplicate legal acceptance")
		}
	}
	r.items = append(r.items, acceptance)
	return acceptance, nil
}

// ListUserLegalAcceptances returns recorded acceptances for userID ordered newest-first.
func (r *LegalAcceptanceRepo) ListUserLegalAcceptances(_ context.Context, _ db.GlobalReader, userID public.UserID, limit int32) ([]public.LegalAcceptance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]public.LegalAcceptance, 0)
	for _, item := range r.items {
		if item.UserID == userID {
			out = append(out, item)
		}
	}
	slices.SortFunc(out, func(a, b public.LegalAcceptance) int {
		if a.AcceptedAt.After(b.AcceptedAt) {
			return -1
		}
		if b.AcceptedAt.After(a.AcceptedAt) {
			return 1
		}
		return 0
	})
	if limit > 0 && len(out) > int(limit) {
		out = out[:limit]
	}
	return out, nil
}

// All returns a defensive snapshot of all recorded acceptances for test assertions.
func (r *LegalAcceptanceRepo) All() []public.LegalAcceptance {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.items)
}

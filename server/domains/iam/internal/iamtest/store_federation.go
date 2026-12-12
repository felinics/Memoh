package iamtest

import (
	"context"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

var _ ports.OAuthRepository = (*OAuthRepo)(nil)

// OAuthRepo is a thread-safe in-memory OAuthRepository.
type OAuthRepo struct {
	mu           sync.Mutex
	links        []ports.OAuthIdentity
	createdCount int
}

// NewOAuthRepo constructs an initialized OAuthRepo.
func NewOAuthRepo() *OAuthRepo {
	return &OAuthRepo{}
}

func (r *OAuthRepo) Links() []ports.OAuthIdentity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ports.OAuthIdentity(nil), r.links...)
}

func (r *OAuthRepo) CreatedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createdCount
}

func (r *OAuthRepo) LockOAuthSubject(context.Context, db.WriteTx, string, string) error { return nil }

func (r *OAuthRepo) FindOAuthIdentity(_ context.Context, _ db.GlobalReader, provider, subject string) (ports.OAuthIdentity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.links {
		if l.Provider == provider && l.Subject == subject {
			return l, nil
		}
	}
	return ports.OAuthIdentity{}, apperr.New(apperr.KindNotFound, public.CodeOAuthIdentityNotFound, errMsgNotFound)
}

func (r *OAuthRepo) CreateOAuthIdentity(_ context.Context, _ db.GlobalExec, identity ports.OAuthIdentity) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.links = append(r.links, identity)
	r.createdCount++
	return nil
}

func (r *OAuthRepo) ListOAuthIdentities(_ context.Context, _ db.GlobalTx, userID public.UserID) ([]public.OAuthIdentity, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []public.OAuthIdentity
	for _, l := range r.links {
		if l.UserID == userID {
			out = append(out, l.OAuthIdentity)
		}
	}
	return out, nil
}

func (r *OAuthRepo) HasOAuthIdentity(_ context.Context, _ db.GlobalTx, userID public.UserID) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.links {
		if l.UserID == userID {
			return true, nil
		}
	}
	return false, nil
}

func (r *OAuthRepo) RecordOAuthUse(_ context.Context, _ db.GlobalExec, id uuid.UUID, userID public.UserID, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.links {
		if r.links[i].ID == id && r.links[i].UserID == userID {
			r.links[i].LastUsedAt = &now
		}
	}
	return nil
}

func (r *OAuthRepo) DeleteOAuthIdentities(_ context.Context, _ db.GlobalTx, userID public.UserID, provider string) ([]uuid.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var kept []ports.OAuthIdentity
	var deleted []uuid.UUID
	for _, l := range r.links {
		if l.UserID == userID && l.Provider == provider {
			deleted = append(deleted, l.ID)
		} else {
			kept = append(kept, l)
		}
	}
	r.links = kept
	return deleted, nil
}

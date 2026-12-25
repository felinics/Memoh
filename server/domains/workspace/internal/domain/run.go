package domain

import (
	"sync"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Run is shared by all directory views and file clients of one open workspace.
// Never hold the lock across I/O. A request still checks its own exact epoch.
type Run struct {
	mu         sync.Mutex
	revision   int64
	pinned     bool
	sequence   uint64
	credential CredentialID
}

func (r *Run) Bind(sequence uint64, credential CredentialID) error {
	if sequence == 0 || credential.IsZero() {
		return public.ErrWorkspaceOffline
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sequence != 0 && (r.sequence != sequence || r.credential != credential) {
		return public.ErrWorkspaceRestarted
	}
	r.sequence, r.credential = sequence, credential
	return nil
}

// BindRegistration pins access even when no machine has connected yet.
func (r *Run) BindRegistration(revision int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.pinned {
		r.revision, r.pinned = revision, true
	}
	if r.revision != revision {
		return public.ErrWorkspaceRestarted
	}
	return nil
}

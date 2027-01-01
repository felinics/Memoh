// Package credential implements Tenant API keys, Personal Access Tokens, and inbound credential resolution.
package credential

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const (
	credentialTouchWindow   = time.Minute
	credentialTouchLimit    = 4096
	defaultCredListPageSize = pagination.DefaultPageSize
	maxCredListPageSize     = pagination.MaxPageSize
)

var (
	_ public.CredentialResolver       = (*Service)(nil)
	_ public.NativeLinkTicketResolver = (*Service)(nil)
)

type credentialTouches struct {
	mu        sync.Mutex
	until     map[[sha256.Size]byte]time.Time
	nextSweep time.Time
}

// Deps bundles the dependencies required by the credential service.
type Deps struct {
	RevokeUnconfirmed func(context.Context, public.UserID, public.SessionID) error
	Tx                db.TenantTransactor
	GlobalTx          db.GlobalTransactor
	GlobalRead        db.GlobalReader
	GlobalExec        db.GlobalExec
	Store             *store.Store
	NegCache          shared.NegativeCache
	Sessions          *shared.SessionHelper
	Security          *shared.SecurityRecorder
	Policy            *shared.Policy
	Metrics           *metrics.Recorder
	CursorSealer      *pagination.Sealer
	Logger            *slog.Logger
	Clock             shared.Clock
	Settings          shared.CustomerSettings
}

// Service orchestrates Tenant API keys, Personal Access Tokens, and inbound credential/access resolution.
type Service struct {
	revokeUnconfirmed func(context.Context, public.UserID, public.SessionID) error
	tx                db.TenantTransactor
	globalTx          db.GlobalTransactor
	globalRead        db.GlobalReader
	globalExec        db.GlobalExec
	store             *store.Store
	negCache          shared.NegativeCache
	sessions          *shared.SessionHelper
	security          *shared.SecurityRecorder
	policy            *shared.Policy
	metrics           *metrics.Recorder
	cursorSealer      *pagination.Sealer
	logger            *slog.Logger
	clock             shared.Clock
	settings          shared.CustomerSettings
	lastUsed          credentialTouches
}

func (t *credentialTouches) isDue(digest [sha256.Size]byte, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Before(t.until[digest]) {
		return false
	}
	if _, tracked := t.until[digest]; !tracked && len(t.until) >= credentialTouchLimit && now.Before(t.nextSweep) {
		return false
	}
	return true
}

func (t *credentialTouches) allow(digest [sha256.Size]byte, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Before(t.until[digest]) {
		return false
	}
	t.sweepLocked(now)
	if _, tracked := t.until[digest]; !tracked && len(t.until) >= credentialTouchLimit {
		return false
	}
	if t.until == nil {
		t.until = make(map[[sha256.Size]byte]time.Time)
	}
	t.until[digest] = now.Add(credentialTouchWindow)
	return true
}

func (t *credentialTouches) mark(digest [sha256.Size]byte, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked(now)
	if _, tracked := t.until[digest]; !tracked && len(t.until) >= credentialTouchLimit {
		return
	}
	if t.until == nil {
		t.until = make(map[[sha256.Size]byte]time.Time)
	}
	t.until[digest] = now.Add(credentialTouchWindow)
}

func (t *credentialTouches) sweepLocked(now time.Time) {
	if now.Before(t.nextSweep) {
		return
	}
	for key, until := range t.until {
		if !now.Before(until) {
			delete(t.until, key)
		}
	}
	t.nextSweep = now.Add(credentialTouchWindow)
}

func (t *credentialTouches) forget(digest []byte) {
	if len(digest) != sha256.Size {
		return
	}
	t.mu.Lock()
	delete(t.until, [sha256.Size]byte(digest))
	t.mu.Unlock()
}

// New constructs a credential Service.
func New(d Deps) *Service {
	return &Service{
		revokeUnconfirmed: d.RevokeUnconfirmed,
		tx:                d.Tx,
		globalTx:          d.GlobalTx,
		globalRead:        d.GlobalRead,
		globalExec:        d.GlobalExec,
		store:             d.Store,
		negCache:          d.NegCache,
		sessions:          d.Sessions,
		security:          d.Security,
		policy:            d.Policy,
		metrics:           d.Metrics,
		cursorSealer:      d.CursorSealer,
		logger:            d.Logger,
		clock:             d.Clock,
		settings:          d.Settings,
	}
}

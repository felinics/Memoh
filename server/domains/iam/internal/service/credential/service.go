// Package credential implements Tenant API keys, Personal Access Tokens, and inbound credential resolution.
package credential

import (
	"crypto/sha256"
	"log/slog"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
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

type credentialTouches struct {
	mu        sync.Mutex
	until     map[[sha256.Size]byte]time.Time
	nextSweep time.Time
}

// Deps bundles the narrow dependencies required by the credential service.
type Deps struct {
	Tx            db.TenantTransactor
	GlobalTx      db.GlobalTransactor
	GlobalRead    db.GlobalReader
	GlobalExec    db.GlobalExec
	Tenants       ports.TenantCoreRepository
	TenantMembers ports.TenantMemberRepository
	SessionRepo   ports.SessionRepository
	TenantAPIKeys ports.TenantAPIKeyRepository
	PATs          ports.PATRepository
	NegCache      public.NegativeCache
	Sessions      *shared.SessionHelper
	Security      *shared.SecurityRecorder
	Policy        *shared.Policy
	Metrics       *metrics.Recorder
	CursorSealer  *pagination.Sealer
	Logger        *slog.Logger
	Clock         shared.Clock
	Settings      shared.CustomerSettings
}

// Service orchestrates Tenant API keys, Personal Access Tokens, and inbound credential/access resolution.
type Service struct {
	tx            db.TenantTransactor
	globalTx      db.GlobalTransactor
	globalRead    db.GlobalReader
	globalExec    db.GlobalExec
	tenants       ports.TenantCoreRepository
	tenantMembers ports.TenantMemberRepository
	sessionRepo   ports.SessionRepository
	tenantAPIKeys ports.TenantAPIKeyRepository
	pats          ports.PATRepository
	negCache      public.NegativeCache
	sessions      *shared.SessionHelper
	security      *shared.SecurityRecorder
	policy        *shared.Policy
	metrics       *metrics.Recorder
	cursorSealer  *pagination.Sealer
	logger        *slog.Logger
	clock         shared.Clock
	settings      shared.CustomerSettings
	lastUsed      credentialTouches
}

func (t *credentialTouches) allow(digest [sha256.Size]byte, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Before(t.until[digest]) {
		return false
	}
	if !now.Before(t.nextSweep) {
		for key, until := range t.until {
			if !now.Before(until) {
				delete(t.until, key)
			}
		}
		t.nextSweep = now.Add(credentialTouchWindow)
	}
	if _, tracked := t.until[digest]; !tracked && len(t.until) >= credentialTouchLimit {
		return false
	}
	if t.until == nil {
		t.until = make(map[[sha256.Size]byte]time.Time)
	}
	t.until[digest] = now.Add(credentialTouchWindow)
	return true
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
		tx:            d.Tx,
		globalTx:      d.GlobalTx,
		globalRead:    d.GlobalRead,
		globalExec:    d.GlobalExec,
		tenants:       d.Tenants,
		tenantMembers: d.TenantMembers,
		sessionRepo:   d.SessionRepo,
		tenantAPIKeys: d.TenantAPIKeys,
		pats:          d.PATs,
		negCache:      d.NegCache,
		sessions:      d.Sessions,
		security:      d.Security,
		policy:        d.Policy,
		metrics:       d.Metrics,
		cursorSealer:  d.CursorSealer,
		logger:        d.Logger,
		clock:         d.Clock,
		settings:      d.Settings,
	}
}

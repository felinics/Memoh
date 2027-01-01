package shared

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// NativeRevocationCoordinator centralizes single-session and multi-session revocation across
// NativeSessionService, AccountService, identity lifecycle flows, and HostAdminAdapter so every
// native-session revocation atomically deletes tickets, invokes registered SPI revocation hooks
// in deterministic lock order, and executes post-commit notifications strictly after commit.
type NativeRevocationCoordinator struct {
	store    *store.Store
	hooks    []iamspi.NativeSessionRevocationHook
	negCache NegativeCache
	logger   *slog.Logger
}

// NewNativeRevocationCoordinator constructs a NativeRevocationCoordinator.
func NewNativeRevocationCoordinator(
	st *store.Store,
	hooks []iamspi.NativeSessionRevocationHook,
	negCache NegativeCache,
	logger *slog.Logger,
) *NativeRevocationCoordinator {
	filtered := make([]iamspi.NativeSessionRevocationHook, 0, len(hooks))
	for _, h := range hooks {
		if h != nil {
			filtered = append(filtered, h)
		}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &NativeRevocationCoordinator{
		store:    st,
		hooks:    filtered,
		negCache: negCache,
		logger:   logger,
	}
}

// RevokeSingleSessionTx revokes exactly one session owned by userID inside tx (caller must hold the
// user row lock first to preserve iam_users -> iam_sessions lock order). When the revoked session is
// a native session, it deletes its short-lived tickets and runs all NativeSessionRevocationHooks.
func (c *NativeRevocationCoordinator) RevokeSingleSessionTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	sessionID uuid.UUID,
	at time.Time,
) (store.RevokedSessionInfo, bool, []iamspi.PostCommitFunc, error) {
	if c == nil || c.store == nil {
		return store.RevokedSessionInfo{}, false, nil, NotConfigured("session store")
	}
	ts := at.UTC()
	revoked, found, err := c.store.RevokeSingleSessionDetailed(ctx, tx, userID, sessionID, ts)
	if err != nil || !found {
		return store.RevokedSessionInfo{}, found, nil, err
	}
	if revoked.SessionSource != domain.SessionSourceNative {
		return revoked, true, nil, nil
	}
	if _, delErr := c.store.DeleteNativeTicketsBySession(ctx, tx, userID, revoked.ID); delErr != nil {
		return store.RevokedSessionInfo{}, false, nil, delErr
	}
	targets := []iamspi.NativeSessionRevocationTarget{toRevocationTarget(revoked, ts)}
	if err := c.consumePendingTx(ctx, tx, targets); err != nil {
		return store.RevokedSessionInfo{}, false, nil, err
	}
	postCommits, hookErr := c.RunNativeRevocationHooksTx(ctx, tx, targets)
	if hookErr != nil {
		return store.RevokedSessionInfo{}, false, nil, hookErr
	}
	return revoked, true, postCommits, nil
}

// RevokeOtherSessionsTx revokes all active sessions owned by userID except keepID under role_app_tenant,
// incrementing context_generation for native sessions, deleting their tickets, canceling approved native
// login ceremonies when keepID is uuid.Nil(), and invoking NativeSessionRevocationHooks in deterministic order.
func (c *NativeRevocationCoordinator) RevokeOtherSessionsTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	keepID uuid.UUID,
	at time.Time,
) ([]store.RevokedSessionInfo, []iamspi.PostCommitFunc, error) {
	if c == nil || c.store == nil {
		return nil, nil, NotConfigured("session store")
	}
	ts := at.UTC()
	revoked, err := c.store.RevokeOtherSessionsDetailed(ctx, tx, userID, keepID, ts)
	if err != nil {
		return nil, nil, err
	}
	if keepID == uuid.Nil() {
		if _, cancelErr := c.store.CancelApprovedNativeAuthorizationsByApprover(ctx, tx, userID, ts); cancelErr != nil {
			return nil, nil, cancelErr
		}
	}
	targets := collectSortedNativeTargets(revoked, ts)
	if err := c.consumePendingTx(ctx, tx, targets); err != nil {
		return nil, nil, err
	}
	for _, target := range targets {
		if _, delErr := c.store.DeleteNativeTicketsBySession(ctx, tx, userID, target.SessionID.UUID()); delErr != nil {
			return nil, nil, delErr
		}
	}
	postCommits, hookErr := c.RunNativeRevocationHooksTx(ctx, tx, targets)
	if hookErr != nil {
		return nil, nil, hookErr
	}
	return revoked, postCommits, nil
}

// RevokeAllUserSessionsAdminTx revokes all active sessions for userID inside an administrative global
// transaction (updating only revoked_at so it succeeds under role_admin_rw as well as role_app_tenant),
// cancels approved native login ceremonies, deletes user native tickets, runs NativeSessionRevocationHooks,
// and records post-commit callbacks onto any PostCommitCollector attached to ctx.
func (c *NativeRevocationCoordinator) RevokeAllUserSessionsAdminTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	at time.Time,
) (int, error) {
	if c == nil || c.store == nil {
		return 0, NotConfigured("session store")
	}
	ts := at.UTC()
	revoked, err := c.store.RevokeAllUserSessionsAdmin(ctx, tx, userID, ts)
	if err != nil {
		return 0, err
	}
	if _, cancelErr := c.store.CancelApprovedNativeAuthorizationsByApprover(ctx, tx, userID, ts); cancelErr != nil {
		return 0, cancelErr
	}
	targets := collectSortedNativeTargets(revoked, ts)
	if len(targets) > 0 {
		if _, delErr := c.store.DeleteNativeTicketsByUser(ctx, tx, userID); delErr != nil {
			return 0, delErr
		}
	}
	postCommits, hookErr := c.RunNativeRevocationHooksTx(ctx, tx, targets)
	if hookErr != nil {
		return 0, hookErr
	}
	if len(revoked) > 0 {
		revokedCopy := slices.Clone(revoked)
		iamspi.RecordPostCommit(ctx, func(cbCtx context.Context) error {
			c.EvictRevokedSessions(cbCtx, revokedCopy)
			return nil
		})
	}
	for _, cb := range postCommits {
		iamspi.RecordPostCommit(ctx, cb)
	}
	return len(revoked), nil
}

// RevokeAllNativeSessionsBeforeEraseTx revokes all active native sessions for userID and deletes
// their tickets BEFORE account erasure acquires iam_tenants locks, returning sorted targets so the
// caller can run NativeSessionRevocationHooks strictly after iam_tenants locks to preserve global lock order.
func (c *NativeRevocationCoordinator) RevokeAllNativeSessionsBeforeEraseTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	at time.Time,
) ([]store.RevokedSessionInfo, []iamspi.NativeSessionRevocationTarget, error) {
	if c == nil || c.store == nil {
		return nil, nil, NotConfigured("session store")
	}
	ts := at.UTC()
	revoked, err := c.store.RevokeAllNativeSessionsForUser(ctx, tx, userID, ts)
	if err != nil {
		return nil, nil, err
	}
	if len(revoked) > 0 {
		if _, delErr := c.store.DeleteNativeTicketsByUser(ctx, tx, userID); delErr != nil {
			return nil, nil, delErr
		}
	}
	targets := collectSortedNativeTargets(revoked, ts)
	if err := c.consumePendingTx(ctx, tx, targets); err != nil {
		return nil, nil, err
	}
	return revoked, targets, nil
}

// FinishRevokedConfirmationTx completes cleanup of an administratively revoked session.
func (c *NativeRevocationCoordinator) FinishRevokedConfirmationTx(ctx context.Context, tx db.GlobalTx, p *store.PendingConfirmation, at time.Time) ([]iamspi.PostCommitFunc, error) {
	targets := []iamspi.NativeSessionRevocationTarget{{UserID: p.UserID, SessionID: p.SessionID, LinkTenantID: p.TenantID, RevokedAt: at}}
	if err := c.consumePendingTx(ctx, tx, targets); err != nil {
		return nil, err
	}
	return c.RunNativeRevocationHooksTx(ctx, tx, targets)
}

// RunNativeRevocationHooksTx invokes all registered NativeSessionRevocationHooks in order for each
// target inside tx and returns the accumulated post-commit callbacks.
func (c *NativeRevocationCoordinator) RunNativeRevocationHooksTx(
	ctx context.Context,
	tx db.GlobalTx,
	targets []iamspi.NativeSessionRevocationTarget,
) ([]iamspi.PostCommitFunc, error) {
	if c == nil || len(c.hooks) == 0 || len(targets) == 0 {
		return nil, nil
	}
	var callbacks []iamspi.PostCommitFunc
	for _, target := range targets {
		for _, hook := range c.hooks {
			cb, err := hook(ctx, tx, target)
			if err != nil {
				return nil, err
			}
			if cb != nil {
				callbacks = append(callbacks, cb)
			}
		}
	}
	return callbacks, nil
}

// RunPostCommit evicts revoked session digests from the local negative cache and executes every
// PostCommitFunc strictly after the enclosing database transaction commits.
func (c *NativeRevocationCoordinator) RunPostCommit(
	ctx context.Context,
	revoked []store.RevokedSessionInfo,
	callbacks []iamspi.PostCommitFunc,
) {
	if c == nil {
		return
	}
	c.EvictRevokedSessions(ctx, revoked)
	c.ExecutePostCommits(ctx, callbacks)
}

// EvictRevokedSessions marks revoked browser session and native root grant digests in the negative cache.
func (c *NativeRevocationCoordinator) EvictRevokedSessions(ctx context.Context, revoked []store.RevokedSessionInfo) {
	if c == nil || c.negCache == nil {
		return
	}
	for _, item := range revoked {
		if len(item.TokenSHA256) == 0 {
			continue
		}
		if item.SessionSource == domain.SessionSourceNative {
			c.negCache.MarkMissing(ctx, NativeRootGrantCacheKey(item.TokenSHA256), CredentialNegativeTTL)
		} else {
			c.negCache.MarkMissing(ctx, CredentialCacheKey(authctx.CredentialSession, item.TokenSHA256), CredentialNegativeTTL)
		}
	}
}

// ExecutePostCommits invokes every callback best-effort strictly after commit, logging errors without aborting peers.
func (c *NativeRevocationCoordinator) ExecutePostCommits(ctx context.Context, callbacks []iamspi.PostCommitFunc) {
	var logger *slog.Logger
	if c != nil {
		logger = c.logger
	}
	ExecutePostCommits(ctx, logger, callbacks)
}

// Consume companions before tenant locks. Administrative transactions lack
// access to this table; the application reaper finishes those revoked parents.
func (c *NativeRevocationCoordinator) consumePendingTx(ctx context.Context, tx db.GlobalTx, targets []iamspi.NativeSessionRevocationTarget) error {
	for i, target := range targets {
		if target.LinkTenantID.IsZero() {
			continue
		}
		p, err := c.store.GetPendingConfirmation(ctx, tx, target.SessionID)
		if err != nil {
			return err
		}
		if p == nil {
			continue
		}
		if p.UserID != target.UserID || p.TenantID != target.LinkTenantID || len(c.hooks) == 0 {
			return NotConfigured("pending native session revocation")
		}
		deleted, err := c.store.DeletePendingConfirmation(ctx, tx, p.PortalCompletion)
		if err != nil {
			return err
		}
		if deleted == nil {
			return NotConfigured("pending native session")
		}
		targets[i].PendingEnrollmentID = deleted.EnrollmentID
	}
	return nil
}

// ExecutePostCommits runs revocation notifications without aborting peers on failure.
func ExecutePostCommits(ctx context.Context, logger *slog.Logger, callbacks []iamspi.PostCommitFunc) {
	for _, cb := range callbacks {
		if cb == nil {
			continue
		}
		if err := cb(ctx); err != nil && logger != nil {
			logger.WarnContext(ctx, "iam post-commit revocation callback failed",
				slog.String("error", err.Error()),
			)
		}
	}
}

func toRevocationTarget(info store.RevokedSessionInfo, revokedAt time.Time) iamspi.NativeSessionRevocationTarget {
	var linkTenant public.TenantID
	if info.LinkTenantID != nil {
		linkTenant = *info.LinkTenantID
	}
	return iamspi.NativeSessionRevocationTarget{
		SessionID:    public.SessionIDFromUUID(info.ID),
		UserID:       info.UserID,
		LinkTenantID: linkTenant,
		RevokedAt:    revokedAt.UTC(),
	}
}

func collectSortedNativeTargets(revoked []store.RevokedSessionInfo, revokedAt time.Time) []iamspi.NativeSessionRevocationTarget {
	var targets []iamspi.NativeSessionRevocationTarget
	for _, info := range revoked {
		if info.SessionSource != domain.SessionSourceNative {
			continue
		}
		targets = append(targets, toRevocationTarget(info, revokedAt))
	}
	slices.SortFunc(targets, func(a, b iamspi.NativeSessionRevocationTarget) int {
		if cmp := strings.Compare(a.LinkTenantID.String(), b.LinkTenantID.String()); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.SessionID.String(), b.SessionID.String())
	})
	return targets
}

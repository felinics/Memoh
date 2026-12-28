package clientops

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	defaultReconnectWait  = 5 * time.Second
	reconnectPollInterval = 100 * time.Millisecond
)

var errReconnectTimedOut = errors.New("clientops: reconnect wait timed out")

type routeWatcher interface {
	WatchRoute(public.WorkspaceID) <-chan struct{}
}

func (h *Handler) reconnectWait() time.Duration {
	if h.ReconnectWait > 0 {
		return h.ReconnectWait
	}
	return defaultReconnectWait
}

func (h *Handler) watchRoute(id public.WorkspaceID) <-chan struct{} {
	if w, ok := h.files.(routeWatcher); ok {
		if ch := w.WatchRoute(id); ch != nil {
			return ch
		}
	}
	if h.processes != nil {
		return h.processes.WatchRoute(id)
	}
	return nil
}

func (h *Handler) probeMachine(ctx context.Context, id public.WorkspaceID, access shared.ForwardAccess) (shared.Machine, error) {
	if h.files != nil {
		return h.files.ClientMachine(ctx, id, access)
	}
	if h.processes != nil {
		return h.processes.ProbeClientMachine(ctx, id, access)
	}
	return shared.Machine{}, public.ErrUnsupported
}

func (h *Handler) authorizeWorkspace(ctx context.Context, workspace public.WorkspaceID, access *shared.ForwardAccess) (domain.Registration, error) {
	var record domain.Registration
	if h.base == nil {
		return record, public.ErrUnsupported
	}
	base := h.base
	if err := base.Enabled(ctx, access.Tenant); err != nil {
		return record, err
	}
	err := base.AccessTx(ctx, access.Tenant, func(c context.Context, tx db.Tx) error {
		var txErr error
		record, txErr = base.ClientWorkspaceAccess(c, tx, workspace, access)
		return txErr
	})
	if err != nil {
		return record, err
	}
	return record, base.Enabled(ctx, access.Tenant)
}

// waitForReplacement waits briefly for an active workspace connection generation
// (strictly distinct from rejected when rejected.Valid()) after an unsent
// offline-before-dispatch failure. Authorization and lease checks run before
// sleeping and on every wake so revocation or handoff aborts immediately.
func (h *Handler) waitForReplacement(
	ctx context.Context,
	workspaceID public.WorkspaceID,
	access shared.ForwardAccess,
	rejected shared.Route,
	requireFiles bool,
	verify func(context.Context) error,
) (bool, error) {
	if h.base == nil {
		return false, nil
	}
	deadline := time.Now().Add(h.reconnectWait())
	for {
		if err := verify(ctx); err != nil {
			return false, err
		}
		probeAccess := shared.ForwardAccess{Tenant: access.Tenant, Principal: access.Principal}
		if _, err := h.authorizeWorkspace(ctx, workspaceID, &probeAccess); err != nil {
			return false, err
		}
		watch := h.watchRoute(workspaceID)
		ready, err := h.checkReplacementReady(ctx, workspaceID, probeAccess, rejected, requireFiles, verify)
		if err != nil || ready {
			return ready, err
		}
		if err = waitReconnectStep(ctx, deadline, watch); err != nil {
			if errors.Is(err, errReconnectTimedOut) {
				return false, nil
			}
			return false, err
		}
	}
}

func (h *Handler) checkReplacementReady(
	ctx context.Context,
	workspaceID public.WorkspaceID,
	probeAccess shared.ForwardAccess,
	rejected shared.Route,
	requireFiles bool,
	verify func(context.Context) error,
) (bool, error) {
	machine, err := h.probeMachine(ctx, workspaceID, probeAccess)
	if err != nil {
		if errors.Is(err, public.ErrWorkspaceOffline) || errors.Is(err, process.ErrNotConnected) {
			return false, nil
		}
		return false, err
	}
	if !matchesReplacement(machine, workspaceID, probeAccess.Tenant, rejected, requireFiles) {
		return false, nil
	}
	if err = verify(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func matchesReplacement(machine shared.Machine, workspaceID public.WorkspaceID, tenant uuid.UUID, rejected shared.Route, requireFiles bool) bool {
	return machine.Workspace == workspaceID &&
		machine.Tenant == tenant &&
		machine.Environment.Availability == public.Online &&
		(!requireFiles || machine.Environment.Files) &&
		(!rejected.Valid() || machine.Route() != rejected)
}

func waitReconnectStep(ctx context.Context, deadline time.Time, watch <-chan struct{}) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return errReconnectTimedOut
	}
	timer := time.NewTimer(min(remaining, reconnectPollInterval))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-watch:
		return nil
	case <-timer.C:
		return nil
	}
}

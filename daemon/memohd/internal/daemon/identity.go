package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// confirmIdentity verifies that the state directory belongs to the configured
// Workspace and the server identity reported for the credential. It binds an
// unbound directory atomically once verified.
func (d *Daemon) confirmIdentity(ctx context.Context) error {
	if d.cfg.WorkspaceID == "" {
		return errors.New("daemon: no Workspace configured")
	}
	if err := d.checkBinding(); err != nil {
		return err
	}
	retry := d.newBackoff()
	for {
		identity, err := d.identify(ctx)
		if err == nil {
			return d.bind(identity)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if upgrade := upgradeError(err); upgrade != nil {
			return upgrade
		}
		if errors.Is(err, upstream.ErrRevoked) || errors.Is(err, upstream.ErrUnauthorized) || errors.Is(err, upstream.ErrIncompatible) {
			return err
		}
		d.log.WarnContext(ctx, "server not reached", slog.Any("error", err))
		if waitErr := retry.wait(ctx); waitErr != nil {
			return waitErr
		}
	}
}

func (d *Daemon) identify(ctx context.Context) (upstream.Identity, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.AnswerTimeout)
	defer cancel()
	return d.cfg.Dialer.Identify(ctx)
}

func (d *Daemon) checkBinding() error {
	bound, isBound := d.cfg.Store.Identity()
	if isBound && bound.WorkspaceID != d.cfg.WorkspaceID {
		return fmt.Errorf("daemon: configured for %s, state directory bound to %s: %w", d.cfg.WorkspaceID, bound.WorkspaceID, store.ErrIdentityMismatch)
	}
	return nil
}

func (d *Daemon) bind(identity upstream.Identity) error {
	if identity.WorkspaceID != d.cfg.WorkspaceID {
		return fmt.Errorf("daemon: the credential belongs to %s, not to the configured %s: %w", identity.WorkspaceID, d.cfg.WorkspaceID, store.ErrIdentityMismatch)
	}
	if err := d.cfg.Store.Bind(store.Identity{
		InstallationID: identity.InstallationID,
		TenantID:       identity.TenantID,
		WorkspaceID:    identity.WorkspaceID,
	}); err != nil {
		return err
	}
	d.identity = identity
	return nil
}

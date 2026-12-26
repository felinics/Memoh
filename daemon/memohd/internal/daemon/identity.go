package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// confirmIdentity makes sure that the state directory belongs to the
// Workspace the credential stands for, and binds a directory without history
// to it. Until it returns nil, the processes and records of the previous run
// may belong to somebody else and must not be touched. It waits while the
// server cannot be reached.
func (d *Daemon) confirmIdentity(ctx context.Context) error {
	if d.cfg.WorkspaceID == "" {
		return errors.New("daemon: no Workspace configured")
	}
	isBound, err := d.checkBinding(ctx)
	if err != nil {
		return err
	}
	retry := d.newBackoff()
	for {
		identity, err := d.identify(ctx)
		if err == nil {
			return d.bind(ctx, identity)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, upstream.ErrRevoked) && isBound {
			// A refusal carries no identity. A different credential could
			// belong to another Workspace despite the configured name.
			matched, checkErr := d.cfg.Store.VerifiedCredential(ctx, d.cfg.CredentialFingerprint)
			if !matched {
				return errors.Join(err, checkErr)
			}
			return errors.Join(err, d.mgr.Recover(ctx))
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

// checkBinding makes the checks that need no server and reports whether the
// state directory is bound. A bound directory that passes is bound to the
// configured Workspace.
func (d *Daemon) checkBinding(ctx context.Context) (bool, error) {
	bound, isBound, err := d.cfg.Store.Identity(ctx)
	if err != nil {
		return false, err
	}
	if isBound {
		if bound.WorkspaceID != d.cfg.WorkspaceID {
			return false, fmt.Errorf("daemon: configured for %s, state directory bound to %s: %w", d.cfg.WorkspaceID, bound.WorkspaceID, store.ErrIdentityMismatch)
		}
		return true, nil
	}
	empty, err := isEmptyDir(d.cfg.OutputDir)
	if err != nil {
		return false, fmt.Errorf("daemon: check output directory: %w", err)
	}
	if !empty {
		return false, fmt.Errorf("daemon: output directory is not empty: %w", store.ErrUnboundHistory)
	}
	return false, nil
}

func (d *Daemon) bind(ctx context.Context, identity upstream.Identity) error {
	if identity.WorkspaceID != d.cfg.WorkspaceID {
		return fmt.Errorf("daemon: the credential belongs to %s, not to the configured %s: %w", identity.WorkspaceID, d.cfg.WorkspaceID, store.ErrIdentityMismatch)
	}
	if err := d.cfg.Store.Bind(ctx, identity, d.cfg.CredentialFingerprint); err != nil {
		return err
	}
	d.identity = identity
	return nil
}

func isEmptyDir(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return len(entries) == 0, err
}

package cliapp

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	pendingPortalCompleteFile = "pending_portal_complete.json"
	portalReadyTimeout        = 60 * time.Second
)

type portalCompletion struct {
	EnrollmentID string `json:"enrollment_id"`
	WorkspaceID  string `json:"workspace_id"`
	CredentialID string `json:"credential_id"`
	ServerURL    string `json:"server_url"`
}

type portalCompleteFunc func(context.Context, string, portalCompletion) error

func (c portalCompletion) valid() bool {
	origin, err := pairingOrigin(c.ServerURL)
	if err != nil || origin != c.ServerURL {
		return false
	}
	for _, s := range []string{c.EnrollmentID, c.WorkspaceID, c.CredentialID, c.ServerURL} {
		if !validMigrationIdentifier(s, true) || strings.TrimSpace(s) != s || strings.Contains(strings.ToLower(s), "mc_penr_") {
			return false
		}
	}
	return true
}

func (c portalCompletion) ready(ws owneripc.WorkspaceStatusResponse) bool {
	return ws.RegistrationState == owneripc.RegistrationStateRegistered &&
		ws.Bound && ws.Ready && ws.LinkState == owneripc.LinkStateReady && ws.ConnectionGeneration > 0 &&
		ws.WorkspaceID == c.WorkspaceID && ws.CredentialID == c.CredentialID &&
		sameNormalizedOrigin(ws.ServerOrigin, c.ServerURL)
}

func writePendingPortalComplete(serviceDir string, c portalCompletion) error {
	raw, err := json.Marshal(c)
	if err != nil || len(raw) > maxRuntimeRecordBytes || !c.valid() {
		return errors.New("invalid pending portal completion")
	}
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return store.WriteAtomicPrivateDurable(root, pendingPortalCompleteFile, raw)
}

func readPendingPortalComplete(root *os.Root) (portalCompletion, bool, error) {
	raw, ok, err := readPrivateRuntimeJSON(root, pendingPortalCompleteFile)
	if err != nil || !ok {
		return portalCompletion{}, false, err
	}
	var c portalCompletion
	if err := json.Unmarshal(raw, &c, json.RejectUnknownMembers(true)); err != nil || !c.valid() {
		return portalCompletion{}, false, errors.New("invalid pending portal completion")
	}
	return c, true, nil
}

func foregroundPortalCompletion(serviceDir string, cfg config) (portalCompletion, bool, error) {
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return portalCompletion{}, false, err
	}
	defer func() { _ = root.Close() }()
	if _, err = root.Lstat(pendingPortalCompleteFile); errors.Is(err, os.ErrNotExist) {
		return portalCompletion{}, false, nil
	}
	host, ok, err := readHostingRecord(root)
	if err != nil || !ok || host.Mode != hostingModeForeground || host.Phase != hostingPhaseReady || host.Workspace != cfg.workspaceID {
		return portalCompletion{}, false, err
	}
	c, pending, err := readPendingPortalComplete(root)
	return c, pending && c.WorkspaceID == cfg.workspaceID && sameNormalizedOrigin(c.ServerURL, cfg.apiServer), err
}

func completePortalEnrollment(ctx context.Context, serviceDir string, c portalCompletion) error {
	return ownerauth.CompleteEnrollment(ctx, serviceDir, c.ServerURL, c.EnrollmentID, c.WorkspaceID, c.CredentialID)
}

func waitPortalComplete(ctx context.Context, serviceDir string, c portalCompletion) error {
	return waitPortalReadyAndComplete(ctx, serviceDir, c, completePortalEnrollment)
}

func waitPortalReadyAndComplete(ctx context.Context, serviceDir string, c portalCompletion, complete portalCompleteFunc) error {
	if !c.valid() {
		return errors.New("invalid portal completion")
	}
	wait, cancel := context.WithTimeout(ctx, portalReadyTimeout)
	defer cancel()
	tick := time.NewTicker(nativeAckPollInterval)
	defer tick.Stop()
	for {
		ws, err := localWorkspaceStatus(wait, serviceDir)
		if err == nil && c.ready(ws) && wait.Err() == nil {
			return complete(wait, serviceDir, c)
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("waiting for workspace heartbeat acknowledgement: %w", wait.Err())
		case <-tick.C:
		}
	}
}

// The link reader only signals the first accepted heartbeat. Join the worker
// before releasing the owner lock, even when the link stops during Complete.
func (l *ownerLinkLoop) runWithPortalCompletion(ctx context.Context, c portalCompletion, complete portalCompleteFunc) error {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	ready := make(chan struct{})
	l.onceFirstOnline = combineOnReadyCallbacks(l.onceFirstOnline, func() { close(ready) })
	done := make(chan error, 1)
	go func() {
		err := l.finishPortalCompletion(run, ready, c, complete)
		if err != nil {
			cancel()
		}
		done <- err
	}()
	runErr := l.runLinks(run)
	cancel()
	completeErr := <-done
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return runErr
	}
	if completeErr != nil {
		// Normal signal shutdown is successful only after enrollment was confirmed.
		if ctx.Err() != nil && errors.Is(completeErr, ctx.Err()) {
			return errors.New("portal enrollment interrupted before confirmation")
		}
		return completeErr
	}
	return runErr
}

func (l *ownerLinkLoop) finishPortalCompletion(ctx context.Context, ready <-chan struct{}, c portalCompletion, complete portalCompleteFunc) error {
	wait, cancel := context.WithTimeout(ctx, portalReadyTimeout)
	defer cancel()
	select {
	case <-wait.Done():
		return errors.New("portal enrollment stopped before workspace heartbeat acknowledgement")
	case <-ready:
	}
	ws, err := l.ownerHost.workspaceStatus(wait)
	if err != nil || !c.ready(ws) || wait.Err() != nil {
		return errors.New("workspace link does not match the pending portal enrollment")
	}
	if err = complete(wait, l.ownerHost.serviceDir, c); err != nil {
		return fmt.Errorf("confirm portal enrollment: %w", err)
	}
	current, err := l.ownerHost.workspaceStatus(ctx)
	if err != nil || !c.ready(current) || ctx.Err() != nil {
		return errors.New("workspace link changed during portal confirmation")
	}
	if err = removeCompletedPortal(l.ownerHost.serviceDir, c); err != nil {
		return err
	}
	l.logger.InfoContext(ctx, "Machine: Online · Personal session: Signed in · Workspace: Bound")
	return nil
}

func removeCompletedPortal(serviceDir string, c portalCompletion) error {
	root, err := openVerifiedPrivateServiceRoot(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	current, ok, err := readPendingPortalComplete(root)
	if err != nil {
		return err
	}
	if !ok || current != c {
		return errors.New("pending portal enrollment changed during confirmation")
	}
	return root.Remove(pendingPortalCompleteFile)
}

package cliapp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/owneripc"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func portalReadyFixture(t *testing.T) (*ownerRuntimeHost, portalCompletion) {
	t.Helper()
	c := portalCompletion{
		EnrollmentID: "enrollment-1",
		WorkspaceID:  wspub.NewWorkspaceID().String(),
		CredentialID: "wcr_test_1",
		ServerURL:    "https://example.test",
	}
	dir := makePrivateTempServiceDir(t)
	seedTestOwnerLinkBinding(t, dir, c.ServerURL, c.WorkspaceID, c.CredentialID)
	host, err := acquireOwnerRuntime(ownerRuntimeConfig{
		serviceDir:    dir,
		defaultServer: c.ServerURL,
		remote:        staticTicketRemote{token: "tok_test_link"},
		localWorkspace: &owneripc.LocalWorkspaceInfo{
			WorkspaceID: c.WorkspaceID, APIBase: c.ServerURL, ConnectorBase: c.ServerURL,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(t.Context()) })
	return host, c
}

func TestPortalReadyRequiresCurrentLinkAndOwner(t *testing.T) {
	host, c := portalReadyFixture(t)
	snap, err := snapshotOwnerServiceState(t.Context(), host.Service())
	if err != nil || snap.teamID != "tnt_1" || snap.contextGeneration != 1 {
		t.Fatalf("unexpected owner team or generation: %q, %d, %v", snap.teamID, snap.contextGeneration, err)
	}
	gen := host.beginLinkAttempt(c.CredentialID)
	host.markLinkConnected(gen)
	host.markLinkDisconnected(gen)
	if host.markLinkReady(gen, c.CredentialID) {
		t.Fatal("accepted a disconnected link")
	}
	next := host.beginLinkAttempt(c.CredentialID)
	host.markLinkConnected(next)
	if host.markLinkReady(gen, c.CredentialID) || host.markLinkReady(next, "other") {
		t.Fatal("accepted a stale generation or a different credential")
	}
	if !host.markLinkReady(next, c.CredentialID) || host.markLinkReady(next, c.CredentialID) {
		t.Fatal("expected exactly one accepted heartbeat")
	}
	ws, err := host.workspaceStatus(t.Context())
	if err != nil || !c.ready(ws) {
		t.Fatalf("expected an acknowledged link: %v", err)
	}
	for name, change := range map[string]func(*owneripc.WorkspaceStatusResponse){
		"server":     func(w *owneripc.WorkspaceStatusResponse) { w.ServerOrigin = "https://other.test" },
		"credential": func(w *owneripc.WorkspaceStatusResponse) { w.CredentialID = "other" },
		"workspace":  func(w *owneripc.WorkspaceStatusResponse) { w.WorkspaceID = "other" },
		"generation": func(w *owneripc.WorkspaceStatusResponse) { w.ConnectionGeneration = 0 },
		"unbound":    func(w *owneripc.WorkspaceStatusResponse) { w.Bound = false },
		"not ready":  func(w *owneripc.WorkspaceStatusResponse) { w.Ready = false },
		"connected":  func(w *owneripc.WorkspaceStatusResponse) { w.LinkState = owneripc.LinkStateConnected },
	} {
		other := ws
		change(&other)
		if c.ready(other) {
			t.Errorf("accepted mismatched status: %s", name)
		}
	}
}

func TestPortalCompleteWaitsForIPCHeartbeat(t *testing.T) {
	host, c := portalReadyFixture(t)
	if err := host.PublishIPC(nil); err != nil {
		t.Fatal(err)
	}
	gen := host.beginLinkAttempt(c.CredentialID)
	host.markLinkConnected(gen)
	calls := 0
	rejected := errors.New("confirmation rejected")
	complete := func(ctx context.Context, dir string, got portalCompletion) error {
		calls++
		if _, ok := ctx.Deadline(); !ok || got != c || dir != host.serviceDir {
			t.Error("unbounded or mismatched completion")
		}
		return rejected
	}
	short, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := waitPortalReadyAndComplete(short, host.serviceDir, c, complete)
	if !errors.Is(err, context.DeadlineExceeded) || calls != 0 {
		t.Fatalf("completed before heartbeat: %d calls, %v", calls, err)
	}
	host.markLinkReady(gen, c.CredentialID)
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	err = waitPortalReadyAndComplete(ctx, host.serviceDir, c, complete)
	if !errors.Is(err, rejected) || calls != 1 {
		t.Fatalf("expected one failed confirmation: %d calls, %v", calls, err)
	}
}

func TestForegroundPortalCompletion(t *testing.T) {
	host, c := portalReadyFixture(t)
	dir := host.serviceDir
	path := filepath.Join(dir, pendingPortalCompleteFile)
	if err := writePendingPortalComplete(dir, c); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil || !privateRuntimeFile(path, info) {
		t.Fatalf("missing or unsafe pending record: %v", err)
	}
	unsafe := c
	unsafe.EnrollmentID = "mc_penr_test"
	if err := writePendingPortalComplete(dir, unsafe); err == nil {
		t.Fatal("saved a portal secret")
	}
	var output bytes.Buffer
	loop := ownerLinkLoop{ownerHost: host, logger: slog.New(slog.NewTextHandler(&output, nil))}
	ready := make(chan struct{})
	close(ready)
	gen := host.beginLinkAttempt(c.CredentialID)
	host.markLinkConnected(gen)
	host.markLinkReady(gen, c.CredentialID)
	rejected := errors.New("confirmation rejected")
	confirm := func(_ context.Context, serviceDir string, got portalCompletion) error {
		if got != c || dir != serviceDir {
			t.Fatal("wrong portal confirmation")
		}
		return rejected
	}
	if err := loop.finishPortalCompletion(t.Context(), ready, c, confirm); !errors.Is(err, rejected) {
		t.Fatalf("lost completion failure: %v", err)
	}
	if _, err := os.Stat(path); err != nil || output.Len() != 0 {
		t.Fatalf("failed confirmation lost pending state or printed success: %v %s", err, output.String())
	}
	if err := loop.finishPortalCompletion(t.Context(), ready, c, func(context.Context, string, portalCompletion) error {
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) ||
		!strings.Contains(output.String(), "Machine: Online · Personal session: Signed in · Workspace: Bound") {
		t.Fatalf("missing confirmed outcome: %v %s", err, output.String())
	}
}

func TestPortalCompletionDoesNotClearSuccessor(t *testing.T) {
	host, c := portalReadyFixture(t)
	next := c
	next.EnrollmentID = "enrollment-2"
	if err := writePendingPortalComplete(host.serviceDir, next); err != nil {
		t.Fatal(err)
	}
	if err := removeCompletedPortal(host.serviceDir, c); err == nil {
		t.Fatal("cleared a different enrollment")
	}
	if err := removeCompletedPortal(host.serviceDir, next); err != nil {
		t.Fatal(err)
	}
}

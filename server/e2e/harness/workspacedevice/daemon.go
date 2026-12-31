//go:build linux || darwin

package workspacedevice

import (
	"context"
	"math"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/daemon/owneripc"
	"github.com/felinics/memoh/v2/server/e2e/harness"
)

// PrivateDir resolves temporary directory aliases before the owner validates
// every ancestor. On macOS /var is a symlink to /private/var.
func PrivateDir(t *testing.T, dir string) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Owner waits for the specific test process, not another owner on the host.
func Owner(t *testing.T, home string, pid int) *owneripc.Client {
	t.Helper()
	home = PrivateDir(t, home)
	config := filepath.Join(home, ".config")
	if runtime.GOOS == "darwin" {
		config = filepath.Join(home, "Library", "Application Support")
	}
	dir := filepath.Join(config, "memohd", "service")
	var client *owneripc.Client
	wait(t, "owner endpoint", func(ctx context.Context) bool {
		rec, err := owneripc.ReadEndpointRecord(dir)
		if err != nil || rec.PID != pid {
			return false
		}
		client, err = owneripc.NewClientForRecord(rec, owneripc.ClientConfig{ServiceDir: dir})
		if err != nil {
			return false
		}
		_, err = client.Status(ctx, owneripc.StatusRequest{})
		return err == nil
	})
	return client
}

func wait(t *testing.T, label string, ready func(context.Context) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !ready(ctx) {
		select {
		case <-ctx.Done():
			t.Fatalf("timeout waiting for %s", label)
		case <-ticker.C:
		}
	}
}

func loginOwner(t *testing.T, client *owneripc.Client, b harness.Browser, tenant, origin string) owneripc.StatusResponse {
	t.Helper()
	ctx := t.Context()
	status, err := client.Status(ctx, owneripc.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if status.Mode != owneripc.ModeActive {
		if status.LinkBound {
			t.Fatal("signed-out daemon has a binding")
		}
		start, e := client.Login(ctx, owneripc.LoginRequest{Action: owneripc.LoginActionBegin, Server: origin, ClientName: "Workspace daemon"})
		if e != nil {
			t.Fatal(e)
		}
		approve(t, b, tenant, start.UserCode)
		login, e := client.Login(ctx, owneripc.LoginRequest{Action: owneripc.LoginActionPoll, TransactionID: start.TransactionID})
		if e != nil || login.Context == nil || login.Context.TeamID != tenant {
			t.Fatalf("owner login: %v", e)
		}
		status, err = client.Status(ctx, owneripc.StatusRequest{})
		if err != nil || status.LinkBound {
			t.Fatal("login must not bind", err)
		}
	}
	if status.Server != origin || status.TeamID != tenant || status.SessionID == "" || status.ContextGeneration == 0 {
		t.Fatal("unexpected owner session or team")
	}
	return status
}

// Connect approves the daemon's own PKCE transaction and commits only the
// binding returned for its API ticket. Readiness includes the first Link ACK.
func Connect(t *testing.T, client *owneripc.Client, b harness.Browser, tenant, id, origin string, previous Binding) Binding {
	t.Helper()
	ctx := t.Context()
	status := loginOwner(t, client, b, tenant, origin)
	lease, err := client.Access(ctx, owneripc.AccessRequest{Audience: owneripc.AudienceAPI, ExpectedRevision: &status.Revision, TeamID: tenant})
	if err != nil || lease.SessionID != status.SessionID || lease.TeamID != tenant {
		t.Fatalf("owner API lease: %v", err)
	}
	generation := status.ContextGeneration
	if generation > math.MaxInt64 {
		t.Fatal("invalid generation")
		return Binding{}
	}
	bound, err := bind(harness.MachineContext(ctx, lease.AccessToken, tenant), b, id, lease.SessionID, int64(generation), previous)
	if err != nil || bound.WorkspaceID != id || bound.CredentialID == "" {
		t.Fatalf("bind daemon: %v", err)
	}
	if !status.LinkBound {
		local, e := client.BindLink(ctx, owneripc.LinkBindingRequest{
			WorkspaceID: id, CredentialID: bound.CredentialID, APIBase: origin, ConnectorBase: origin, ExpectedRevision: lease.Revision, LinkTenantID: tenant,
		})
		if e != nil || !local.Bound || local.CredentialID != bound.CredentialID {
			t.Fatalf("local Link binding: %v", e)
		}
	}
	awaitReady(t, client, bound, tenant, lease.SessionID)
	return bound
}

func awaitReady(t *testing.T, client *owneripc.Client, bound Binding, tenant, session string) {
	t.Helper()
	wait(t, "first Link ACK", func(c context.Context) bool {
		ws, e := client.WorkspaceStatus(c)
		return e == nil && ws.Ready && ws.Bound && ws.ConnectionGeneration > 0 && ws.WorkspaceID == bound.WorkspaceID && ws.SessionID == session && ws.CredentialID == bound.CredentialID && ws.LinkTenantID == tenant
	})
}

// Standby verifies that a disconnected owner is live without a usable route.
func Standby(t *testing.T, client *owneripc.Client) {
	t.Helper()
	wait(t, "unbound standby", func(ctx context.Context) bool {
		ws, err := client.WorkspaceStatus(ctx)
		return err == nil && !ws.Ready && !ws.Bound && ws.LinkState == owneripc.LinkStateStandby
	})
}

package linktest_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type callerConfig struct {
	Mode, AppDSN, RedisPrefix string
	URL, Token, Key           string
	Certificate               []byte
	Tenant, Holder            uuid.UUID
	Workspace                 public.WorkspaceID
	Project                   string
}

type lostResponse struct {
	http.RoundTripper
	dropped atomic.Bool
}

func TestSpawnAcrossProcesses(t *testing.T) {
	if os.Getenv("WORKSPACE_SPAWN_CALLER") == "1" {
		var cfg callerConfig
		if err := json.UnmarshalRead(os.Stdin, &cfg); err != nil {
			t.Fatal(err)
		}
		cfg.call(t)
		return
	}
	for mode, want := range map[string]int32{"delivered": 1, "lost reply": 1, "expired": 0} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			cfg, srv, routes := startSpawnHolder(t, mode)
			var sends atomic.Int32
			p := open(t, srv, srv.Workspace)
			p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
				if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_SPAWN {
					sends.Add(1)
					if !slices.Equal(cmd.GetArgv(), []string{"echo", mode}) {
						t.Error("wrong command on daemon socket")
					}
				}
				return linkv1.ReplyStatus_REPLY_STATUS_OK, true
			}
			p.handshake(t, srv.WorkspaceID, "run")
			welcome := p.next(t).GetWelcome()
			p.hello(t, welcome.GetStartSequence())
			waitForRoute(t, srv, srv.WorkspaceID)
			cfg.runChild(t)
			waitForSharedRoute(t, routes, srv, link.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()})
			if got := sends.Load(); got != want {
				t.Fatalf("daemon observed %d spawns, want %d", got, want)
			}
		})
	}
}

func startSpawnHolder(t *testing.T, mode string) (callerConfig, *linktest.Server, link.RedisRoutes) {
	t.Helper()
	client := redistest.Connect(t).NewClient(t)
	routes := link.RedisRoutes{Client: client}
	srv := linktest.NewWithRevocations(t, client)
	cfg := callerConfig{
		Mode: mode, RedisPrefix: client.Key(""), Key: rand.Text() + rand.Text(), Token: rand.Text(),
		Tenant: srv.TenantID, Workspace: srv.WorkspaceID,
	}
	cfg.AppDSN = srv.StartSharedHolder(t, routes, cfg.Key)
	cfg.Holder = srv.Receiver.Holder
	if mode == "expired" {
		// Advance the holder's clock, keeping the original envelope intact.
		srv.Receiver.Terminals.Now = func() time.Time { return time.Now().Add(time.Minute) }
	}
	rpc := link.SpawnRPC{Routes: routes, Receiver: srv.Receiver}
	edge := rpckittest.NewEdgeServer(t, rpc.RegisterInternal, rpckittest.WithPlane(commonv1.Plane_PLANE_INTERNAL),
		rpckittest.WithTLS(), rpckittest.WithInterceptors(rpckit.NewInternalServerInterceptor(config.NewSecret(cfg.Token))))
	cfg.URL, cfg.Certificate = edge.URL(), edge.Server.Certificate().Raw
	return cfg, srv, routes
}

func (c callerConfig) runChild(t *testing.T) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*waitTimeout)
	defer cancel()
	// #nosec G204 -- Only the current test executable runs as the caller.
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestSpawnAcrossProcesses$")
	cmd.Env = append(os.Environ(), "WORKSPACE_SPAWN_CALLER=1", dbtest.PostgresDSNEnv+"=")
	cmd.Stdin = bytes.NewReader(data)
	if output, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("caller process: %v\n%s", runErr, output)
	}
}

func (c callerConfig) call(t *testing.T) {
	t.Helper()
	cfg := redistest.Connect(t).NewConfig()
	cfg.KeyPrefix = c.RedisPrefix
	client, err := redis.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	keys, err := crypto.NewKeyringFromSecret("test", c.Key, nil)
	if err != nil {
		t.Fatal(err)
	}
	database := dbtest.TestDatabase{App: c.AppDSN}
	app := database.OpenRolePool(t, dbtest.RoleAppTenant, 2)
	flagsStore := flags.NewStore(nil, []flags.ReleaseRule{{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}})
	peer := &observedPeer{SpawnServiceClient: c.client(t)}
	svc := process.New(process.Dependencies{
		Base:    shared.New(shared.Deps{Members: linktest.ActiveTenants{}, TenantTx: app, Store: store.New(), Flags: flagsStore}),
		Keyring: keys, Daemon: link.NewDaemon(link.NewRegistry(), nil),
		Forwarder: link.SpawnForwarder{Routes: link.RedisRoutes{Client: client}, Peers: map[uuid.UUID]forwardingv1connect.SpawnServiceClient{c.Holder: peer}},
	})
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), c.Tenant, public.PermRead, public.PermExecute, public.PermTeam))
	w, err := svc.Open(ctx, c.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	cmd := w.Command("echo", c.Mode)
	if c.Project != "" {
		// Hold the process open until the caller has checked the original claim.
		cmd = w.Command("sh", "-c", `printf x >> starts; while [ ! -f release ]; do sleep 0.02; done; exit 19`)
		cmd.Timeout = 2 * waitTimeout
	}
	p, err := cmd.Spawn(ctx)
	var ref public.ProcessRef
	if c.Mode == "delivered" {
		if err != nil {
			t.Fatal(err)
		}
		ref = p.Ref()
		p.Detach()
	} else {
		uncertain, ok := errors.AsType[*public.StartUncertainError](err)
		if p != nil || !ok || !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("expected an uncertain attempt, got %v", err)
		}
		ref = uncertain.Ref
	}
	attached, err := w.Attach(ctx, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer attached.Detach()
	if peer.calls != 1 || ref == "" || attached.Ref() != ref {
		t.Fatalf("expected one referenced attempt, got %d RPCs", peer.calls)
	}
	var job shared.ForwardedSpawn
	if err = json.Unmarshal(peer.request.GetSealedCommandJson(), &job); err != nil {
		t.Fatal(err)
	}
	// Replay before any final event so only expiry or the committed claim can prevent delivery.
	_, err = peer.SpawnServiceClient.ForwardSpawn(ctx, peer.request)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
	record, err := svc.GetTerminal(ctx, domain.GetTerminalInput{TenantID: c.Tenant, TerminalID: domain.TerminalIDFromUUID(job.TerminalID)})
	if err != nil || record.Ref != ref || record.SpawnMayHaveBeenSent != (c.Mode != "expired") || record.Result != nil {
		t.Fatalf("unexpected attempt after replay: claimed=%v, err=%v", record.SpawnMayHaveBeenSent, err)
	}
	if c.Project != "" && c.Mode != "expired" {
		if err = os.WriteFile(filepath.Join(c.Project, "release"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		reader, ok := w.(public.ProcessResultReader)
		if !ok {
			t.Fatal("caller cannot read stored process results")
		}
		requireEventually(t, "the original exit on the non-holder", func() bool {
			state, readErr := reader.ProcessResult(ctx, ref)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if state == nil {
				return false
			}
			if state.ExitCode != 19 || peer.calls != 1 {
				t.Fatalf("exit=%d, dispatches=%d", state.ExitCode, peer.calls)
			}
			return true
		})
	}
}

func (c callerConfig) client(t *testing.T) forwardingv1connect.SpawnServiceClient {
	t.Helper()
	cert, err := x509.ParseCertificate(c.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	t.Cleanup(transport.CloseIdleConnections)
	hc := &http.Client{Transport: transport}
	if c.Mode == "lost reply" {
		loss := &lostResponse{RoundTripper: transport}
		hc.Transport = loss
		t.Cleanup(func() {
			if !loss.dropped.Load() {
				t.Error("holder never returned a successful response to drop")
			}
		})
	}
	cfg := rpckit.DefaultClientConfig(c.URL)
	cfg.SharedSecret = config.NewSecret(c.Token)
	client := rpckit.NewClientWithInterceptors(hc, c.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(cfg)})
	return forwardingv1connect.NewSpawnServiceClient(client)
}

// Discard the successful response before the RPC client can decode it.
func (l *lostResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := l.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK && l.dropped.CompareAndSwap(false, true) {
		_ = resp.Body.Close()
		return nil, io.ErrUnexpectedEOF
	}
	return resp, err
}

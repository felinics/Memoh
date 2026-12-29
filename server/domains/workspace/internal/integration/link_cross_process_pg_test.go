package integration_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/wiring"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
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
			p := openLinkPeer(t, srv, srv.linkWorkspace)
			p.capabilities = []string{"pty"}
			p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
				if spawn := cmd.GetSpawn(); spawn != nil {
					sends.Add(1)
					if spawn.GetSpec().GetScript() != "echo "+mode {
						t.Error("wrong command on daemon socket")
					}
				}
				return linkDefaultReply(cmd)
			}
			p.handshake(t, srv.WorkspaceID, "run")
			welcome := p.next(t).GetWelcome()
			p.hello(t, welcome.GetStartSequence())
			waitForConnectionRoute(t, srv, srv.WorkspaceID)
			cfg.runChild(t)
			waitForSharedRoute(t, routes, srv, shared.Route{Holder: cfg.Holder, Credential: srv.CredentialID, Start: welcome.GetStartSequence(), Epoch: welcome.GetEpoch()})
			if got := sends.Load(); got != want {
				t.Fatalf("daemon observed %d spawns, want %d", got, want)
			}
		})
	}
}

func (s *linkServer) StartSharedHolder(t *testing.T, routes routing.Table, key string) string {
	t.Helper()
	keys, err := crypto.NewKeyringFromSecret("test", key, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.keyring = keys
	s.StartRoutedHolder(t, routes)
	return s.db.App
}

func startSpawnHolder(t *testing.T, mode string) (callerConfig, *linkServer, routing.Table) {
	t.Helper()
	client := redistest.Connect(t).NewClient(t)
	srv := newLinkServerWithRevocations(t, client, nil)
	routes := srv.redisRoutes(client, 0)
	cfg := callerConfig{
		Mode: mode, RedisPrefix: client.Key(""), Key: rand.Text() + rand.Text(), Token: rand.Text(),
		Tenant: srv.TenantID, Workspace: srv.WorkspaceID,
	}
	cfg.AppDSN = srv.StartSharedHolder(t, routes, cfg.Key)
	cfg.Holder = srv.Receiver.Holder
	if mode == "expired" {
		srv.Receiver.Executions.Now = func() time.Time { return time.Now().Add(time.Minute) }
	}
	rpc := link.HolderRPC{Routes: routes, Receiver: srv.Receiver}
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
	ctx, cancel := context.WithTimeout(t.Context(), 2*linkWaitTimeout)
	defer cancel()
	// #nosec G204 -- Only the current test executable runs as the caller.
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestSpawnAcrossProcesses$")
	cmd.Env = []string{"WORKSPACE_SPAWN_CALLER=1"}
	for _, name := range []string{redistest.RedisAddrEnv, "DEV_REDIS_PORT", "MEMOH_TEST_ALLOW_REMOTE_REDIS", "MEMOH_REQUIRE_INTEGRATION"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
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
	peer := &observedPeer{HolderServiceClient: c.client(t)}
	base := shared.New(shared.Deps{Members: newActiveTenants(), TenantTx: app, Store: store.New(), Flags: flagsStore})
	table := routing.Table{Client: client}
	forwarder := &link.Forwarder{
		Base: base, Keyring: keys, RouteCurrent: table.Current,
		Peers: map[uuid.UUID]forwardingv1connect.HolderServiceClient{c.Holder: peer},
	}
	daemon := remoteDaemon(table, forwarder)
	termStore := terminals.New(client)
	svc := process.New(process.Dependencies{
		Base: base, Daemon: daemon, Terminals: wiring.NewTerminalStoreAdapter(termStore, true),
		ToolIndex: wiring.NewRedisToolIndex(client), Routes: daemon.LookupRoute,
	})
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(uuid.NewV7(), c.Tenant, public.PermUse))
	w, err := svc.Open(ctx, c.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	cmd := w.Command("echo " + c.Mode)
	if c.Project != "" {
		cmd = w.Command(`printf x >> starts; while [ ! -f release ]; do sleep 0.02; done; exit 19`)
		cmd.Timeout = 2 * linkWaitTimeout
	}
	p, err := cmd.Spawn(ctx)
	var id public.ExecutionID
	if c.Mode == "delivered" {
		if err != nil {
			t.Fatal(err)
		}
		id = p.ExecutionID()
		p.Detach()
	} else {
		uncertain, ok := errors.AsType[*public.StartUncertainError](err)
		if p != nil || !ok || !errors.Is(err, public.ErrOutcomeUnknown) {
			t.Fatalf("expected an uncertain attempt, got %v", err)
		}
		id = uncertain.ExecutionID
	}
	attached, err := w.Attach(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer attached.Detach()
	if peer.calls != 1 || id.IsZero() || attached.ExecutionID() != id {
		t.Fatalf("expected one attempt, got %d RPCs", peer.calls)
	}
	executionID, err := domain.ParseExecutionID(peer.request.GetExecutionId())
	if err != nil || executionID != id || peer.request.GetTenantId() != c.Tenant.String() || peer.request.GetSealedCommand().GetCiphertext() == "" {
		t.Fatal("missing sealed attempt or invalid forwarding identity")
	}
	_, err = peer.HolderServiceClient.ForwardSpawn(ctx, peer.request)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeDaemonFailed)
	record, err := svc.GetExecutionRecord(ctx, process.GetExecutionRecordInput{TenantID: c.Tenant, WorkspaceID: c.Workspace, ExecutionID: executionID})
	if err != nil || record.ID != id || record.SpawnMayHaveBeenSent != (c.Mode != "expired") || record.Result != nil {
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
		linkRequireEventually(t, "the original exit on the non-holder", func() bool {
			state, readErr := reader.ProcessResult(ctx, id)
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
		if c.Mode == "delivered" {
			checkRemoteProject(ctx, t, svc, w)
		}
	}
}

func checkRemoteProject(ctx context.Context, t *testing.T, svc *process.Service, w public.Workspace) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, linkWaitTimeout)
	defer cancel()
	f := w.Files()
	reads, ok := f.(public.FileOperations)
	if !ok {
		t.Fatal("missing remote range reads")
	}
	if err := f.CreateExclusive(ctx, "note", []byte("first"), 0o600); err != nil {
		t.Fatal("remote create failed", err)
	}
	first, err := reads.ReadRange(ctx, "note", 0, 3)
	if err != nil || first.Revision == "" || string(first.Data) != "fir" || first.Info.Size != 5 {
		t.Fatal("wrong initial range", err)
	}
	if err = f.WriteFile(ctx, "note", []byte("second"), 0o700); err != nil {
		t.Fatal("remote write failed", err)
	}
	second, err := reads.ReadRange(ctx, "note", 3, 3)
	if err != nil || second.Revision == "" || second.Revision == first.Revision || string(second.Data) != "ond" || second.Info.Size != 6 || second.Info.Mode != 0o600 {
		t.Fatal("remote range did not reflect replacement and preserved permissions", err)
	}
	if err = f.CreateExclusive(ctx, "note", []byte("stale"), 0o600); !errors.Is(err, fs.ErrExist) {
		t.Fatal("lost remote create conflict", err)
	}
	if data, readErr := f.ReadFile(ctx, "note"); readErr != nil || string(data) != "second" {
		t.Fatal("wrong remote contents", readErr)
	}
	info, err := svc.SpawnProcess(ctx, w.ID(), public.CommandSpec{Script: "cat note; read line; printf '%s\\n' \"$line\"; exit 7", Timeout: linkWaitTimeout})
	if err != nil {
		t.Fatal(err)
	}
	p, err := w.Attach(ctx, info.ExecutionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	if err = svc.SendInput(ctx, info.ProcessKey, []byte("-tail\n")); err != nil {
		t.Fatal(err)
	}
	result, err := p.Wait(ctx)
	if err != nil || result.ExitCode != 7 {
		t.Fatal("missing exit", err)
	}
	snapshot, err := svc.GetProcess(ctx, info.ProcessKey)
	if err != nil || snapshot.Outcome == nil || snapshot.Outcome.Kind != spi.Exited || snapshot.Outcome.ExitCode == nil || *snapshot.Outcome.ExitCode != 7 {
		t.Fatal("wrong persisted result", err)
	}
	out, readErr := svc.ReadOutput(ctx, info.ProcessKey, 1, 64)
	if readErr != nil || len(out.Data) == 0 || !out.EOF || p.Offset() != 0 {
		t.Fatal("history changed the live cursor or lost bytes", readErr)
	}
	var stdout []byte
	for chunk, readErr := range p.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		stdout = append(stdout, chunk.Data...)
	}
	if !bytes.Contains(stdout, []byte("second")) {
		t.Fatal("missing live output")
	}
	if err = f.Remove(ctx, "note"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Stat(ctx, "note"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("remote removal not visible", err)
	}
}

func (c callerConfig) client(t *testing.T) forwardingv1connect.HolderServiceClient {
	t.Helper()
	cert, err := x509.ParseCertificate(c.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	t.Cleanup(transport.CloseIdleConnections)
	hc := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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
	return forwardingv1connect.NewHolderServiceClient(client)
}

func (l *lostResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := l.RoundTripper.RoundTrip(req)
	if err == nil && req.URL.Path == forwardingv1connect.HolderServiceForwardSpawnProcedure && resp.StatusCode == http.StatusOK && l.dropped.CompareAndSwap(false, true) {
		_ = resp.Body.Close()
		return nil, io.ErrUnexpectedEOF
	}
	return resp, err
}

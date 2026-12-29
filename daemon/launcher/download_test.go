package main_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/executionid"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const testManifestPath = "/channel/manifest.json"

type releasePublisher struct {
	t                *testing.T
	mu               sync.Mutex
	manifestEnvelope []byte
	binary           []byte
	binaryPath       string
	manifestRequests atomic.Int32
	binaryRequests   atomic.Int32
}

type downloadPeer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	t                  *testing.T
	identity           *linkv1.Identity
	publisher          *releasePublisher
	upgradeOnHeartbeat bool

	identityCalls atomic.Int32
	connectCalls  atomic.Int32
	helloCalls    atomic.Int32
	heartbeatSeen atomic.Bool
	firstRelease  atomic.Uint64
	secondRelease atomic.Uint64
}

func (p *releasePublisher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		p.t.Errorf("unexpected publisher method %q", r.Method)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || !crypto.IsPQCCurve(r.TLS.CurveID) {
		p.t.Errorf("publisher request did not negotiate TLS 1.3 with PQC KEM: %+v", r.TLS)
		http.Error(w, "pqc tls 1.3 required", http.StatusBadRequest)
		return
	}
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if lower == "authorization" || lower == "cookie" || lower == "proxy-authorization" {
			p.t.Errorf("publisher received forbidden header %q", name)
		}
		for _, value := range values {
			if strings.Contains(value, "mc_wk_") {
				p.t.Errorf("publisher received machine credential in header %q", name)
			}
		}
	}
	if strings.Contains(r.URL.String(), "mc_wk_") || r.URL.RawQuery != "" || r.URL.Fragment != "" {
		p.t.Errorf("publisher received unexpected URL %q", r.URL.String())
	}

	p.mu.Lock()
	envelope := p.manifestEnvelope
	binary := p.binary
	binaryPath := p.binaryPath
	p.mu.Unlock()

	switch r.URL.Path {
	case testManifestPath:
		p.manifestRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(envelope)
	case binaryPath:
		p.binaryRequests.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(binary)
	default:
		p.t.Errorf("unexpected publisher path %q", r.URL.Path)
		http.NotFound(w, r)
	}
}

func (p *releasePublisher) reset(envelope, binary []byte, release uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.manifestEnvelope = envelope
	p.binary = binary
	p.binaryPath = fmt.Sprintf("/channel/versions/%d/memoh-core", release)
	if runtime.GOOS == "windows" {
		p.binaryPath += ".exe"
	}
	p.manifestRequests.Store(0)
	p.binaryRequests.Store(0)
}

func (p *downloadPeer) GetIdentity(_ context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	const version = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
	call := p.identityCalls.Add(1)
	if req.GetProtocolVersion() != version || req.GetMinProtocolVersion() != uint32(version) {
		p.t.Error("unexpected protocol version in GetIdentity")
		return nil, connectrpc.NewError(connectrpc.CodeInvalidArgument, "unexpected protocol version")
	}
	switch call {
	case 1:
		if req.GetClientRelease() != 42 {
			p.t.Errorf("first GetIdentity client_release = %d, want 42", req.GetClientRelease())
		}
		if got := p.publisher.manifestRequests.Load(); got != 0 {
			p.t.Errorf("MEMOH_NO_AUTO_UPDATE=1 did not suppress initial refresh: manifest requests = %d", got)
		}
	case 2:
		if req.GetClientRelease() != 43 {
			p.t.Errorf("second GetIdentity client_release = %d, want 43", req.GetClientRelease())
		}
	default:
		p.t.Errorf("unexpected GetIdentity call %d from release %d", call, req.GetClientRelease())
	}
	return &linkv1.GetIdentityResponse{
		Identity:        p.identity,
		ProtocolVersion: version,
		Capabilities:    req.GetCapabilities(),
		MinimumRelease:  0,
	}, nil
}

func (p *downloadPeer) Connect(_ context.Context, stream linkv1connect.LinkServiceConnectServerStream) error {
	const version = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
	call := p.connectCalls.Add(1)
	first, err := stream.Receive()
	if err != nil {
		p.t.Errorf("Connect(%d) receive handshake: %v", call, err)
		return err
	}
	hs := first.GetHandshake()
	if hs == nil {
		p.t.Errorf("Connect(%d) expected Handshake, got %T", call, first.GetBody())
		return connectrpc.NewError(connectrpc.CodeInvalidArgument, "expected handshake")
	}
	if hs.GetWorkspaceId() != p.identity.GetWorkspaceId() || hs.GetProtocolVersion() != version {
		p.t.Errorf("Connect(%d) unexpected handshake workspace=%q version=%v", call, hs.GetWorkspaceId(), hs.GetProtocolVersion())
		return connectrpc.NewError(connectrpc.CodeInvalidArgument, "unexpected handshake")
	}

	switch call {
	case 1:
		p.firstRelease.Store(hs.GetClientRelease())
		if got := p.publisher.manifestRequests.Load(); got != 0 {
			p.t.Errorf("publisher contacted before UpgradeRequired: manifest requests = %d", got)
		}
		if !p.upgradeOnHeartbeat {
			return stream.Send(upgradeRequiredFrame(43))
		}
		return p.serveFirstLinkUntilHeartbeat(stream, hs.GetCapabilities())
	case 2:
		p.secondRelease.Store(hs.GetClientRelease())
		return p.serveSecondLinkAndRevoke(stream, hs.GetCapabilities())
	default:
		p.t.Errorf("unexpected Connect call %d from release %d", call, hs.GetClientRelease())
		return stream.Send(revokedCloseFrame())
	}
}

func (p *downloadPeer) serveFirstLinkUntilHeartbeat(stream linkv1connect.LinkServiceConnectServerStream, capabilities []string) error {
	if err := stream.Send(welcomeFrame(1, 1, p.identity, capabilities)); err != nil {
		p.t.Errorf("Connect(1) send Welcome: %v", err)
		return err
	}
	helloMsg, err := stream.Receive()
	if err != nil {
		p.t.Errorf("Connect(1) receive Hello: %v", err)
		return err
	}
	hello := helloMsg.GetHello()
	if hello == nil || hello.GetStartSequence() != 1 || len(hello.GetLiveExecutionIds()) != 0 {
		p.t.Errorf("Connect(1) unexpected Hello: %+v", helloMsg)
		return connectrpc.NewError(connectrpc.CodeInvalidArgument, "unexpected hello")
	}
	p.helloCalls.Add(1)
	if err = p.checkTool(stream, 1); err != nil {
		return err
	}
	hbMsg, err := stream.Receive()
	if err != nil {
		p.t.Errorf("Connect(1) receive Heartbeat: %v", err)
		return err
	}
	hb := hbMsg.GetHeartbeat()
	if hb == nil || hb.GetClientRelease() != 42 || len(hb.GetLiveExecutionIds()) != 0 {
		p.t.Errorf("Connect(1) unexpected Heartbeat: %+v", hbMsg)
		return connectrpc.NewError(connectrpc.CodeInvalidArgument, "unexpected heartbeat")
	}
	p.heartbeatSeen.Store(true)
	return stream.Send(upgradeRequiredFrame(43))
}

func (p *downloadPeer) serveSecondLinkAndRevoke(stream linkv1connect.LinkServiceConnectServerStream, capabilities []string) error {
	const startSeq = uint64(2)
	if err := stream.Send(welcomeFrame(startSeq, 2, p.identity, capabilities)); err != nil {
		p.t.Errorf("Connect(2) send Welcome: %v", err)
		return err
	}
	helloMsg, err := stream.Receive()
	if err != nil {
		p.t.Errorf("Connect(2) receive Hello: %v", err)
		return err
	}
	hello := helloMsg.GetHello()
	if hello == nil || hello.GetStartSequence() != startSeq || len(hello.GetLiveExecutionIds()) != 0 {
		p.t.Errorf("Connect(2) unexpected Hello: %+v", helloMsg)
		return connectrpc.NewError(connectrpc.CodeInvalidArgument, "unexpected hello")
	}
	p.helloCalls.Add(1)
	if err := p.checkTool(stream, startSeq); err != nil {
		return err
	}
	return stream.Send(revokedCloseFrame())
}

// Exercise a real PTY without a grant. The temporary alias must shadow PATH
// and must track the running image, not a global installation or a prior boot.
func (p *downloadPeer) checkTool(stream linkv1connect.LinkServiceConnectServerStream, boot uint64) error {
	if runtime.GOOS == "windows" {
		return nil // No managed tool capability on Windows.
	}
	id := executionid.New().String()
	script := fmt.Sprintf(`/usr/bin/readlink "$(command -v memoh)" > tool-%d`, boot)
	cmd := &linkv1.Command{
		Id: "check-tool", ExecutionId: id, StartSequence: boot,
		Operation: &linkv1.Command_Spawn{Spawn: &linkv1.SpawnCommand{Spec: &linkv1.SpawnSpec{Script: script}}},
	}
	if err := stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Command{Command: cmd}}); err != nil {
		return err
	}
	for range 2 {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		if reply := msg.GetReply(); reply != nil && reply.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_OK {
			continue
		}
		if event := msg.GetEvent(); event == nil || event.GetExecutionId() != id || event.GetExitCode() != 0 {
			p.t.Errorf("unexpected PTY result: %v", msg)
		}
	}
	return nil
}

func welcomeFrame(startSeq, epoch uint64, identity *linkv1.Identity, capabilities []string) *linkv1.ConnectResponse {
	return &linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_Welcome{
			Welcome: &linkv1.Welcome{
				StartSequence:   startSeq,
				Epoch:           epoch,
				ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL,
				Identity:        identity,
				Capabilities:    capabilities,
			},
		},
	}
}

func upgradeRequiredFrame(minimum uint64) *linkv1.ConnectResponse {
	return &linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_UpgradeRequired{
			UpgradeRequired: &linkv1.UpgradeRequired{MinimumRelease: minimum},
		},
	}
}

func revokedCloseFrame() *linkv1.ConnectResponse {
	return &linkv1.ConnectResponse{
		Body: &linkv1.ConnectResponse_Close{
			Close: &linkv1.Close{Reason: linkv1.CloseReason_CLOSE_REASON_REVOKED},
		},
	}
}

func TestLauncherDownloadsSignedCoreOverHTTPS(t *testing.T) {
	if testing.Short() {
		t.Skip("builds launcher and two client releases and tests HTTPS upgrade over WebSocket")
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, untrustedKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	publisher := &releasePublisher{t: t}
	pubServer := httptest.NewTLSServer(publisher)
	defer pubServer.Close()
	manifestURL := pubServer.URL + testManifestPath

	overlay := launcherCAOverlay(t, pubServer.Certificate().Raw)
	base := newLocalClient(t, key)
	core43Path := filepath.Join(base.home, "staged", filepath.Base(base.core))
	buildClient(
		t,
		base.launcher,
		".",
		"-X "+releasePkg+".Build=41 -X "+releasePkg+".ManifestURL="+manifestURL+" -X "+releasePkg+".PublicKey="+base64.StdEncoding.EncodeToString(pub),
		overlay,
	)
	buildClient(t, base.core, "../../cli/memoh", "-X "+releasePkg+".Build=42", "")
	buildClient(t, core43Path, "../../cli/memoh", "-X "+releasePkg+".Build=43", "")
	writeManifest(t, base.core, 42, key, readFixture(t, base.core))

	launcherBin := readFixture(t, base.launcher)
	core42Bin := readFixture(t, base.core)
	core42Manifest := readFixture(t, filepath.Join(filepath.Dir(base.core), "manifest.json"))
	core43Bin := readFixture(t, core43Path)

	t.Run("startup refresh and cleanup", func(t *testing.T) {
		client := newLocalClient(t, key)
		writeExecutable(t, client.launcher, launcherBin)
		writeExecutable(t, client.core, core42Bin)
		writeManifest(t, client.core, 42, key, core42Bin)
		publisher.reset(signEnvelope(43, untrustedKey, core43Bin), core43Bin, 43)
		// The old local image remains usable after a failed voluntary refresh.
		cmd := client.command(t, "daemon", "run", "--help")
		cmd.Stdin = strings.NewReader("")
		checkExit(t, cmd, 0, "", "Usage")
		client.checkVersion(t, 42)
		if publisher.manifestRequests.Load() != 1 || publisher.binaryRequests.Load() != 0 {
			t.Fatal("startup did not reject the invalid signature before download")
		}
		publisher.reset(signEnvelope(43, key, core43Bin), core43Bin, 43)
		cmd = client.command(t, "daemon", "run", "--help")
		cmd.Stdin = strings.NewReader("")
		checkExit(t, cmd, 0, "", "Usage")
		client.checkVersion(t, 43)
		checkExit(t, client.command(t, "update"), 0, "memoh-core 43\n", "")
		checkExit(t, client.command(t, "launcher", "clean"), 0, "active: 43\nremoved: [42]\nin use: []\n", "")
		if publisher.binaryRequests.Load() != 1 || publisher.manifestRequests.Load() != 2 {
			t.Fatal("explicit update did not reuse verified installation")
		}
		client.checkVersion(t, 43)
	})

	for _, tc := range []struct {
		name               string
		upgradeOnHeartbeat bool
		publishedRelease   uint64
		publishedSigner    ed25519.PrivateKey
		publishedBinary    []byte
		wantExit           int
		wantStdout         string
		wantStderr         string
		wantBinaryRequests int32
		wantIdentityCalls  int32
		wantConnectCalls   int32
		wantHelloCalls     int32
		wantActiveRelease  uint64
		wantStatus         string
	}{
		{
			name:               "handshake upgrade",
			upgradeOnHeartbeat: false,
			publishedRelease:   43,
			publishedSigner:    key,
			publishedBinary:    core43Bin,
			wantExit:           clikit.ExitNoPerm,
			wantStdout:         "41 restart\n",
			wantBinaryRequests: 1,
			wantIdentityCalls:  2,
			wantConnectCalls:   2,
			wantHelloCalls:     1,
			wantActiveRelease:  43,
			wantStatus:         fmt.Sprintf("launcher: 41\nsource: %s\nkey configured: true\nfloor: 43\ncached: [42 43]\nmemoh-core: 43\n", manifestURL),
		},
		{
			name:               "heartbeat upgrade",
			upgradeOnHeartbeat: true,
			publishedRelease:   43,
			publishedSigner:    key,
			publishedBinary:    core43Bin,
			wantExit:           clikit.ExitNoPerm,
			wantStdout:         "41 restart\n",
			wantBinaryRequests: 1,
			wantIdentityCalls:  2,
			wantConnectCalls:   2,
			wantHelloCalls:     2,
			wantActiveRelease:  43,
			wantStatus:         fmt.Sprintf("launcher: 41\nsource: %s\nkey configured: true\nfloor: 43\ncached: [42 43]\nmemoh-core: 43\n", manifestURL),
		},
		{
			name:               "bad signature",
			upgradeOnHeartbeat: false,
			publishedRelease:   43,
			publishedSigner:    untrustedKey,
			publishedBinary:    core43Bin,
			wantExit:           1,
			wantStdout:         "41 restart\n",
			wantStderr:         "update",
			wantBinaryRequests: 0,
			wantIdentityCalls:  1,
			wantConnectCalls:   1,
			wantHelloCalls:     0,
			wantActiveRelease:  42,
			wantStatus:         fmt.Sprintf("launcher: 41\nsource: %s\nkey configured: true\nfloor: 0\ncached: [42]\nmemoh-core: 42\n", manifestURL),
		},
		{
			name:               "downgrade",
			upgradeOnHeartbeat: false,
			publishedRelease:   41,
			publishedSigner:    key,
			publishedBinary:    core42Bin,
			wantExit:           1,
			wantStdout:         "41 restart\n",
			wantStderr:         "update",
			wantBinaryRequests: 0,
			wantIdentityCalls:  1,
			wantConnectCalls:   1,
			wantHelloCalls:     0,
			wantActiveRelease:  42,
			wantStatus:         fmt.Sprintf("launcher: 41\nsource: %s\nkey configured: true\nfloor: 0\ncached: [42]\nmemoh-core: 42\n", manifestURL),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			publisher.reset(signEnvelope(tc.publishedRelease, tc.publishedSigner, tc.publishedBinary), tc.publishedBinary, tc.publishedRelease)

			client := newLocalClient(t, key)
			writeExecutable(t, client.launcher, launcherBin)
			writeExecutable(t, client.core, core42Bin)
			manifest42Path := filepath.Join(filepath.Dir(client.core), "manifest.json")
			if err := os.WriteFile(manifest42Path, core42Manifest, 0o600); err != nil {
				t.Fatal(err)
			}

			token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
			if err != nil {
				t.Fatal(err)
			}
			peer := &downloadPeer{
				t: t,
				identity: &linkv1.Identity{
					InstallationId: "inst_" + rand.Text(),
					TenantId:       "tnt_" + rand.Text(),
					WorkspaceId:    "wrk_" + rand.Text(),
				},
				publisher:          publisher,
				upgradeOnHeartbeat: tc.upgradeOnHeartbeat,
			}
			rpc := connectrpc.NewServer()
			linkv1connect.RegisterLinkServiceHandler(rpc, peer)
			mux := http.NewServeMux()
			connecthttp.Mount(mux, rpc, connecthttp.WithWebSocket())
			linkServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					t.Errorf("Link request %s missing expected pipe credential", r.URL.Path)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				mux.ServeHTTP(w, r)
			}))
			defer linkServer.Close()

			stateDir := t.TempDir()
			project := t.TempDir()
			cmd := downloadCommand(t, client, "daemon", "run", "--server", linkServer.URL, "--workspace", peer.identity.GetWorkspaceId(), "--state-dir", stateDir, "--workdir", project)
			cmd.Stdin = strings.NewReader(token + "\n")
			if runtime.GOOS == "windows" {
				tc.wantStdout = "" // No second launcher entry on Windows.
			}
			checkExit(t, cmd, tc.wantExit, tc.wantStdout, tc.wantStderr)

			if got := publisher.manifestRequests.Load(); got != 1 {
				t.Fatalf("manifest requests = %d, want 1", got)
			}
			if got := publisher.binaryRequests.Load(); got != tc.wantBinaryRequests {
				t.Fatalf("binary requests = %d, want %d", got, tc.wantBinaryRequests)
			}
			if got := peer.identityCalls.Load(); got != tc.wantIdentityCalls {
				t.Fatalf("identity calls = %d, want %d", got, tc.wantIdentityCalls)
			}
			if got := peer.connectCalls.Load(); got != tc.wantConnectCalls {
				t.Fatalf("connect calls = %d, want %d", got, tc.wantConnectCalls)
			}
			if got := peer.helloCalls.Load(); got != tc.wantHelloCalls {
				t.Fatalf("hello calls = %d, want %d", got, tc.wantHelloCalls)
			}
			if got := peer.firstRelease.Load(); got != 42 {
				t.Fatalf("first handshake release = %d, want 42", got)
			}
			if tc.upgradeOnHeartbeat && !peer.heartbeatSeen.Load() {
				t.Fatal("expected heartbeat before UpgradeRequired")
			}
			if tc.wantConnectCalls == 2 {
				if got := peer.secondRelease.Load(); got != 43 {
					t.Fatalf("second handshake release = %d, want 43", got)
				}
			}

			if !bytes.Equal(readFixture(t, client.core), core42Bin) || !bytes.Equal(readFixture(t, manifest42Path), core42Manifest) {
				t.Fatal("original signed release 42 was modified")
			}

			checkIdentityBinding(t, stateDir, peer.identity)
			client.checkVersion(t, tc.wantActiveRelease)
			checkExit(t, downloadCommand(t, client, "launcher", "status"), 0, tc.wantStatus, "")
			if runtime.GOOS != "windows" && tc.upgradeOnHeartbeat {
				for i, number := range []string{"42", "43"} {
					got := strings.TrimSpace(string(readFixture(t, filepath.Join(project, fmt.Sprintf("tool-%d", i+1)))))
					want := filepath.Join(filepath.Dir(filepath.Dir(client.core)), number, filepath.Base(client.core))
					if got != want {
						t.Fatalf("managed entry = %q, want %q", got, want)
					}
				}
			}
		})
	}
}

func signEnvelope(number uint64, signer ed25519.PrivateKey, binary []byte) []byte {
	payload := []byte(fmt.Sprintf(`{"release":%d,"os":%q,"arch":%q,"size":%d,"sha256":"%x"}`,
		number, runtime.GOOS, runtime.GOARCH, len(binary), sha256.Sum256(binary)))
	signature := ed25519.Sign(signer, payload)
	return []byte(fmt.Sprintf(`{"payload":%q,"signature":%q}`, base64.StdEncoding.EncodeToString(payload), base64.StdEncoding.EncodeToString(signature)))
}

func downloadCommand(t *testing.T, c localClient, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, c.launcher, args...) //nolint:gosec // G204: the launcher was built in this test's private directory.
	cmd.WaitDelay = time.Second
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"HOME=" + c.home, "PATH=" + c.home, "XDG_CONFIG_HOME=" + c.home, "TMPDIR=" + c.home,
		"USERPROFILE=" + c.home, "APPDATA=" + c.home, "LOCALAPPDATA=" + c.home, "TEMP=" + c.home, "TMP=" + c.home,
		"MEMOH_NO_AUTO_UPDATE=1",
	}
	return cmd
}

func checkIdentityBinding(t *testing.T, stateDir string, want *linkv1.Identity) {
	t.Helper()
	data := readFixture(t, filepath.Join(stateDir, "identity.json"))
	var got struct {
		Version        int    `json:"version"`
		InstallationID string `json:"installation_id"`
		TenantID       string `json:"tenant_id"`
		WorkspaceID    string `json:"workspace_id"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal identity.json: %v", err)
	}
	if got.Version != 1 || got.InstallationID != want.GetInstallationId() ||
		got.TenantID != want.GetTenantId() || got.WorkspaceID != want.GetWorkspaceId() {
		t.Fatalf("identity.json = %+v, want %+v", got, want)
	}
}

// Add a single file to the test launcher build only so it trusts the local
// httptest TLS certificate as a RootCA without disabling TLS verification.
// Also verify that the anonymous pipe credential is preserved across exec and
// never exposed via argv or environment variables.
func launcherCAOverlay(t *testing.T, certDER []byte) string {
	t.Helper()
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	source := fmt.Sprintf(`package release

import (
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
)

func init() {
	for _, value := range slices.Concat(os.Args, os.Environ()) {
		if strings.Contains(value, "mc_wk_") {
			os.Exit(91)
		}
	}
	if len(os.Args) >= 5 && slices.Equal(os.Args[1:5], []string{"--minimum-release", "43", "daemon", "run"}) {
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			os.Exit(92)
		}
		_, _ = fmt.Fprintln(os.Stdout, Number(), "restart")
	} else if len(os.Args) >= 3 && slices.Equal(os.Args[1:3], []string{"daemon", "run"}) {
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			os.Exit(92)
		}
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(%q)) {
		panic("failed to load test publisher certificate")
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		panic("unexpected release transport")
	}
	cloned := tr.Clone()
	if tr.TLSClientConfig == nil {
		panic("release transport missing TLSClientConfig")
	}
	tlsCfg := tr.TLSClientConfig.Clone()
	tlsCfg.RootCAs = pool
	cloned.TLSClientConfig = tlsCfg
	client.Transport = cloned
}
`, string(certPEM))

	dir := t.TempDir()
	file := filepath.Join(dir, "test_publisher_ca.go")
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	virtual, err := filepath.Abs("../internal/release/test_publisher_ca.go")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]map[string]string{"Replace": {virtual: file}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

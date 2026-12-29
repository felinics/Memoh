package main_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

type switchPeer struct {
	linkv1connect.UnimplementedLinkServiceHandler
	t              *testing.T
	identity       *linkv1.Identity
	staged, active string
	calls          atomic.Int32
}

func (p *switchPeer) GetIdentity(_ context.Context, req *linkv1.GetIdentityRequest) (*linkv1.GetIdentityResponse, error) {
	const version = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
	stop := connect.NewError(connect.CodeUnauthenticated, "end of identity check")
	call := p.calls.Add(1)
	if req.GetProtocolVersion() != version || req.GetMinProtocolVersion() != uint32(version) {
		p.t.Error("the client changed the Link protocol during a release switch")
		return nil, stop
	}
	if call == 2 && req.GetClientRelease() == 43 {
		// End the successor's run before it opens a Link.
		return nil, stop
	}
	if call != 1 || req.GetClientRelease() != 42 {
		p.t.Errorf("unexpected identity probe %d from release %d", call, req.GetClientRelease())
		return nil, stop
	}
	// Publish only after the running v42 has authenticated, before it can restart.
	if p.staged != "" {
		if err := os.Rename(p.staged, p.active); err != nil {
			p.t.Error(err)
			return nil, stop
		}
	}
	return &linkv1.GetIdentityResponse{
		Identity: p.identity, ProtocolVersion: version, Capabilities: req.GetCapabilities(), MinimumRelease: 43,
	}, nil
}

func TestLauncherSwitchesSignedCoreOnIdentity(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the launcher and two client releases")
	}
	overlay := entryProbe(t)
	base := buildLocalClient(t, overlay)
	next := filepath.Join(base.home, "staged", filepath.Base(base.core))
	buildClient(t, next, "../../cli/memoh", "-X "+releasePkg+".Build=43", overlay)
	launcher := readFixture(t, base.launcher)
	current := readFixture(t, base.core)
	manifest := readFixture(t, filepath.Join(filepath.Dir(base.core), "manifest.json"))
	successor := readFixture(t, next)
	_, untrusted, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                    string
		signer                  ed25519.PrivateKey
		projectContainsLauncher bool
		probes                  int32
	}{
		{"missing", nil, false, 1},
		{"untrusted signature", untrusted, false, 1},
		{"signed successor", base.key, false, 2},
		{"project contains launcher", base.key, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Never remove a published release to reset the next case.
			client := newLocalClient(t, base.key)
			writeExecutable(t, client.launcher, launcher)
			writeExecutable(t, client.core, current)
			currentManifest := filepath.Join(filepath.Dir(client.core), "manifest.json")
			if err := os.WriteFile(currentManifest, manifest, 0o600); err != nil {
				t.Fatal(err)
			}
			peer := &switchPeer{t: t, identity: &linkv1.Identity{
				InstallationId: "inst_" + rand.Text(),
				TenantId:       "tnt_" + rand.Text(),
				WorkspaceId:    "wrk_" + rand.Text(),
			}}
			if tc.signer != nil {
				peer.staged = filepath.Join(client.home, "staged")
				peer.active = filepath.Join(filepath.Dir(filepath.Dir(client.core)), "43")
				image := filepath.Join(peer.staged, filepath.Base(client.core))
				writeExecutable(t, image, successor)
				writeManifest(t, image, 43, tc.signer, successor)
			}
			client.checkSwitch(t, peer, tc.probes, tc.projectContainsLauncher)
			if !bytes.Equal(readFixture(t, client.core), current) || !bytes.Equal(readFixture(t, currentManifest), manifest) {
				t.Fatal("the original signed release changed during the switch")
			}
			switch {
			case tc.signer == nil:
				client.checkVersion(t, 42)
			case tc.signer.Equal(client.key):
				client.checkVersion(t, 43)
			default:
				// A broken higher release must not expose the older signed core.
				checkExit(t, client.command(t, "version"), 1, "", "update manually")
			}
		})
	}
}

func (c localClient) checkSwitch(t *testing.T, peer *switchPeer, probes int32, projectContainsLauncher bool) {
	t.Helper()
	token, _, _, err := crypto.GenerateStructuredToken("mc_wk_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, peer)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != linkv1connect.LinkServiceGetIdentityProcedure || r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("expected only identity probes with the original pipe credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer server.Close()
	cmd := c.command(t, "daemon", "run", "--server", server.URL, "--workspace", peer.identity.GetWorkspaceId(), "--state-dir", t.TempDir())
	cmd.Stdin = strings.NewReader(token + "\n")
	if projectContainsLauncher {
		cmd.Dir = c.home
	}
	reentry := "41 restart\n"
	if runtime.GOOS == "windows" {
		reentry = "" // The waiting launcher runs the successor itself.
	}
	switch {
	case projectContainsLauncher:
		probes = 1
		checkExit(t, cmd, 78, "41\n42\n", "trusted installation; run memoh launcher update manually")
	case probes == 2:
		checkExit(t, cmd, 77, "41\n42\n"+reentry+"43\n", "")
	default:
		checkExit(t, cmd, 1, "41\n42\n"+reentry, "update manually")
	}
	if got := peer.calls.Load(); got != probes {
		t.Fatalf("identity probes = %d, want %d", got, probes)
	}
}

// Observe every process entry, including the short-lived launcher between execs.
// Add one file to the test builds only. Never print arguments or read stdin.
func entryProbe(t *testing.T) string {
	t.Helper()
	const source = `package release

import (
	"fmt"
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
	if len(os.Args) > 1 && os.Args[1] == "version" {
		return
	}
	if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		os.Exit(92)
	}
	if len(os.Args) >= 5 && slices.Equal(os.Args[1:5], []string{"--minimum-release", "43", "daemon", "run"}) {
		fmt.Fprintln(os.Stdout, Number(), "restart")
	} else {
		fmt.Fprintln(os.Stdout, Number())
	}
}`
	dir := t.TempDir()
	file := filepath.Join(dir, "probe.go")
	if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	virtual, err := filepath.Abs("../internal/release/entry_probe.go")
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

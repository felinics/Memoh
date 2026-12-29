package main_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	setupWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2ncd"
	otherWorkspace = "wks_01j9bjq7rkf0tbgt3a5c7w2nce"
)

type setupPeer struct {
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
	t                              *testing.T
	setup, result, workspace, name string
	exchanges                      atomic.Int32
}

func (p *setupPeer) RedeemConnectToken(_ context.Context, req *workspacev1.RedeemConnectTokenRequest) (*workspacev1.RedeemConnectTokenResponse, error) {
	if req.GetToken() != p.setup || req.GetName() != p.name {
		p.t.Error("unexpected setup token or display name")
	}
	resp := &workspacev1.RedeemConnectTokenResponse{CredentialToken: p.result, WorkspaceId: p.workspace}
	return resp, nil
}

func (p *setupPeer) serve(fault, dir string) string {
	rpc := connect.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, p)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.exchanges.Add(1) != 1 || r.Method != http.MethodPost || r.RequestURI != workspacev1connect.WorkspacePairingServiceRedeemConnectTokenProcedure ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || strings.Contains(fmt.Sprint(r.Header), p.setup) {
			p.t.Error("expected one anonymous exchange with the token in the body only")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch fault {
		case "redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
			return
		case "lost reply":
			panic(http.ErrAbortHandler)
		case "service failure":
			http.Error(w, p.setup+" "+p.result, http.StatusServiceUnavailable)
			return
		case "storage failure":
			// Lose access after the local preflight, not before exchange.
			if err := os.Remove(dir); err != nil {
				p.t.Error(err)
			}
		}
		mux.ServeHTTP(w, r)
	}))
	p.t.Cleanup(api.Close)
	return api.URL
}

func (c localClient) checkSetup(t *testing.T) {
	mint := func(prefix string, size int) string {
		t.Helper()
		token, _, _, err := crypto.GenerateStructuredToken(prefix, size)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	// Exercise the 256-byte limit independently of the optional CRLF.
	const prefix = "mc_enr_test"
	setup, machine := mint(prefix, 256-len(prefix)-7), mint("mc_wk_test", 239)
	t.Run("credential environment", func(t *testing.T) {
		for _, name := range []string{"MEMOHD_SETUP_TOKEN", "MEMOH_SETUP_TOKEN", "MEMOHD_TOKEN"} {
			cmd := c.command(t, "setup", "--help")
			cmd.Env = append(cmd.Env, name+"=")
			checkExit(t, cmd, 1, "", "unset credential variables")
		}
	})
	t.Run("vault unavailable before exchange", func(t *testing.T) {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("setup spent a token without a usable vault")
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer api.Close()
		// Without its test key the overlay refuses storage.
		cmd := c.command(t, "setup", "--server", api.URL)
		cmd.Stdin = strings.NewReader(setup + "\n")
		checkExit(t, cmd, 78, setupOutput(t, cmd.Dir), "credential store unavailable")
	})
	for _, tc := range []struct {
		name, result, workspace, diagnostic string
		exit                                int
	}{
		{"success", machine, setupWorkspace, "", 0},
		{"storage failure", machine, setupWorkspace, "revoke", 78},
		{"wrong workspace", machine, "usr_01j9bjq7rkf0tbgt3a5c7w2nce", "not confirmed", 69},
		{"missing credential", machine, "", "not confirmed", 69},
		{"wrong environment", mint("mc_wk_live", 0), setupWorkspace, "not confirmed", 69},
		{"wrong token", setup, setupWorkspace, "not confirmed", 69},
		{"oversized credential", mint("mc_wk_test", 240), setupWorkspace, "not confirmed", 69},
		{"invalid credential", machine[:len(machine)-1] + "!", setupWorkspace, "not confirmed", 69},
		{"redirect", machine, setupWorkspace, "not confirmed", 69},
		{"lost reply", machine, setupWorkspace, "not confirmed", 69},
		{"service failure", machine, setupWorkspace, "not confirmed", 69},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, key := t.TempDir(), rand.Text()
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			command := func(args ...string) *exec.Cmd {
				cmd := c.command(t, args...)
				cmd.Env = append(cmd.Env, "TEST_VAULT_DIR="+dir, "TEST_VAULT_KEY="+key, "HOME="+home, "XDG_CONFIG_HOME="+home, "APPDATA="+home, "USERPROFILE="+home, "LOCALAPPDATA="+home)
				return cmd
			}
			hostname, hostErr := os.Hostname()
			if hostErr != nil {
				t.Fatal(hostErr)
			}
			peer := &setupPeer{t: t, setup: setup, result: tc.result, workspace: tc.workspace, name: hostname}
			if tc.name == "success" {
				peer.name = "Dev laptop #2"
			}
			api := peer.serve(tc.name, dir)
			var probes atomic.Int32
			connector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				probes.Add(1)
				if r.URL.Path != linkv1connect.LinkServiceGetIdentityProcedure || r.Header.Get("Authorization") != "Bearer "+machine {
					t.Error("expected an identity probe with the exchanged credential")
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer connector.Close()
			args := []string{"setup", "--server", api, "--connector", connector.URL}
			if tc.name == "success" {
				args = append(args, "--name", peer.name)
			}
			cmd := command(args...)
			cmd.Stdin = strings.NewReader(setup + "\r\n")
			project := cmd.Dir
			wantOutput := setupOutput(t, project)
			if tc.exit == 0 || tc.name == "storage failure" {
				wantOutput += "Workspace registered: " + setupWorkspace + "\n"
			}
			if tc.exit == 0 {
				wantOutput += "Credentials saved.\nBackground service running. Connection not yet verified; check Workspaces for online status.\n"
			}
			checkExit(t, cmd, tc.exit, wantOutput, tc.diagnostic)
			if peer.exchanges.Load() != 1 || probes.Load() != 0 {
				t.Fatalf("setup made %d exchanges and %d connector requests", peer.exchanges.Load(), probes.Load())
			}
			entries, err := os.ReadDir(dir)
			if err != nil && (tc.name != "storage failure" || !os.IsNotExist(err)) {
				t.Fatal(err)
			}
			if tc.exit != 0 {
				if len(entries) != 0 {
					t.Fatal("unsuccessful exchange left a saved pairing")
				}
				return
			}
			if len(entries) != 1 {
				t.Fatal("expected one saved pairing")
			}
			data := readFixture(t, filepath.Join(dir, entries[0].Name()))
			if bytes.Contains(data, []byte(setup)) || bytes.Contains(data, []byte(machine)) {
				t.Fatal("plaintext credential in the test vault")
			}
			// Unlike a preselected target, enrollment creates its registration at
			// redemption. A duplicate ID must never replace the original credential.
			duplicate := &setupPeer{t: t, setup: mint(prefix, 0), result: mint("mc_wk_test", 0), workspace: setupWorkspace, name: peer.name}
			dupArgs := append([]string(nil), args...)
			dupArgs[2] = duplicate.serve("success", dir)
			cmd = command(dupArgs...)
			cmd.Stdin = strings.NewReader(duplicate.setup + "\n")
			physical, err := filepath.EvalSymlinks(project)
			if err != nil {
				t.Fatal(err)
			}
			checkExit(t, cmd, 78, "Already registered: "+setupWorkspace+" ("+connector.URL+")\nDirectory: "+physical+"\nNo enrollment token was used.\n", "another destination")
			if duplicate.exchanges.Load() != 0 || !bytes.Equal(data, readFixture(t, filepath.Join(dir, entries[0].Name()))) {
				t.Fatal("duplicate workspace changed the saved credential")
			}
			// No credential pipe: both parts of the target must match before dialing.
			run := func(server, workspace string) *exec.Cmd {
				return command("daemon", "run", "--server", server, "--workspace", workspace, "--state-dir", t.TempDir())
			}
			checkExit(t, run(api, setupWorkspace), 78, "", "not paired")
			checkExit(t, run(connector.URL, otherWorkspace), 78, "", "not paired")
			if peer.exchanges.Load() != 1 || probes.Load() != 0 {
				t.Fatal("duplicate setup or a mismatched target reached the network")
			}
			checkExit(t, run(connector.URL, setupWorkspace), 77, "", "")
			checkExit(t, command("daemon", "unregister"), 0, "", "")
			checkExit(t, command("unpair", "--server", connector.URL, "--workspace", setupWorkspace), 0, "", "")
			if remaining, readErr := os.ReadDir(dir); readErr != nil || len(remaining) != 0 {
				t.Fatal("unpair did not remove the local credential")
			}
			checkExit(t, run(connector.URL, setupWorkspace), 78, "", "not paired")
			if peer.exchanges.Load() != 1 || probes.Load() != 1 {
				t.Fatal("only the paired daemon may contact the connector")
			}
		})
	}
}

func setupOutput(t *testing.T, project string) string {
	t.Helper()
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("OS account: %s\nDirectory: %s\nFile access: true. Shell commands run as this user and are not sandboxed.\n", account.Username, physical)
}

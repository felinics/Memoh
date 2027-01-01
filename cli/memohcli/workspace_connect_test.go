package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/cli/memohcli"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

type fakeConnectService struct {
	workspacev1connect.UnimplementedWorkspacePairingServiceHandler
	lastReq    *workspacev1.CreateConnectTokenRequest
	lastAuth   string
	lastTenant string
	response   *workspacev1.CreateConnectTokenResponse
}

func (f *fakeConnectService) CreateConnectToken(_ context.Context, req *workspacev1.CreateConnectTokenRequest) (*workspacev1.CreateConnectTokenResponse, error) {
	f.lastReq = req
	return f.response, nil
}

func startReleaseTestServer(t *testing.T) clientdist.InstallTarget {
	t.Helper()
	target, _ := startReleaseTestServerFor(t, clientdist.ChannelStable, "2.3.4", "2000003000004")
	return target
}

func startReleaseTestServerFor(t *testing.T, channel, version, clientRelease string) (clientdist.InstallTarget, *atomic.Int32) {
	t.Helper()
	posixSHA := strings.Repeat("a", 64)
	winSHA := strings.Repeat("b", 64)
	manifest := clientdist.Manifest{
		Schema:        clientdist.SchemaVersion,
		Product:       clientdist.ProductName,
		Channel:       channel,
		Version:       version,
		ClientRelease: clientRelease,
		Commit:        strings.Repeat("1", 40),
		Artifacts: map[string]clientdist.Artifact{
			"darwin-amd64":  {File: "memoh-" + version + "-darwin-amd64", Size: 100, SHA256: strings.Repeat("2", 64)},
			"darwin-arm64":  {File: "memoh-" + version + "-darwin-arm64", Size: 100, SHA256: strings.Repeat("3", 64)},
			"linux-amd64":   {File: "memoh-" + version + "-linux-amd64", Size: 100, SHA256: strings.Repeat("4", 64)},
			"linux-arm64":   {File: "memoh-" + version + "-linux-arm64", Size: 100, SHA256: strings.Repeat("5", 64)},
			"windows-amd64": {File: "memoh-" + version + "-windows-amd64.exe", Size: 100, SHA256: strings.Repeat("6", 64)},
			"windows-arm64": {File: "memoh-" + version + "-windows-arm64.exe", Size: 100, SHA256: strings.Repeat("7", 64)},
		},
		Installers: clientdist.Installers{
			POSIX:      clientdist.Artifact{File: "install-" + version + ".sh", Size: 20, SHA256: posixSHA},
			PowerShell: clientdist.Artifact{File: "install-" + version + ".ps1", Size: 20, SHA256: winSHA},
		},
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/cli/latest.json":
			_, _ = w.Write(rawManifest)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	baseURL := srv.URL + "/cli"
	prevBase := clientdist.DefaultPublicBaseURL
	clientdist.DefaultPublicBaseURL = baseURL
	t.Cleanup(func() {
		clientdist.DefaultPublicBaseURL = prevBase
	})
	return clientdist.InstallTarget{
		BaseURL:          baseURL,
		Version:          version,
		POSIXScriptSHA:   posixSHA,
		WindowsScriptSHA: winSHA,
	}, &hits
}

func TestWorkspaceConnectGuideAcceptsSnapshotRelease(t *testing.T) {
	target, hits := startReleaseTestServerFor(t, clientdist.ChannelSnapshot, "2.3.4-SNAPSHOT.20261230.1", "0")
	svc := &fakeConnectService{}
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	tenantID := iampub.NewTenantID().String()
	for _, tc := range []struct {
		name       string
		extra      []string
		workdir    string
		tenant     bool
		powerShell bool
	}{
		{name: "posix", extra: []string{"--workdir", "/work/repo"}, workdir: "/work/repo"},
		{name: "powershell", extra: []string{"--scope", "tenant", "--powershell"}, tenant: true, powerShell: true},
	} {
		var stdout, stderr bytes.Buffer
		app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
		app.Stdout, app.Stderr = &stdout, &stderr
		app.Getenv = func(string) string { return "" }
		args := slices.Concat([]string{"workspace", "connect", "--server", srv.URL, "--team", tenantID, "--token", "mc_pat_test_token", "--json"}, tc.extra)
		if code := app.Run(t.Context(), args); code != clikit.ExitOK || svc.lastReq != nil {
			t.Fatalf("%s exit=%d req=%+v stderr=%q", tc.name, code, svc.lastReq, stderr.String())
		}
		var parsed map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
			t.Fatalf("%s unmarshal: %v", tc.name, err)
		}
		cmd, _ := parsed["command"].(string)
		if !connectcommand.VerifyExact(target, srv.URL, cmd, tc.tenant) ||
			!connectcommand.VerifyCanonicalForIntent(target.BaseURL, srv.URL, tc.workdir, tc.tenant, tc.powerShell, cmd) {
			t.Fatalf("%s unexpected command: %q", tc.name, cmd)
		}
		for _, forbidden := range []string{"token", "enrollment_id", "expires_at"} {
			if _, exists := parsed[forbidden]; exists {
				t.Fatalf("%s json guide leaked %q", tc.name, forbidden)
			}
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("expected one latest.json fetch per command without fallback, got %d", hits.Load())
	}
}

func TestWorkspaceConnectGuideSkipsTokenIssuanceForJSONAndRedirect(t *testing.T) {
	target := startReleaseTestServer(t)

	tenantID := iampub.NewTenantID().String()
	svc := &fakeConnectService{
		response: &workspacev1.CreateConnectTokenResponse{
			Token: "mc_enr_live_must_not_be_issued",
		},
	}
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svc.lastAuth = r.Header.Get("Authorization")
		svc.lastTenant = r.Header.Get(httpkit.DefaultTenantHeader)
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	wantPOSIX, err := connectcommand.FormatPOSIX(target, srv.URL, "/work/repo", false)
	if err != nil {
		t.Fatal(err)
	}
	wantScopedPS, err := connectcommand.FormatPowerShell(target, srv.URL, "", true)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	app := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(string) string { return "" }

	code := app.Run(t.Context(), []string{
		"workspace", "connect",
		"--server", srv.URL,
		"--team", tenantID,
		"--token", "mc_pat_test_token",
		"--name", "my-laptop",
		"--workdir", "/work/repo",
	})
	if code != clikit.ExitOK {
		t.Fatalf("exit=%d want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if svc.lastReq != nil {
		t.Fatalf("non-TTY connect must not call CreateConnectToken, got %+v", svc.lastReq)
	}
	if !strings.Contains(stdout.String(), wantPOSIX) || !strings.Contains(stdout.String(), connectcommand.CLINextStep) || strings.Contains(stdout.String(), "mc_enr_") {
		t.Fatalf("unexpected non-TTY stdout: %q", stdout.String())
	}

	// Redirecting stdout to a regular file must also skip token issuance.
	outPath := filepath.Join(t.TempDir(), "guide.txt")
	file, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	app.Stdout = file
	stderr.Reset()
	code = app.Run(t.Context(), []string{
		"workspace", "connect",
		"--server", srv.URL,
		"--team", tenantID,
		"--token", "mc_pat_test_token",
		"--workdir", "/work/repo",
	})
	if closeErr := file.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if code != clikit.ExitOK || svc.lastReq != nil {
		t.Fatalf("file redirect exit=%d lastReq=%+v stderr=%q", code, svc.lastReq, stderr.String())
	}
	fileBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fileBytes), wantPOSIX) || strings.Contains(string(fileBytes), "mc_enr_") {
		t.Fatalf("unexpected redirected file output: %q", string(fileBytes))
	}

	// --json emits secret-free instructions without issuing a token.
	stdout.Reset()
	stderr.Reset()
	app.Stdout = &stdout
	code = app.Run(t.Context(), []string{
		"workspace", "connect",
		"--server", srv.URL,
		"--team", tenantID,
		"--token", "mc_pat_test_token",
		"--scope", "tenant",
		"--powershell",
		"--json",
	})
	if code != clikit.ExitOK || svc.lastReq != nil {
		t.Fatalf("json exit=%d lastReq=%+v stderr=%q", code, svc.lastReq, stderr.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal json: %v (%s)", err, stdout.String())
	}
	if parsed["server"] != srv.URL || parsed["command"] != wantScopedPS || parsed["owner_scope"] != "tenant" || parsed["next_step"] != connectcommand.CLINextStep {
		t.Fatalf("unexpected json payload: %+v", parsed)
	}
	for _, forbidden := range []string{"token", "enrollment_id", "expires_at"} {
		if _, exists := parsed[forbidden]; exists {
			t.Fatalf("json guide must omit %q: %+v", forbidden, parsed)
		}
	}

	// Reject secret markers in --name and --workdir before any RPC call.
	for _, args := range [][]string{
		{"--name", "mc_enr_secret"},
		{"--name", "device-mc_penr_live_hidden"},
		{"--workdir", "/tmp/MC_PENR_live_hidden"},
		{"--scope", "mc_penr_live_hidden"},
		{"--workdir", "/tmp/mc_wk_secret"},
	} {
		stdout.Reset()
		stderr.Reset()
		full := append([]string{"workspace", "connect", "--server", srv.URL, "--team", tenantID, "--token", "mc_pat_test_token"}, args...)
		if code := app.Run(t.Context(), full); code != clikit.ExitUsage || svc.lastReq != nil {
			t.Fatalf("expected ExitUsage for %v without RPC, got code=%d req=%+v", args, code, svc.lastReq)
		}
	}
}

func TestWorkspaceSetupCodeRequiresPipeBeforeIssuance(t *testing.T) {
	t.Parallel()
	const code = "mc_enr_test_only"
	svc := &fakeConnectService{response: &workspacev1.CreateConnectTokenResponse{Token: code, Command: "not a code"}}
	rpc := connectrpc.NewServer()
	workspacev1connect.RegisterWorkspacePairingServiceHandler(rpc, svc)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	app := memohcli.NewApp()
	var diag, out bytes.Buffer
	app.Getenv = func(string) string { return "" }
	app.Stderr = &diag
	app.Stdout = &out
	args := []string{"workspace", "connect", "--for-setup", "--server", srv.URL, "--team", iampub.NewTenantID().String(), "--token", "mc_pat_test_token"}
	if app.Run(t.Context(), args) != clikit.ExitUsage || svc.lastReq != nil || out.Len() != 0 {
		t.Fatal("issued a setup code outside a pipe")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	app.Stdout = writer
	for _, incompatible := range []string{"--workdir=/app", "--json", "--powershell"} {
		if app.Run(t.Context(), slices.Concat(args, []string{incompatible})) != clikit.ExitUsage || svc.lastReq != nil {
			t.Fatalf("issued a setup code with conflicting flag %s", incompatible)
		}
	}
	if app.Run(t.Context(), args) != clikit.ExitOK || svc.lastReq == nil {
		t.Fatal("failed to issue setup code")
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != code+"\n" || strings.Contains(diag.String(), code) {
		t.Fatal("expected one code in the pipe only")
	}
}

func TestWorkspaceConnectHelpAndAuthRequirement(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	// Unauthenticated remote help and --describe must fail closed without leaking remote flags.
	unauthApp := memohcli.NewApp(memohcli.WithVersion("2.0.0-test"))
	unauthApp.Stdout = &stdout
	unauthApp.Stderr = &stderr
	unauthApp.Getenv = func(string) string { return "" }
	if code := unauthApp.Run(t.Context(), []string{"workspace", "connect", "--help"}); code != clikit.ExitNoPerm {
		t.Fatalf("unauthenticated --help exit=%d want %d stderr=%q", code, clikit.ExitNoPerm, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	app := memohcli.NewApp(
		memohcli.WithVersion("2.0.0-test"),
		memohcli.WithCatalogDiscoverer(func(_ context.Context, _ *clikit.Invocation, _ []string) (clikit.DiscoveryResult, error) {
			return clikit.DiscoveryResult{
				State: clikit.DiscoveryStateOK,
				Entries: []clikit.DiscoveredEntry{
					{
						Path:    []string{"workspace", "connect"},
						Group:   "workspace",
						Kind:    "leaf",
						Summary: "Show native client setup instructions or issue a one-time connection code",
						Forms:   []string{"memoh workspace connect [--name NAME] [--workdir DIR] [--scope user|tenant] [--powershell] [--for-setup]"},
					},
				},
			}, nil
		}),
	)
	app.Stdout = &stdout
	app.Stderr = &stderr
	app.Getenv = func(string) string { return "" }

	if code := app.Run(t.Context(), []string{"workspace", "connect", "--help"}); code != clikit.ExitOK {
		t.Fatalf("--help exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "--name") || !strings.Contains(stdout.String(), "--workdir") {
		t.Fatalf("help missing flags:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"environment", "connect", "--help"}); code != clikit.ExitOK {
		t.Fatalf("environment alias --help exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "memoh workspace connect") {
		t.Fatalf("environment alias help missing canonical workspace form:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "connect", "--describe"}); code != clikit.ExitOK {
		t.Fatalf("--describe exit=%d stderr=%q", code, stderr.String())
	}
	var desc struct {
		Annotations clikit.Annotations `json:"annotations"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &desc); err != nil {
		t.Fatalf("unmarshal describe: %v", err)
	}
	if !desc.Annotations.RequiresAuth {
		t.Fatalf("expected RequiresAuth annotation, got %+v", desc.Annotations)
	}

	stdout.Reset()
	stderr.Reset()
	if code := app.Run(t.Context(), []string{"workspace", "connect"}); code != clikit.ExitConfig {
		t.Fatalf("unauthenticated exit=%d want ExitConfig (%d)", code, clikit.ExitConfig)
	}
}

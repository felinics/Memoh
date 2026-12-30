package harness

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	agentCLIVersion = "0.0.42"
	agentCLIRelease = "42"
	cliUnified      = "memoh"
	cliPackaged     = "memoh-npm"
	cliUnavailable  = "memoh tool is unavailable\n"
	cliUsage        = "Usage: memoh tool <command>\n"
)

type agentCLIRun func(string, string, int, ...string) string

// AgentCLIStubLLMOptions describes a successful response and its token usage.
type AgentCLIStubLLMOptions struct {
	ReplyText    string
	InputTokens  int64
	OutputTokens int64
}

// AgentCLIStubLLM serves local Responses streams with a controllable pause.
type AgentCLIStubLLM struct {
	reply AgentCLIStubLLMOptions
	url   string
	hits  atomic.Int64
	next  atomic.Pointer[AgentCLIHoldGate]
}

// AgentCLIHoldGate synchronizes a test with the first flushed delta of one request.
type AgentCLIHoldGate struct {
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
	once     sync.Once
}

// InstallAgentCLI packs the unified memoh binary into the npm package layout
// for the current host platform, verifies its linked RPC boundaries, unpacks
// it into a private directory, and returns the path to bin/memoh.cjs.
func InstallAgentCLI(t *testing.T, moduleDir string) string {
	t.Helper()
	target := hostNpmTarget()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(parent, "packed")
	installDir := filepath.Join(parent, "installed")
	runAgentNpmPack(t, moduleDir, target, packDir)
	return unpackAndCheckAgentPackages(t, packDir, installDir, target)
}

func unpackAndCheckAgentPackages(t *testing.T, packDir, installDir, target string) string {
	t.Helper()
	var manifest struct {
		Packages []struct {
			Name     string `json:"name"`
			Platform string `json:"platform"`
			File     string `json:"file"`
		} `json:"packages"`
	}
	raw, err := os.ReadFile(filepath.Join(packDir, "manifest.json")) //nolint:gosec // G304: test-owned temp directory manifest.
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	mainRoot := filepath.Join(installDir, "main")
	mainFound := false
	for _, pkg := range manifest.Packages {
		if pkg.Name == "@felinics/memoh" {
			unpackTarPackage(t, filepath.Join(packDir, pkg.File), mainRoot)
			mainFound = true
			break
		}
	}
	if !mainFound {
		t.Fatal("missing packed main package @felinics/memoh")
	}
	platPkgDir := ""
	for _, pkg := range manifest.Packages {
		if pkg.Platform == target {
			platPkgDir = filepath.Join(mainRoot, "node_modules", filepath.FromSlash(pkg.Name))
			unpackTarPackage(t, filepath.Join(packDir, pkg.File), platPkgDir)
			break
		}
	}
	if platPkgDir == "" {
		t.Fatalf("missing packed platform package for %s", target)
	}
	binName := "memoh"
	if runtime.GOOS == "windows" {
		binName = "memoh.exe"
	}
	checkInstalledAgentBinary(t, filepath.Join(platPkgDir, "bin", binName))
	return filepath.Join(mainRoot, "bin", "memoh.cjs")
}

func hostNpmTarget() string {
	osName := runtime.GOOS
	if osName == "windows" {
		osName = "win32"
	}
	archName := runtime.GOARCH
	if archName == "amd64" {
		archName = "x64"
	}
	return osName + "-" + archName
}

func runAgentNpmPack(t *testing.T, moduleDir, target, outDir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "cli/npm/scripts/pack.mjs", "--version", agentCLIVersion, "--targets", target, "--out", outDir) //nolint:gosec // G204: runs fixed repo packaging script into private temp dir.
	cmd.Dir = moduleDir
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "GOFLAGS=-p=1", "GOMAXPROCS=2")
	cmd.WaitDelay = 2 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("npm pack.mjs: %v\n%s", err, out)
	}
}

func unpackTarPackage(t *testing.T, tgzPath, dstDir string) {
	t.Helper()
	stage := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "tar", "-xzf", tgzPath, "-C", stage) //nolint:gosec // G204: extracts test-built npm tarball into private temp dir.
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tar extract %s: %v\n%s", tgzPath, err, out)
	}
	if err := os.MkdirAll(filepath.Dir(dstDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(stage, "package"), dstDir); err != nil {
		t.Fatal(err)
	}
}

func checkInstalledAgentBinary(t *testing.T, binPath string) {
	t.Helper()
	// Packaged binaries are stripped. Check the actual linked executable.
	binary, err := os.ReadFile(binPath) //nolint:gosec // G304: test-owned temp directory executable.
	if err != nil || !bytes.Contains(binary, []byte("memoh.workspace.v1.ToolService")) {
		t.Fatalf("missing managed tool RPC in the packaged binary: %v", err)
	}
	for _, pattern := range []string{".admin.v1", "/admin/v1", "adminv1connect"} {
		if bytes.Contains(binary, []byte(pattern)) {
			t.Fatalf("packaged memoh binary links forbidden staff RPC pattern %q", pattern)
		}
	}
}

// BuildAgentCLIs builds the unified memoh binary from the suite's own module.
func BuildAgentCLIs(t *testing.T, moduleDir string) string {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-buildvcs=false", "-o")
	cmd.Args = append(cmd.Args, filepath.Join(dir, "memoh"), "./cli/memoh")
	cmd.Dir = moduleDir
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "GOFLAGS=-p=1", "GOMAXPROCS=2")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build unified CLI: %v\n%s", err, out)
	}
	return dir
}

func newAgentCLIRun(t *testing.T, dir, packaged, token string) agentCLIRun {
	t.Helper()
	home := t.TempDir()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("locate node runtime: %v", err)
	}
	env := []string{"PATH=" + dir, "HOME=" + home, "XDG_CONFIG_HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + home}
	return func(bin, args string, want int, extra ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		switch bin {
		case cliPackaged:
			cmd = exec.CommandContext(ctx, nodeBin, packaged) //nolint:gosec // G204: executes test-packed npm shim via located node binary.
			cmd.Dir = filepath.Dir(packaged)
		case cliUnified:
			cmd = exec.CommandContext(ctx, "./memoh")
			cmd.Dir = dir
		default:
			t.Fatal("unknown test executable")
		}
		cmd.Args = append(cmd.Args, strings.Fields(args)...)
		cmd.Env = slices.Concat(env, extra)
		cmd.WaitDelay = 2 * time.Second
		if strings.HasPrefix(args, "auth set-token ") || strings.HasPrefix(args, "config set-token ") {
			cmd.Stdin = strings.NewReader(token + "\n")
		}
		var out, diagnostic bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diagnostic
		runErr := cmd.Run()
		code := agentCLIExit(t, runErr)
		if code != want || strings.Contains(out.String()+diagnostic.String(), token) || (code == 0) != (diagnostic.Len() == 0) ||
			code != 0 && out.Len() != 0 {
			t.Fatalf("%s %s: exit=%d, want %d with isolated output", bin, args, code, want)
		}
		if code != 0 {
			return diagnostic.String()
		}
		return out.String()
	}
}

func agentCLIExit(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() < 0 {
		t.Fatalf("CLI launch failed: %v", err)
	}
	return exit.ExitCode()
}

// CheckAgentCLIEntrypoints gives the binaries the same home and a valid customer
// login. A tool must never use that login, even when its socket is absent.
func CheckAgentCLIEntrypoints(t *testing.T, dir, packaged, server, token, tenant string) {
	t.Helper()
	run := newAgentCLIRun(t, dir, packaged, token)
	help := run(cliUnified, "--help", 0)
	if !strings.Contains(help, cliUnified) || !strings.Contains(help, "  config ") {
		t.Fatal("unified help lost its name or config commands")
	}
	run(cliUnified, "config set-token --stdin --profile e2e", 0, "MEMOH_SERVER="+server)
	status := RequireCompactJSON[struct {
		Authenticated bool   `json:"authenticated"`
		Profile       string `json:"profile"`
		Server        string `json:"server"`
	}](t, run(cliUnified, "config status --json --compact", 0))
	if !status.Authenticated || status.Profile != "e2e" || status.Server != server {
		t.Fatal("unified login was not persisted")
	}
	if run(cliPackaged, "--version", 0) != "memoh "+agentCLIVersion+"\n" {
		t.Fatal("the npm shim did not dispatch the packaged native binary")
	}
	ver := RequireCompactJSON[struct {
		Name          string `json:"name"`
		Version       string `json:"version"`
		ClientRelease string `json:"client_release"`
	}](t, run(cliPackaged, "version --json", 0))
	if ver.Version != agentCLIVersion || ver.ClientRelease != agentCLIRelease {
		t.Fatalf("unexpected packaged version json: %+v", ver)
	}
	checkCLIIsolation(t, run, help, token, tenant)
	run(cliUnified, "config logout", 0)
	run(cliUnified, "config whoami", 78)
}

func checkCLIIsolation(t *testing.T, run agentCLIRun, help, token, tenant string) {
	t.Helper()
	other := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("managed CLI attempted to use a personal login")
		w.WriteHeader(http.StatusForbidden)
	}))
	other.Start()
	login := []string{"MEMOH_SERVER=" + other.URL, "MEMOH_TOKEN=" + token, "MEMOH_TEAM=" + tenant}
	for _, path := range []string{"agent status", "session list", "provider list", "ask list", "schedule list", "tool list"} {
		if !strings.Contains(help, "  "+strings.Fields(path)[0]+" ") {
			t.Fatalf("unified help missing %s", path)
		}
		checkMissingSocket(t, run, path, login)
	}
	managedLogin := append(slices.Clone(login), "MEMOHD_TOOL_SOCKET=")
	for _, args := range []string{
		"auth login", "config login", "auth status", "config status", "team list", "daemon status", "--server private session list",
		"--profile e2e agent status", "session unknown", "agent session list", "agent provider list",
		"agent tool list", "session submit", "tool ask list", "agent submit --stdin --message private",
		"provider list --json", "-- --json tool list",
	} {
		if run(cliUnified, args, 64, managedLogin...) != cliUsage {
			t.Fatalf("unexpected managed usage diagnostic for %s", args)
		}
	}
	run(cliUnified, "--help", 69, managedLogin...)
}

func checkMissingSocket(t *testing.T, run agentCLIRun, path string, login []string) {
	t.Helper()
	for _, bin := range []string{cliUnified, cliPackaged} {
		for _, socket := range []string{"", "/missing/tool.sock"} {
			if run(bin, path, 69, append(login, "MEMOHD_TOOL_SOCKET="+socket)...) != cliUnavailable {
				t.Fatalf("%s %s fell back to customer credentials", bin, path)
			}
		}
	}
}

// StartAgentCLIStubLLM starts a model endpoint and a failing probe endpoint.
func StartAgentCLIStubLLM(t *testing.T, opts AgentCLIStubLLMOptions) *AgentCLIStubLLM {
	t.Helper()
	if opts.ReplyText == "" {
		opts = AgentCLIStubLLMOptions{ReplyText: "E2E_OK", InputTokens: 10, OutputTokens: 5}
	}
	s := &AgentCLIStubLLM{reply: opts}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok/responses":
			s.hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			if gate := s.next.Swap(nil); gate != nil {
				_, _ = io.WriteString(w, `event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"PART1 "}

`)
				_ = http.NewResponseController(w).Flush()
				close(gate.started)
				select {
				case <-r.Context().Done():
					close(gate.canceled)
				case <-t.Context().Done():
				case <-gate.release:
					writeAgentReply(w, "PART2", "PART1 PART2", 11, 7)
				}
				return
			}
			writeAgentReply(w, opts.ReplyText, opts.ReplyText, opts.InputTokens, opts.OutputTokens)
		case "/fail/responses":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"invalid api key"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Start()
	s.url = srv.URL
	return s
}

func writeAgentReply(w io.Writer, delta, text string, input, output int64) {
	_, _ = fmt.Fprintf(w, `event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":%q}

event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"message","id":"msg_ok","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_ok","status":"completed","usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}

`, delta, text, input, output, input+output)
}

// OKBaseURL is the provider base URL for successful requests.
func (s *AgentCLIStubLLM) OKBaseURL() string { return s.url + "/ok" }

// FailBaseURL is the provider base URL for rejected requests.
func (s *AgentCLIStubLLM) FailBaseURL() string { return s.url + "/fail" }

// Hits counts requests to the successful provider.
func (s *AgentCLIStubLLM) Hits() int64 { return s.hits.Load() }

// ArmHold pauses only the next successful request after the first delta.
func (s *AgentCLIStubLLM) ArmHold() *AgentCLIHoldGate {
	g := &AgentCLIHoldGate{started: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	s.next.Store(g)
	return g
}

// WaitStarted waits for the model to flush the first delta.
func (g *AgentCLIHoldGate) WaitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-g.started:
	case <-time.After(15 * time.Second):
		t.Fatal("model did not receive the request")
	}
}

// Unlock lets the paused response finish.
func (g *AgentCLIHoldGate) Unlock() { g.once.Do(func() { close(g.release) }) }

func (g *AgentCLIHoldGate) waitCanceled(t *testing.T) {
	t.Helper()
	select {
	case <-g.canceled:
	case <-time.After(15 * time.Second):
		t.Fatal("upstream request was not canceled")
	}
}

// RequireCompactJSON decodes exactly one compact JSON line emitted by the CLI.
func RequireCompactJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	value := jsontext.Value(raw)
	var result T
	if err := value.Compact(); err != nil || string(value)+"\n" != raw {
		t.Fatal("expected a single compact JSON line")
	}
	if err := json.Unmarshal(value, &result); err != nil {
		t.Fatal("unexpected CLI result shape")
	}
	return result
}

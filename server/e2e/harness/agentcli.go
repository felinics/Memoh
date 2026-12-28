package harness

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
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
	agentCLIRelease = "42"
	cliManagement   = "memohctl"
	cliTool         = "memoh"
	cliLauncher     = "memoh-client"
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

// InstallAgentCLI uses the distribution builder once per suite. Only the
// ephemeral public key goes to the builder; the launcher selects the local release.
func InstallAgentCLI(t *testing.T, moduleDir string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "client")
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	runAgentDist(t, moduleDir, "prepare", agentCLIRelease, runtime.GOOS, runtime.GOARCH, "https://127.0.0.1:1/manifest.json", base64.StdEncoding.EncodeToString(public), dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	payload, err := root.ReadFile("payload.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = root.WriteFile("signature", ed25519.Sign(signer, payload), 0o600); err != nil {
		t.Fatal(err)
	}
	runAgentDist(t, moduleDir, "seal", dir, filepath.Join(dir, "signature"))
	// The build already has the bundle layout except for the signed manifest.
	versionDir := filepath.Join("versions", agentCLIRelease)
	if err = root.Rename("manifest.json", filepath.Join(versionDir, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	checkInstalledAgentCore(t, root, versionDir)
	return filepath.Join(dir, "bin", "memoh-client")
}

func runAgentDist(t *testing.T, moduleDir string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "run", "-mod=readonly", "./server/tools/workspacedist")
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = moduleDir
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "GOFLAGS=-p=1", "GOMAXPROCS=2")
	cmd.WaitDelay = 2 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("workspacedist %s: %v\n%s", args[0], err, out)
	}
}

func checkInstalledAgentCore(t *testing.T, root *os.Root, versionDir string) {
	t.Helper()
	// Distribution binaries are stripped. Check the actual linked core, not a second build.
	core, err := root.ReadFile(filepath.Join(versionDir, "memoh-client-core"))
	if err != nil || !bytes.Contains(core, []byte("memoh.workspace.v1.ToolService")) {
		t.Fatalf("missing managed tool RPC in the installed core: %v", err)
	}
	for _, pattern := range []string{
		".admin.v1", "/admin/v1", "adminv1connect",
		"/memoh.agentsession.v1.AgentChatService/", "/memoh.llmrequests.v1.LlmProviderService/",
		"/memoh.iam.v1.AccountService/",
	} {
		if bytes.Contains(core, []byte(pattern)) {
			t.Fatalf("memoh-client-core links forbidden RPC pattern %q", pattern)
		}
	}
}

// BuildAgentCLIs builds the two independent entry points from the suite's own module.
func BuildAgentCLIs(t *testing.T, moduleDir string) string {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-buildvcs=false", "-o")
	cmd.Args = append(cmd.Args, dir, "./cli/memohctl", "./cli/memoh")
	cmd.Dir = moduleDir
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "GOFLAGS=-p=1", "GOMAXPROCS=2")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build CLI pair: %v\n%s", err, out)
	}
	return dir
}

func newAgentCLIRun(t *testing.T, dir, signed, token string) agentCLIRun {
	t.Helper()
	home := t.TempDir()
	env := []string{"PATH=" + dir, "HOME=" + home, "XDG_CONFIG_HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + home}
	return func(bin, args string, want int, extra ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		switch bin {
		case cliLauncher:
			cmd = exec.CommandContext(ctx, "./memoh-client")
			cmd.Dir = filepath.Dir(signed)
		case cliManagement:
			cmd = exec.CommandContext(ctx, "./memohctl")
			cmd.Dir = dir
		case cliTool:
			cmd = exec.CommandContext(ctx, "./memoh")
			cmd.Dir = dir
		default:
			t.Fatal("unknown test executable")
		}
		cmd.Args = append(cmd.Args, strings.Fields(args)...)
		cmd.Env = slices.Concat(env, extra)
		cmd.WaitDelay = 2 * time.Second
		if strings.HasPrefix(args, "auth set-token ") {
			cmd.Stdin = strings.NewReader(token + "\n")
		}
		var out, diagnostic bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diagnostic
		err := cmd.Run()
		code := agentCLIExit(t, err)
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
func CheckAgentCLIEntrypoints(t *testing.T, dir, signed, server, token, tenant string) {
	t.Helper()
	run := newAgentCLIRun(t, dir, signed, token)
	help := run(cliManagement, "--help", 0)
	if !strings.Contains(help, cliManagement) || !strings.Contains(help, "  auth ") {
		t.Fatal("management help lost its name or authentication commands")
	}
	run(cliManagement, "auth set-token --stdin --profile e2e", 0, "MEMOH_SERVER="+server)
	status := RequireCompactJSON[struct {
		Authenticated bool   `json:"authenticated"`
		Profile       string `json:"profile"`
		Server        string `json:"server"`
	}](t, run(cliManagement, "auth status --json --compact", 0))
	if !status.Authenticated || status.Profile != "e2e" || status.Server != server {
		t.Fatal("management login was not persisted")
	}
	if run(cliLauncher, "--version", 0) != "memoh-client-core "+agentCLIRelease+"\n" {
		t.Fatal("the launcher did not select the signed core")
	}
	checkCLIIsolation(t, run, help, token, tenant)
	run(cliManagement, "auth logout", 0)
	run(cliManagement, "auth whoami", 78)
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
		if strings.Contains(help, "  "+strings.Fields(path)[0]+" ") {
			t.Fatalf("management help exposed %s", path)
		}
		run(cliManagement, path, 64)
		run(cliManagement, path, 64, "MEMOHD_TOOL_SOCKET=")
		if run(cliTool, path, 69) != cliUnavailable {
			t.Fatalf("%s consulted the management profile", path)
		}
		checkMissingSocket(t, run, path, login)
	}
	for _, args := range []string{
		"auth login", "auth status", "team list", "daemon status", "--server private session list",
		"--profile e2e agent status", "session unknown", "agent session list", "agent provider list",
		"agent tool list", "session submit", "tool ask list", "agent submit --stdin --message private",
		"provider list --json", "-- --json tool list",
	} {
		if run(cliTool, args, 64, login...) != cliUsage {
			t.Fatalf("unexpected managed usage diagnostic for %s", args)
		}
	}
	run(cliTool, "--help", 69, login...)
}

func checkMissingSocket(t *testing.T, run agentCLIRun, path string, login []string) {
	t.Helper()
	for _, bin := range []string{cliTool, cliLauncher} {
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

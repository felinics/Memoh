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
	cliPackaged     = "memoh-release"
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

// InstallAgentCLI packs the unified memoh binary into the native release layout
// for the current host platform, verifies its linked RPC boundaries, copies it
// into a private directory, and returns the path to the native executable.
func InstallAgentCLI(t *testing.T, moduleDir string) string {
	t.Helper()
	target := runtime.GOOS + "-" + runtime.GOARCH
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(parent, "packed")
	installDir := filepath.Join(parent, "installed")
	runAgentReleasePack(t, moduleDir, target, packDir)
	return copyAndCheckAgentBinary(t, packDir, installDir, target)
}

func copyAndCheckAgentBinary(t *testing.T, packDir, installDir, target string) string {
	t.Helper()
	var manifest struct {
		Artifacts map[string]struct {
			File string `json:"file"`
		} `json:"artifacts"`
	}
	manifestPath := filepath.Join(packDir, "latest.json")
	raw, err := os.ReadFile(manifestPath) //nolint:gosec // G304: test-owned temp directory manifest.
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	art, ok := manifest.Artifacts[target]
	if !ok || art.File == "" {
		t.Fatalf("missing packed native artifact for %s", target)
	}
	localName := cliUnified
	expectedFile := cliUnified + "-" + agentCLIVersion + "-" + target
	if runtime.GOOS == "windows" {
		localName += ".exe"
		expectedFile += ".exe"
	}
	if art.File != expectedFile || filepath.Base(art.File) != art.File {
		t.Fatalf("unexpected packed native artifact filename for %s: got %q, want %q", target, art.File, expectedFile)
	}
	srcBin := filepath.Join(packDir, art.File)
	binary := checkInstalledAgentBinary(t, srcBin)
	if err = os.MkdirAll(installDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dstBin := filepath.Join(installDir, localName)
	mode := os.FileMode(0o700)
	if runtime.GOOS == "windows" {
		mode = 0o600
	}
	if err = os.WriteFile(dstBin, binary, mode); err != nil {
		t.Fatal(err)
	}
	return dstBin
}

func runAgentReleasePack(t *testing.T, moduleDir, target, outDir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "cli/release/scripts/pack.mjs", "--version", agentCLIVersion, "--targets", target, "--out", outDir) //nolint:gosec // G204: runs fixed repo packaging script into private temp dir.
	cmd.Dir = moduleDir
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOPROXY=off", "GOENV=off", "GOFLAGS=-p=1", "GOMAXPROCS=2")
	cmd.WaitDelay = 2 * time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("release pack.mjs: %v\n%s", err, out)
	}
}

func checkInstalledAgentBinary(t *testing.T, binPath string) []byte {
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
	return binary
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
	env := []string{"PATH=" + dir, "HOME=" + home, "XDG_CONFIG_HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + home}
	return func(bin, args string, want int, extra ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		switch bin {
		case cliPackaged:
			cmd = exec.CommandContext(ctx, packaged)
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
	if !strings.Contains(help, cliUnified) || !strings.Contains(help, "memoh config ") ||
		!strings.Contains(help, "Remote Commands (unauthenticated):") {
		t.Fatal("unified help lost its name or config commands")
	}
	if strings.Contains(help, "memoh agent ") || strings.Contains(help, "memoh session ") {
		t.Fatal("unauthenticated unified help leaked remote commands")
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
		t.Fatal("the packaged native binary did not report the expected version")
	}
	ver := RequireCompactJSON[struct {
		Name          string `json:"name"`
		Version       string `json:"version"`
		ClientRelease string `json:"client_release"`
	}](t, run(cliPackaged, "version --json", 0))
	if ver.Version != agentCLIVersion || ver.ClientRelease != agentCLIRelease {
		t.Fatalf("unexpected packaged version json: %+v", ver)
	}
	authHelp := run(cliUnified, "--help", 0, "MEMOH_TEAM="+tenant)
	checkAuthenticatedUnifiedHelp(t, authHelp)
	checkCLIIsolation(t, run, token, tenant)
	run(cliUnified, "config logout", 0)
	run(cliUnified, "config whoami", 78)
}

func checkAuthenticatedUnifiedHelp(t *testing.T, authHelp string) {
	t.Helper()
	for _, allowed := range []string{"memoh team list", "memoh team-key list", "memoh token list", "memoh inbox list"} {
		if !strings.Contains(authHelp, allowed) {
			t.Fatalf("authenticated unified help missing authorized command %s", allowed)
		}
	}
	for _, withheld := range []string{"memoh agent status", "memoh provider list"} {
		if strings.Contains(authHelp, withheld) {
			t.Fatalf("authenticated unified help leaked out-of-scope command %s", withheld)
		}
	}
}

func checkCLIIsolation(t *testing.T, run agentCLIRun, token, tenant string) {
	t.Helper()
	other := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("managed CLI attempted to use a personal login")
		w.WriteHeader(http.StatusForbidden)
	}))
	other.Start()
	login := []string{"MEMOH_SERVER=" + other.URL, "MEMOH_TOKEN=" + token, "MEMOH_TEAM=" + tenant}
	for _, path := range []string{"agent status", "session list", "provider list", "ask list", "schedule list", "tool list"} {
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

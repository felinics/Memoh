package integration_test

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	turnllm "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// fakeACPShellScript speaks minimal ACP v1 JSON-RPC over stdio (initialize, session/new, session/resume,
// session/set_config_option, session/prompt with thought + message chunks, session/close).
const fakeACPShellScript = `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":true}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp_ext_42","configOptions":[{"id":"model","name":"Model","category":"model","currentValue":"claude-sonnet-4-5","options":[{"value":"claude-sonnet-4-5","name":"Claude Sonnet 4.5"}]}]}}\n' "$id"
      ;;
    *'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp_ext_42","availableCommands":[{"name":"compact"}]}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_ext_42","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"ACP thought"}}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"acp_ext_42","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ACP reply ok"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4,"totalTokens":14}}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

type localStdioACPBridge struct {
	allowedTenant uuid.UUID
	allowedWS     workspace.WorkspaceID
	onResume      func()
	mu            sync.Mutex
	promptLines   []string
}

type localStdioSession struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	scanner  *bufio.Scanner
	onResume func()
	onPrompt func(string)
	mu       sync.Mutex
}

func (b *localStdioACPBridge) OpenACP(ctx context.Context, req public.ACPOpenRequest) (public.ACPSession, error) {
	if req.TenantID != b.allowedTenant || req.ActorID == uuid.Nil() || req.WorkspaceID != b.allowedWS {
		return nil, errors.New("forbidden workspace access")
	}
	cmd := exec.CommandContext(ctx, req.Command, req.Args...) //nolint:gosec // Test harness executes fixed /bin/sh fake ACP script.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &localStdioSession{
		cmd:      cmd,
		stdin:    stdin,
		scanner:  bufio.NewScanner(stdout),
		onResume: b.onResume,
		onPrompt: b.recordPrompt,
	}, nil
}

func (b *localStdioACPBridge) recordPrompt(line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.promptLines = append(b.promptLines, line)
}

func (b *localStdioACPBridge) prompts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.promptLines)
}

func (s *localStdioSession) SendLine(_ context.Context, line string) error {
	if s.onResume != nil && strings.Contains(line, `"method":"session/resume"`) {
		s.onResume()
	}
	if s.onPrompt != nil && strings.Contains(line, `"method":"session/prompt"`) {
		s.onPrompt(line)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := io.WriteString(s.stdin, line+"\n")
	return err
}

func (s *localStdioSession) RecvLine(_ context.Context) (string, error) {
	if !s.scanner.Scan() {
		if err := s.scanner.Err(); err != nil {
			return "", err
		}
		return "", io.EOF
	}
	return s.scanner.Text(), nil
}

func (s *localStdioSession) Close(_ context.Context) error {
	s.mu.Lock()
	_ = s.stdin.Close()
	s.mu.Unlock()
	if s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	_ = s.cmd.Wait()
	return nil
}

// TestACPProviderEndToEndPG verifies ACP provider creation, live ProbeAcpProvider over a real stdio
// subprocess, catalog readback, full AgentSession turn streaming + continuation persistence, and session resume.
func TestACPProviderEndToEndPG(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)
	testDB := sharedCluster.NewDatabase(t)
	rolePools := testDB.OpenRolePools(t)
	ctx := t.Context()

	wsID := workspace.NewWorkspaceID()
	tenantID := uuid.NewV7()
	var resumedCount atomic.Int32

	bridge := &localStdioACPBridge{
		allowedTenant: tenantID,
		allowedWS:     wsID,
		onResume:      func() { resumedCount.Add(1) },
	}

	cfg := agentsession.Config{
		SecretEncryptionKey:        config.NewSecret("integration-test-acp-key-0123456789abcdef"),
		SecretEncryptionKeyID:      "v1",
		AllowInsecureCustomBaseURL: true,
	}
	mod := agentsession.New(cfg, agentsession.Dependencies{
		Pool:      rolePools.App,
		ACPBridge: bridge,
	})
	t.Cleanup(func() { _ = mod.Close() })

	rpcURL, rpcClient := mountActorAwareProviderTestServer(t, mod)
	cli := llmrequestsv1connect.NewLlmProviderServiceClient(rpckit.NewClient(rpcClient, rpcURL))
	actorID := uuid.NewV7()
	ctxA := withTestTenantAndActorHeader(ctx, tenantID, actorID)

	scriptPath := filepath.Join(t.TempDir(), "fake-acp.sh")
	if writeErr := os.WriteFile(scriptPath, []byte(fakeACPShellScript), 0o600); writeErr != nil {
		t.Fatalf("write fake ACP script: %v", writeErr)
	}

	// 1. Create ACP provider bound to wsID running a real /bin/sh fake ACP JSON-RPC agent.
	created, err := cli.CreateProvider(ctxA, &llmrequestsv1.CreateProviderRequest{
		DisplayName: "Fake Local Claude ACP",
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Acp{
			Acp: &llmrequestsv1.AcpProviderConfig{
				EnvironmentId:          wsID.String(),
				Command:                "/bin/sh",
				Args:                   []string{scriptPath},
				DefaultConfigOverrides: map[string]string{"model": "claude-sonnet-4-5"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CreateProvider(ACP): %v", err)
	}
	provIDStr := created.GetProvider().GetId()

	// 2. ProbeAcpProvider discovers options and persists cached_config_options in PG.
	probed, err := cli.ProbeAcpProvider(ctxA, &llmrequestsv1.ProbeAcpProviderRequest{
		ProviderId: provIDStr,
	})
	if err != nil {
		t.Fatalf("ProbeAcpProvider: %v", err)
	}
	opts := probed.GetProvider().GetAcp().GetCachedConfigOptions()
	if len(opts) != 1 || opts[0].GetId() != "model" || opts[0].GetCurrentValue() != "claude-sonnet-4-5" {
		t.Fatalf("unexpected probed ACP options: %+v", opts)
	}
	catResp, err := cli.GetModelCatalog(ctxA, &llmrequestsv1.GetModelCatalogRequest{ProviderId: provIDStr})
	if err != nil || catResp.GetAcp().GetModelOption().GetId() != "model" {
		t.Fatalf("GetModelCatalog(ACP) = (%+v, %v)", catResp, err)
	}

	// 3. Execute AgentSession turns over ACP and verify streaming deltas, commits, resume, and prompt content.
	st := store.New()
	sessID := public.NewSessionID()
	provID, err := llm.ParseProviderID(provIDStr)
	if err != nil {
		t.Fatalf("ParseProviderID: %v", err)
	}
	var fence domain.SessionFence
	if txErr := rolePools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		sess, createErr := st.CreateSession(txCtx, tx, store.CreateSessionParams{
			ID:       sessID,
			TenantID: tenantID,
		})
		if createErr != nil {
			return createErr
		}
		if ownerErr := st.SetConversationOwner(txCtx, tx, tenantID, uuid.NewV7(), uuid.NewV7(), sessID); ownerErr != nil {
			return ownerErr
		}
		begun, beginErr := st.BeginTurn(txCtx, tx, store.BeginTurnParams{
			TenantID:          tenantID,
			SessionID:         sessID,
			ExpectedTurnClock: &sess.TurnClock,
		})
		if beginErr != nil {
			return beginErr
		}
		fence = begun.Fence()
		_, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessID,
			Fence:     fence,
			Commits: []store.CommitInput{
				{Payload: domain.LlmSettingsSnapshotPayload{
					ProviderID: provID,
					Protocol:   llm.ProtocolACP,
					Model:      "claude-sonnet-4-5",
					Cwd:        &domain.WorkspaceCwd{EnvironmentID: wsID.String(), Path: "."},
				}},
				{Payload: domain.UserMessagePayload{
					Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Hello ACP"}},
				}},
			},
		})
		return appErr
	}); txErr != nil {
		t.Fatalf("seed ACP session: %v", txErr)
	}

	turn, err := agentcore.NewTurn(domain.ProviderTurn{
		TenantID:     tenantID,
		SessionID:    sessID,
		Fence:        fence,
		SystemPrompt: "Be helpful.",
		ACPBridge:    bridge,
	}, rolePools.App, st, nil)
	if err != nil {
		t.Fatalf("NewTurn: %v", err)
	}
	provExec := &turnllm.Provider{Turn: turn}

	var streamedText, streamedReason strings.Builder
	idx, err := provExec.RequestLLM(ctx, func(_ int64, ev llm.StreamEvent) error {
		switch d := ev.(type) {
		case llm.TextDeltaEvent:
			streamedText.WriteString(d.Text)
		case llm.ReasoningDeltaEvent:
			streamedReason.WriteString(d.Text)
		}
		return nil
	})
	if err != nil || idx == 0 {
		t.Fatalf("RequestLLM(ACP turn 1) = (%d, %v)", idx, err)
	}
	if streamedText.String() != "ACP reply ok" || streamedReason.String() != "ACP thought" {
		t.Fatalf("unexpected ACP deltas: text=%q reason=%q", streamedText.String(), streamedReason.String())
	}

	// Verify ContinuationACPPayload was persisted in PG.
	var snap store.TurnSnapshotResult
	if readErr := rolePools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
		var snapErr error
		snap, snapErr = st.GetTurnSnapshot(rCtx, r, store.TurnSnapshotParams{
			TenantID: tenantID, SessionID: sessID, IncludeSettings: true, IncludeCompaction: true,
		})
		return snapErr
	}); readErr != nil {
		t.Fatalf("GetTurnSnapshot: %v", readErr)
	}
	cont, ok := snap.Continuation.Payload.(domain.ContinuationACPPayload)
	if !ok || cont.ExternalSessionID != "acp_ext_42" || cont.ProviderID != provID {
		t.Fatalf("expected persisted ContinuationACPPayload(acp_ext_42), got %+v", snap.Continuation.Payload)
	}
	lastPrompt := func(wantCount int) []string {
		t.Helper()
		lines := bridge.prompts()
		if len(lines) != wantCount {
			t.Fatalf("ACP prompt count = %d, want %d", len(lines), wantCount)
		}
		return decodeACPPromptParts(t, lines[wantCount-1])
	}
	// A fresh external session receives its instructions before the message.
	if got := lastPrompt(1); got[len(got)-1] != "Hello ACP" {
		t.Fatalf("first ACP prompt = %q, want it to end with %q", got, "Hello ACP")
	}

	// Append a process input and run a resumed turn to verify its text and origin reach the agent.
	const processExecutionID = "exec_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	if txErr := rolePools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessID,
			Fence:     fence,
			Commits: []store.CommitInput{
				{Payload: domain.ImEventPayload{
					Source: "execution", EventID: processExecutionID,
					Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "Process report"}},
				}},
			},
		})
		return appErr
	}); txErr != nil {
		t.Fatalf("append process input: %v", txErr)
	}
	turn.InvalidateCache()
	if _, turn2Err := provExec.RequestLLM(ctx, nil); turn2Err != nil {
		t.Fatalf("RequestLLM(ACP turn 2): %v", turn2Err)
	}
	wantProcess := `IndexEvent.Steer.ImEvent source="execution" event_id="` + processExecutionID + "\"\n\nProcess report"
	if got := lastPrompt(2); !slices.Equal(got, []string{wantProcess}) {
		t.Fatalf("process ACP prompt = %q, want %q", got, wantProcess)
	}

	// Append an attachment-only user message and verify the agent is told about the omitted file.
	if txErr := rolePools.App.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		_, appErr := st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID:  tenantID,
			SessionID: sessID,
			Fence:     fence,
			Commits: []store.CommitInput{
				{Payload: domain.UserMessagePayload{
					Parts: []domain.MessagePart{{
						Type: domain.MessagePartTypeFile, Name: "task.txt", MIMEType: "text/plain",
						URL: "data:text/plain;base64,SGVsbG8=",
					}},
				}},
			},
		})
		return appErr
	}); txErr != nil {
		t.Fatalf("append file-only message: %v", txErr)
	}
	turn.InvalidateCache()
	if _, turn3Err := provExec.RequestLLM(ctx, nil); turn3Err != nil {
		t.Fatalf("RequestLLM(ACP turn 3): %v", turn3Err)
	}
	if got := lastPrompt(3); !slices.Equal(got, []string{`[Omitted unsupported attachment "task.txt"]`}) {
		t.Fatalf("file-only ACP prompt = %q", got)
	}
	if resumedCount.Load() != 2 {
		t.Fatalf("expected two resumed ACP turns, got resumedCount=%d", resumedCount.Load())
	}
}

func decodeACPPromptParts(t *testing.T, line string) []string {
	t.Helper()
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Prompt []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"prompt"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("decode ACP prompt line: %v", err)
	}
	if msg.Method != "session/prompt" || len(msg.Params.Prompt) == 0 {
		t.Fatalf("unexpected ACP prompt line: %s", line)
	}
	parts := make([]string, len(msg.Params.Prompt))
	for i, part := range msg.Params.Prompt {
		parts[i] = part.Text
	}
	return parts
}

func withTestTenantAndActorHeader(ctx context.Context, tenantID, actorID uuid.UUID) context.Context {
	ctx, call := connect.NewClientContext(ctx)
	call.RequestHeader().Set("X-Test-Tenant-Id", tenantID.String())
	call.RequestHeader().Set("X-Test-Actor-Id", actorID.String())
	return ctx
}

func mountActorAwareProviderTestServer(t *testing.T, mod *agentsession.Module) (string, *http.Client) {
	t.Helper()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	mod.RegisterPublic(reg, router)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, _ := uuid.Parse(r.Header.Get("X-Test-Tenant-Id"))
		actorID, _ := uuid.Parse(r.Header.Get("X-Test-Actor-Id"))
		if actorID == uuid.Nil() {
			actorID = uuid.NewV7()
		}
		ctx := authctx.WithContext(r.Context(), authctx.AuthContext{
			Plane:       authctx.PlaneCustomer,
			TenantID:    tenantID,
			ActorID:     actorID,
			Permissions: []authctx.Permission{public.PermProvidersRead, public.PermProvidersWrite},
		})
		router.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, srv.Client()
}

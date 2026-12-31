package memohcli_test

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/server/bootstrap"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

const (
	actionActiveID  = "0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c01"
	actionParkedID  = "0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c02"
	actionLostID    = "0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c03"
	actionUnknownID = "0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c04"
	actionMessageID = "0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c05"
)

type sessionServer struct {
	agentsessionv1connect.UnimplementedAgentObservationServiceHandler
	agentsessionv1connect.UnimplementedAgentChatServiceHandler
	llmrequestsv1connect.UnimplementedLlmProviderServiceHandler
	received chan proto.Message
}

func (s sessionServer) GetProvider(_ context.Context, req *llmrequestsv1.GetProviderRequest) (*llmrequestsv1.GetProviderResponse, error) {
	s.received <- req
	switch req.GetProviderId() {
	case "llmp_1":
		return &llmrequestsv1.GetProviderResponse{
			Provider: &llmrequestsv1.LlmProvider{
				Id: "llmp_1",
				ProtocolConfig: &llmrequestsv1.LlmProvider_Responses{
					Responses: &llmrequestsv1.ResponsesProviderConfig{},
				},
			},
		}, nil
	case "llmp_2":
		return &llmrequestsv1.GetProviderResponse{
			Provider: &llmrequestsv1.LlmProvider{
				Id: "llmp_2",
				ProtocolConfig: &llmrequestsv1.LlmProvider_Acp{
					Acp: &llmrequestsv1.AcpProviderConfig{},
				},
			},
		}, nil
	case "llmp_empty":
		return &llmrequestsv1.GetProviderResponse{}, nil
	case "llmp_blank_id":
		return &llmrequestsv1.GetProviderResponse{
			Provider: &llmrequestsv1.LlmProvider{
				ProtocolConfig: &llmrequestsv1.LlmProvider_Acp{
					Acp: &llmrequestsv1.AcpProviderConfig{},
				},
			},
		}, nil
	case "llmp_wrong_id":
		return &llmrequestsv1.GetProviderResponse{
			Provider: &llmrequestsv1.LlmProvider{
				Id: "llmp_other",
				ProtocolConfig: &llmrequestsv1.LlmProvider_Acp{
					Acp: &llmrequestsv1.AcpProviderConfig{},
				},
			},
		}, nil
	case "llmp_denied":
		return nil, connect.NewError(connect.CodePermissionDenied, "permission denied")
	case "llmp_unimplemented":
		return nil, connect.NewError(connect.CodeUnimplemented, "provider lookup unimplemented")
	case "llmp_unavailable":
		return nil, connect.NewError(connect.CodeUnavailable, "provider lookup unavailable")
	default:
		return nil, connect.NewError(connect.CodeNotFound, "provider not found")
	}
}

func (s sessionServer) GetConversationState(_ context.Context, req *pb.GetConversationStateRequest) (*pb.GetConversationStateResponse, error) {
	s.received <- req
	st := &pb.ConversationState{RevertClock: 2, TurnClock: 5}
	switch req.GetConversationId() {
	case readID:
		st.ConversationId, st.Stage, st.Phase = readID, "await_pending", "parked"
		st.Settings = &pb.ObservedSettings{Model: "model-a"}
	case actionActiveID, actionLostID:
		st.ActiveMessageId = actionMessageID
	case actionUnknownID:
		return nil, connect.NewError(connect.CodeNotFound, "conversation not found")
	}
	return &pb.GetConversationStateResponse{State: st}, nil
}

func (s sessionServer) StopTurn(_ context.Context, req *pb.StopTurnRequest) (*pb.StopTurnResponse, error) {
	s.received <- req
	if req.GetConversationId() == actionLostID {
		return nil, connect.NewError(connect.CodeUnavailable, "connection lost")
	}
	return &pb.StopTurnResponse{}, nil
}

func (s sessionServer) SubmitControl(_ context.Context, req *pb.SubmitControlRequest) (*pb.SubmitControlResponse, error) {
	s.received <- req
	if req.GetInput().GetModel() == "unavailable" {
		return nil, connect.NewError(connect.CodeUnavailable, "connection lost")
	}
	res := &pb.SubmitControlResponse{ConversationId: req.GetConversationId(), MessageId: req.GetMessageId()}
	switch req.GetInput().GetModel() {
	case "with-session-id":
		res.SessionId = "asess_01jqq5keq0f00b72qj1z9ar44e"
	case "wrong-conversation":
		res.ConversationId = actionUnknownID
	case "wrong-message":
		res.MessageId = actionUnknownID
	case "missing-receipt":
		return &pb.SubmitControlResponse{}, nil
	}
	return res, nil
}

func TestSessionOpeningReceipt(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t)
	for _, tc := range []struct {
		command string
		want    map[string]string
	}{
		{"session new --model with-session-id --provider llmp_1 --message hi", map[string]string{
			"conversation_id": op.OpeningConversationID(actionMessageID).String(), "message_id": actionMessageID, "session_id": "asess_01jqq5keq0f00b72qj1z9ar44e",
		}},
		{"session spawn -a " + actionActiveID + " --model with-session-id --provider llmp_1 --message hi", map[string]string{
			"conversation_id": actionActiveID, "message_id": actionMessageID,
		}},
		{"session spawn -a " + actionActiveID + " --model wrong-message --provider llmp_1 --message hi", map[string]string{
			"conversation_id": actionActiveID, "message_id": actionUnknownID,
		}},
	} {
		for _, format := range []string{"json", "table"} {
			line := tc.command + " --message-id " + actionMessageID + " --output " + format
			code, out, diag, reqs := run(line)
			if code != 0 || len(reqs) != 1 {
				t.Fatalf("%s: exit %d, sent %v, diagnostic %s", line, code, reqs, diag)
			}
			if format == "json" {
				var got map[string]string
				if err := json.Unmarshal([]byte(out), &got); err != nil || !maps.Equal(got, tc.want) {
					t.Errorf("%s: receipt %s, decode=%v", line, out, err)
				}
				continue
			}
			table := strings.Join(strings.Fields(out), " ")
			if _, hasSession := tc.want["session_id"]; hasSession != strings.Contains(table, "session_id") {
				t.Errorf("%s: unexpected session ID visibility in %s", line, out)
			}
			for key, value := range tc.want {
				if !strings.Contains(table, key+" "+value) {
					t.Errorf("%s: expected %s=%s in %s", line, key, value, out)
				}
			}
		}
	}
}

// Use the server's catalog for help while recording business RPCs separately.
func sessionCatalog(t *testing.T) clikit.CatalogDiscoverer {
	t.Helper()
	return func(ctx context.Context, _ *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		cfg := bootstrap.DefaultAPIConfig()
		cfg.Env = "test"
		asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = asm.Close() })
		ctx = authctx.WithContext(ctx, authctx.AuthContext{
			Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession,
			ActorID: uuid.NewV7(), TenantID: uuid.NewV7(),
			Permissions: []authctx.Permission{iampub.PermTenantRead, sessionpub.PermChatUse},
		})
		catalog, err := asm.Site.GetCliCatalog(ctx, sitepub.CliCatalogRequest{Path: path})
		if err != nil {
			return clikit.DiscoveryResult{}, err
		}
		result := clikit.DiscoveryResult{State: clikit.DiscoveryStateOK}
		for _, entry := range catalog.Entries {
			result.Entries = append(result.Entries, clikit.DiscoveredEntry{
				Path: entry.Path, Group: entry.Group, Kind: string(entry.Kind),
				Summary: entry.Summary, Forms: entry.Forms, Detail: entry.Detail,
			})
		}
		return result, nil
	}
}

// newSessionCLI runs one command line and returns its exit code, both outputs and the requests it sent.
func newSessionCLI(t *testing.T, flags ...string) func(line string) (int, string, string, []proto.Message) {
	t.Helper()
	server := sessionServer{received: make(chan proto.Message, 8)}
	cs := connect.NewServer()
	agentsessionv1connect.RegisterAgentObservationServiceHandler(cs, server)
	agentsessionv1connect.RegisterAgentChatServiceHandler(cs, server)
	llmrequestsv1connect.RegisterLlmProviderServiceHandler(cs, server)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	base := append([]string{"--server", srv.URL, "--token", "mc_pat_test", "--team", "tnt_1"}, flags...)
	return func(line string) (int, string, string, []proto.Message) {
		app := memohcli.NewApp(memohcli.WithCatalogDiscoverer(sessionCatalog(t)))
		var out, diag bytes.Buffer
		app.Stdout, app.Stderr = &out, &diag
		app.Getenv = func(key string) string {
			if key == "XDG_CONFIG_HOME" {
				return dir
			}
			return ""
		}
		code := app.Run(t.Context(), slices.Concat(base, strings.Split(line, " ")))
		var reqs []proto.Message
		for len(server.received) > 0 {
			reqs = append(reqs, <-server.received)
		}
		return code, out.String(), diag.String(), reqs
	}
}

func TestSessionNewStartsGeneratedConversation(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t)
	path := filepath.Join(t.TempDir(), "opening.txt")
	if err := os.WriteFile(path, []byte("from file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const settings = " --model m --reasoning-effort low --service-tier priority --workspace wks_1 --workdir src"
	full := &pb.ChatInput{
		Text: "hi", ProviderId: "llmp_1", Model: "m", ReasoningEffort: new("low"), ServiceTier: new("priority"),
		WorkspaceId: new("wks_1"), WorkingDirectory: new("src"),
	}
	seen := map[string]bool{}
	for _, tc := range []struct {
		line         string
		conversation string
		message      string
		input        *pb.ChatInput
	}{
		{line: "session new --provider llmp_1 --message hi", input: &pb.ChatInput{Text: "hi", ProviderId: "llmp_1"}},
		{line: "session new --provider llmp_1 --message hi", input: &pb.ChatInput{Text: "hi", ProviderId: "llmp_1"}},
		{line: "session new --provider llmp_1 --file " + path, input: &pb.ChatInput{Text: "from file\n", ProviderId: "llmp_1"}},
		{line: "session new --acp-client llmp_2 --acp-config mode=plan --acp-config a=b=c --message hi", input: &pb.ChatInput{
			Text: "hi", ProviderId: "llmp_2", RequireAcp: true, AcpConfigOverrides: map[string]string{"mode": "plan", "a": "b=c"},
		}},
		{line: "session new --provider llmp_1 --message hi --message-id " + actionMessageID + settings, message: actionMessageID, input: full},
		{line: "session spawn --provider llmp_1 --message hi", input: &pb.ChatInput{Text: "hi", ProviderId: "llmp_1"}},
		{line: "session spawn --acp-client llmp_2 --message hi", input: &pb.ChatInput{Text: "hi", ProviderId: "llmp_2"}},
		{line: "session spawn --provider llmp_1 --message hi --message-id " + actionMessageID + settings, message: actionMessageID, input: full},
		{
			line:         "session spawn -a " + actionActiveID + " --provider llmp_1 --message hi --message-id " + actionMessageID + settings,
			conversation: actionActiveID, message: actionMessageID, input: full,
		},
	} {
		code, out, diag, got := run(tc.line + " --output json")
		wantCount := 1
		if tc.input.GetRequireAcp() {
			wantCount = 2
		}
		if code != 0 || len(got) != wantCount {
			t.Fatalf("%s: exit %d, sent %v\nstdout=%s\nstderr=%s", tc.line, code, got, out, diag)
		}
		submitIdx := 0
		if tc.input.GetRequireAcp() {
			wantLookup := &llmrequestsv1.GetProviderRequest{ProviderId: tc.input.GetProviderId()}
			if !proto.Equal(got[0], wantLookup) {
				t.Fatalf("%s: preflight sent %v, want %v", tc.line, got[0], wantLookup)
			}
			submitIdx = 1
		}
		req, ok := got[submitIdx].(*pb.SubmitControlRequest)
		if !ok {
			t.Fatalf("%s: sent %T", tc.line, got[submitIdx])
		}
		want := &pb.SubmitControlRequest{
			ConversationId: tc.conversation, MessageId: tc.message, Action: &pb.SubmitControlRequest_Input{Input: tc.input},
		}
		if tc.conversation == "" {
			want.ConversationId = generatedID(t, req.GetConversationId(), seen)
		}
		if tc.message == "" {
			want.MessageId = generatedID(t, req.GetMessageId(), seen)
		}
		if !proto.Equal(req, want) {
			t.Errorf("%s: sent %v, want %v", tc.line, req, want)
		}
		var receipt map[string]string
		if err := json.Unmarshal([]byte(out), &receipt); err != nil {
			t.Fatalf("%s: %v in %s", tc.line, err, out)
		}
		if len(receipt) != 2 || receipt["conversation_id"] != req.GetConversationId() || receipt["message_id"] != req.GetMessageId() ||
			strings.HasPrefix(tc.line, "session new ") && receipt["conversation_id"] != op.OpeningConversationID(req.GetMessageId()).String() {
			t.Errorf("%s: receipt %v", tc.line, receipt)
		}
	}
}

// generatedID returns id after checking that it is a UUIDv7 not used by an earlier request.
func generatedID(t *testing.T, id string, seen map[string]bool) string {
	t.Helper()
	parsed, err := uuid.Parse(id)
	if err != nil || parsed[6]>>4 != 7 || seen[id] {
		t.Errorf("expected a fresh UUIDv7, got %q", id)
	}
	seen[id] = true
	return id
}

func TestSessionStopTargetsObservedTurn(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t)
	state := func(id string) proto.Message { return &pb.GetConversationStateRequest{ConversationId: id} }
	parked := &pb.SessionTurnTarget{RevertClock: 2, TurnClock: 5}
	for _, tc := range []struct {
		line string
		exit int
		want []proto.Message
	}{
		{"session stop " + actionActiveID, 0, []proto.Message{
			state(actionActiveID), &pb.StopTurnRequest{ConversationId: actionActiveID, MessageId: actionMessageID},
		}},
		{"session stop " + actionParkedID, 0, []proto.Message{
			state(actionParkedID), &pb.StopTurnRequest{ConversationId: actionParkedID, TargetTurn: parked},
		}},
		{"agent stop --agent " + actionActiveID, 0, []proto.Message{
			state(actionActiveID), &pb.StopTurnRequest{ConversationId: actionActiveID, MessageId: actionMessageID},
		}},
		{"agent stop -a " + actionParkedID + " --failure-message broken", 0, []proto.Message{
			state(actionParkedID), &pb.StopTurnRequest{ConversationId: actionParkedID, TargetTurn: parked, FailureMessage: new("broken")},
		}},
		{"agent stop --agent " + actionParkedID + " --message-id " + actionMessageID, 0, []proto.Message{
			&pb.StopTurnRequest{ConversationId: actionParkedID, MessageId: actionMessageID},
		}},
		// Neither a failed lookup nor a lost response sends another stop.
		{"session stop " + actionUnknownID, clikit.ExitDataErr, []proto.Message{state(actionUnknownID)}},
		{"session stop " + actionLostID, clikit.ExitUnavailable, []proto.Message{
			state(actionLostID), &pb.StopTurnRequest{ConversationId: actionLostID, MessageId: actionMessageID},
		}},
	} {
		code, out, diag, got := run(tc.line + " --output table")
		if code != tc.exit || !slices.EqualFunc(got, tc.want, proto.Equal) {
			t.Errorf("%s: exit %d, sent %v\nstdout=%s\nstderr=%s", tc.line, code, got, out, diag)
		}
		if requested := strings.Contains(out, "Stop requested for conversation "); requested != (tc.exit == 0) {
			t.Errorf("%s: exit %d with stdout=%s", tc.line, code, out)
		}
	}
}

func TestSessionNewDoesNotResubmit(t *testing.T) {
	t.Parallel()
	for _, format := range []string{"table", "json"} {
		run := newSessionCLI(t, "--output", format)
		code, out, diag, got := run("session new --provider llmp_1 --model unavailable --message private-input")
		if code != clikit.ExitUnavailable || out != "" || len(got) != 1 || strings.Contains(diag, "private-input") {
			t.Fatalf("exit %d, sent %v, stdout=%s, stderr=%s", code, got, out, diag)
		}
		hint := diag
		if format == "json" {
			var doc map[string]clikit.ErrorReport
			if err := json.Unmarshal([]byte(diag), &doc); err != nil || doc["error"].Code != "unavailable" ||
				doc["error"].ExitCode != code || doc["error"].Message != "connection lost" {
				t.Fatalf("wrong JSON error: %s", diag)
			}
			hint = doc["error"].Hint
		} else if !strings.Contains(diag, "[unavailable]") {
			t.Errorf("wrong RPC error: %s", diag)
		}
		req, ok := got[0].(*pb.SubmitControlRequest)
		if !ok || !strings.Contains(hint, "message_id="+req.GetMessageId()) || !strings.Contains(hint, "conversation_id="+req.GetConversationId()) {
			t.Fatalf("missing retry identity for %v in %s", got, diag)
		}
	}
}

func TestSessionActionsRejectInvalidInput(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t)
	const start = "session new --provider llmp_1 --message hi"
	for _, line := range []string{
		start + " --message-id",
		start + " --message-id=",
		start + " --message-id private-input",
		start + " --message-id 00000000-0000-0000-0000-000000000000",
		start + " --message-id " + actionMessageID[1:],
		start + " --agent " + actionActiveID,
		start + " -a " + actionActiveID,
		start + " " + actionActiveID,
		start + " --parent " + actionActiveID,
		start + " --expected-turn-clock 1",
		start + " --acp-client llmp_2",
		start + " --acp-client=",
		start + " --acp-config plan",
		start + " --file opening.txt",
		"session new --message hi",
		"session new --provider llmp_1",
		"session new --provider llmp_1 --message ",
		"session stop",
		// The trailing space passes an empty argument.
		"session stop ",
		"session stop self",
		"session stop asess_01jqq5keq0f00b72qj1z9ar44e",
		"session stop " + actionActiveID[1:],
		"session stop 00000000-0000-0000-0000-000000000000",
		"session stop " + actionActiveID + " " + actionParkedID,
		"session stop --agent " + actionActiveID,
		"session stop " + actionActiveID + " --agent " + actionParkedID,
		"session stop " + actionActiveID + " --message-id " + actionMessageID,
		"session stop " + actionActiveID + " --failure-message broken",
		"session stop " + actionActiveID + " --message broken",
	} {
		if code, out, diag, got := run(line); code != clikit.ExitUsage || out != "" || len(got) != 0 || strings.Contains(diag, "private-input") {
			t.Errorf("%q: exit %d, sent %v\nstdout=%s\nstderr=%s", line, code, got, out, diag)
		}
	}
}

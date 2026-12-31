package memohcli_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestSessionNewRejectsUnrelatedReceipts(t *testing.T) {
	t.Parallel()
	conv := op.OpeningConversationID(actionMessageID).String()
	for _, format := range []string{"table", "json"} {
		run := newSessionCLI(t, "--output", format)
		for _, model := range []string{"wrong-conversation", "wrong-message", "missing-receipt"} {
			line := "session new --message-id " + actionMessageID + " --message private-input --provider llmp_1 --model " + model
			code, out, diag, sent := run(line)
			if code != clikit.ExitUnavailable || out != "" || len(sent) != 1 ||
				strings.Contains(diag, "private-input") || strings.Contains(diag, actionUnknownID) {
				t.Fatalf("%s: exit %d, sent %v, stdout=%s, stderr=%s", model, code, sent, out, diag)
			}
			hint := diag
			if format == "json" {
				var doc map[string]clikit.ErrorReport
				if err := json.Unmarshal([]byte(diag), &doc); err != nil || doc["error"].ExitCode != code || doc["error"].Code != "data_loss" {
					t.Fatalf("%s: malformed JSON diagnostic: %s", model, diag)
				}
				hint = doc["error"].Hint
			}
			if !strings.Contains(diag, "outcome unknown") || !strings.Contains(hint, "conversation_id="+conv) || !strings.Contains(hint, "message_id="+actionMessageID) {
				t.Errorf("%s: expected the original opening IDs in %s", model, diag)
			}
		}
	}
}

func TestSessionNewRetryAfterLostReceipt(t *testing.T) {
	t.Parallel()
	const line = "session new --model unavailable --provider llmp_1 --message "
	submit := func(args string) *pb.SubmitControlRequest {
		t.Helper()
		code, out, diag, sent := newSessionCLI(t)(line + args)
		if code != clikit.ExitUnavailable || out != "" || len(sent) != 1 {
			t.Fatalf("exit %d, sent %v, stdout=%s, stderr=%s", code, sent, out, diag)
		}
		req, ok := sent[0].(*pb.SubmitControlRequest)
		if !ok {
			t.Fatalf("unexpected RPC %T", sent[0])
		}
		if !strings.Contains(diag, "message_id="+req.GetMessageId()) || !strings.Contains(diag, "conversation_id="+req.GetConversationId()) {
			t.Fatalf("missing retry identity for %v in %s", req, diag)
		}
		return req
	}
	first := submit("original")
	retry := submit("original --message-id " + strings.ToUpper(first.GetMessageId()))
	if !proto.Equal(first, retry) {
		t.Fatalf("explicit retry changed the submission: %v vs %v", first, retry)
	}
	changed := submit("changed --message-id " + first.GetMessageId())
	if changed.GetConversationId() != first.GetConversationId() || changed.GetInput().GetText() != "changed" || changed.GetExpectedTurnClock() != 0 {
		t.Fatalf("changed payload bypassed the original opening fence: %v", changed)
	}
}

func TestSessionNewACPRequirement(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t)
	conv := op.OpeningConversationID(actionMessageID).String()
	code, out, diag, sent := run("session new --help")
	if code != 0 || diag != "" || len(sent) != 0 || !strings.Contains(out, "--acp-client") || !strings.Contains(out, "Require an ACP provider") {
		t.Fatalf("help: exit %d, stdout=%s, stderr=%s", code, out, diag)
	}
	// A server that only returns the two matching opening IDs succeeds after preflight.
	code, out, diag, sent = run("session new --acp-client llmp_2 --message hi --message-id " + actionMessageID + " --output json")
	if code != 0 || diag != "" || len(sent) != 2 {
		t.Fatalf("old server receipt: exit %d, sent %v, stdout=%s, stderr=%s", code, sent, out, diag)
	}
	if !proto.Equal(sent[0], &llmrequestsv1.GetProviderRequest{ProviderId: "llmp_2"}) {
		t.Fatalf("expected GetProvider first, got %v", sent[0])
	}
	req, ok := sent[1].(*pb.SubmitControlRequest)
	if !ok || req.GetInput().GetProviderId() != "llmp_2" || !req.GetInput().GetRequireAcp() {
		t.Fatalf("unexpected SubmitControl after preflight: %v", sent[1])
	}
	var receipt map[string]string
	if err := json.Unmarshal([]byte(out), &receipt); err != nil || len(receipt) != 2 ||
		receipt["conversation_id"] != conv || receipt["message_id"] != actionMessageID {
		t.Fatalf("unexpected two-ID receipt: %s, err=%v", out, err)
	}
	// Legacy session spawn skips preflight even for a non-ACP provider.
	code, out, diag, sent = run("session spawn --acp-client llmp_1 --message hi --output json")
	if code != 0 || diag != "" || len(sent) != 1 {
		t.Fatalf("legacy spawn --acp-client: exit %d, sent %v, stdout=%s, stderr=%s", code, sent, out, diag)
	}
	if spawnReq, isSubmit := sent[0].(*pb.SubmitControlRequest); !isSubmit || spawnReq.GetInput().GetProviderId() != "llmp_1" || spawnReq.GetInput().GetRequireAcp() {
		t.Fatalf("legacy spawn altered selector behavior: %v", sent[0])
	}
	const suffix = " llmp_2 --message private-input --model unavailable --message-id " + actionMessageID
	for _, flag := range []string{"--provider", "--acp-client"} {
		code, out, diag, sent = run("session new " + flag + suffix)
		wantCount := 1
		if flag == "--acp-client" {
			wantCount = 2
		}
		if code != clikit.ExitUnavailable || out != "" || len(sent) != wantCount || strings.Contains(diag, "private-input") ||
			!strings.Contains(diag, "message_id="+actionMessageID) || !strings.Contains(diag, "conversation_id="+conv) {
			t.Fatalf("%s lost reply: exit %d, sent %v, stdout=%s, stderr=%s", flag, code, sent, out, diag)
		}
		submitIdx := 0
		if flag == "--acp-client" {
			if !proto.Equal(sent[0], &llmrequestsv1.GetProviderRequest{ProviderId: "llmp_2"}) {
				t.Fatalf("%s missing GetProvider preflight: %v", flag, sent)
			}
			submitIdx = 1
		}
		req, ok = sent[submitIdx].(*pb.SubmitControlRequest)
		if !ok || req.GetInput().GetProviderId() != "llmp_2" || req.GetInput().GetRequireAcp() != (flag == "--acp-client") {
			t.Fatalf("%s lost its protocol requirement: %v", flag, sent)
		}
	}
}

func TestSessionNewACPPreflightRejectsBeforeSubmit(t *testing.T) {
	t.Parallel()
	conv := op.OpeningConversationID(actionMessageID).String()
	cases := []struct {
		name       string
		providerID string
		wantExit   int
		wantCode   string
	}{
		{name: "non-ACP HTTP provider", providerID: "llmp_1", wantExit: clikit.ExitDataErr, wantCode: "invalid_argument"},
		{name: "empty response", providerID: "llmp_empty", wantExit: clikit.ExitUnavailable, wantCode: "data_loss"},
		{name: "blank provider ID", providerID: "llmp_blank_id", wantExit: clikit.ExitUnavailable, wantCode: "data_loss"},
		{name: "mismatched provider ID", providerID: "llmp_wrong_id", wantExit: clikit.ExitUnavailable, wantCode: "data_loss"},
		{name: "missing provider", providerID: "llmp_missing", wantExit: clikit.ExitDataErr, wantCode: "not_found"},
		{name: "permission denied", providerID: "llmp_denied", wantExit: clikit.ExitNoPerm, wantCode: "permission_denied"},
		{name: "unimplemented lookup", providerID: "llmp_unimplemented", wantExit: clikit.ExitUnavailable, wantCode: "unimplemented"},
		{name: "lookup failure", providerID: "llmp_unavailable", wantExit: clikit.ExitUnavailable, wantCode: "unavailable"},
	}
	for _, format := range []string{"table", "json"} {
		run := newSessionCLI(t, "--output", format)
		for _, tc := range cases {
			line := "session new --acp-client " + tc.providerID + " --message private-input --message-id " + actionMessageID
			code, out, diag, sent := run(line)
			if code != tc.wantExit || out != "" || len(sent) != 1 {
				t.Fatalf("%s (%s): exit %d (want %d), sent %v, stdout=%s, stderr=%s", tc.name, format, code, tc.wantExit, sent, out, diag)
			}
			if !proto.Equal(sent[0], &llmrequestsv1.GetProviderRequest{ProviderId: tc.providerID}) {
				t.Fatalf("%s (%s): unexpected RPC %v", tc.name, format, sent)
			}
			if strings.Contains(diag, "private-input") || strings.Contains(diag, "llmp_other") ||
				strings.Contains(diag, "Check the outcome") || strings.Contains(diag, actionMessageID) || strings.Contains(diag, conv) {
				t.Fatalf("%s (%s): leaked input or unknown-write hint in %s", tc.name, format, diag)
			}
			if format == "json" {
				var doc map[string]clikit.ErrorReport
				if err := json.Unmarshal([]byte(diag), &doc); err != nil || doc["error"].ExitCode != tc.wantExit ||
					doc["error"].Code != tc.wantCode || doc["error"].Hint != "" {
					t.Fatalf("%s: unexpected JSON error: %s, err=%v", tc.name, diag, err)
				}
			}
		}
	}
}

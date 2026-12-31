package memohcli_test

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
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
	code, out, diag, sent := run("session new --help")
	if code != 0 || diag != "" || len(sent) != 0 || !strings.Contains(out, "--acp-client") || !strings.Contains(out, "Require an ACP provider") {
		t.Fatalf("help: exit %d, stdout=%s, stderr=%s", code, out, diag)
	}
	const suffix = " llmp_1 --message private-input --model unavailable --message-id " + actionMessageID
	for _, flag := range []string{"--provider", "--acp-client"} {
		code, out, diag, sent = run("session new " + flag + suffix)
		if code != clikit.ExitUnavailable || out != "" || len(sent) != 1 || strings.Contains(diag, "private-input") ||
			!strings.Contains(diag, "message_id="+actionMessageID) || !strings.Contains(diag, "conversation_id="+op.OpeningConversationID(actionMessageID).String()) {
			t.Fatalf("%s lost reply: exit %d, sent %v, stdout=%s, stderr=%s", flag, code, sent, out, diag)
		}
		req, ok := sent[0].(*pb.SubmitControlRequest)
		if !ok || req.GetInput().GetProviderId() != "llmp_1" || req.GetInput().GetRequireAcp() != (flag == "--acp-client") {
			t.Fatalf("%s lost its protocol requirement: %v", flag, sent)
		}
	}
}

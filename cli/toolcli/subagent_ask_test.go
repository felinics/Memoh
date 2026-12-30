package toolcli

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestManagedAskParentChildWorkflow(t *testing.T) {
	t.Parallel()
	caller := Caller{
		TenantID:       uuid.NewV7(),
		WorkspaceID:    uuid.NewV7(),
		ExecutionID:    uuid.NewV7(),
		PrincipalID:    uuid.NewV7(),
		Origin:         "agent",
		AgentSessionID: "asess_01jqq5keq0f00b72qj1z9ar44e",
	}
	caller.MemberID = caller.PrincipalID
	childConv := uuid.NewV7().String()

	var seen []op.ManagedAskRequest
	invoke := func(_ context.Context, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
		seen = append(seen, req)
		switch req.Action {
		case "list":
			rev := int64(2)
			return op.ManagedAskResult{
				RevertClock: 1,
				ChildAsks: []op.ManagedAskItem{{
					AskID:          7,
					Status:         "pending",
					ConversationID: childConv,
					ChildName:      "worker-a",
					RevertClock:    &rev,
				}},
			}, nil
		case "get":
			return op.ManagedAskResult{
				RevertClock: 2,
				Items: []op.ManagedAskItem{{
					AskID:          req.AskID,
					Status:         "pending",
					ConversationID: childConv,
				}},
			}, nil
		case "answer":
			return op.ManagedAskResult{
				RevertClock:       2,
				ConversationID:    childConv,
				AnsweredMessageID: req.MessageID,
				Admission: &op.ManagedAskAdmission{
					MessageID:       req.MessageID,
					ConversationID:  childConv,
					AskID:           req.AskID,
					RevertClock:     2,
					ResolvedEventID: "ask:asess_01jqq5keq0f00b72qj1z9ar44e:2:7:answered",
				},
			}, nil
		default:
			t.Fatalf("unexpected action %q", req.Action)
			return op.ManagedAskResult{}, nil
		}
	}

	res := RunWithAsk(t.Context(), caller, []string{"ask", "list"}, nil, invoke)
	if res.ExitCode != 0 {
		t.Fatalf("ask list failed: code=%d stderr=%q", res.ExitCode, res.Stderr)
	}
	var listOut struct {
		ChildAsks []askItem `json:"child_asks"`
	}
	if err := json.Unmarshal(res.Stdout, &listOut); err != nil || len(listOut.ChildAsks) != 1 || listOut.ChildAsks[0].ConversationID != childConv || listOut.ChildAsks[0].AskID != "7" {
		t.Fatalf("unexpected ask list output: %s (%v)", res.Stdout, err)
	}

	res = RunWithAsk(t.Context(), caller, []string{"ask", "get", childConv + ":7"}, nil, invoke)
	if res.ExitCode != 0 || seen[len(seen)-1].Target != childConv || seen[len(seen)-1].AskID != 7 {
		t.Fatalf("ask get child failed: code=%d req=%+v", res.ExitCode, seen[len(seen)-1])
	}

	ansJSON := `{"answers":{"q1":{"answers":["Yes"],"user_note":"ship it"}}}`
	msgID := uuid.NewV7().String()
	res = RunWithAsk(t.Context(), caller, []string{"ask", "answer", childConv + ":7", "--message-id", msgID, "--json", ansJSON, "--expected-revert-clock", "2"}, nil, invoke)
	if res.ExitCode != 0 {
		t.Fatalf("ask answer failed: code=%d stderr=%q", res.ExitCode, res.Stderr)
	}
	var ansOut struct {
		Status          string `json:"status"`
		ConversationID  string `json:"conversation_id"`
		AskID           string `json:"ask_id"`
		MessageID       string `json:"message_id"`
		ResolvedEventID string `json:"resolved_event_id"`
		RevertClock     int64  `json:"revert_clock"`
	}
	if err := json.Unmarshal(res.Stdout, &ansOut); err != nil {
		t.Fatalf("unmarshal ask answer output: %s (%v)", res.Stdout, err)
	}
	if ansOut.Status != "admitted" || ansOut.ConversationID != childConv || ansOut.AskID != "7" ||
		ansOut.MessageID != msgID || ansOut.RevertClock != 2 ||
		ansOut.ResolvedEventID != "ask:asess_01jqq5keq0f00b72qj1z9ar44e:2:7:answered" {
		t.Fatalf("unexpected ask answer output: %+v", ansOut)
	}
	last := seen[len(seen)-1]
	if last.Action != "answer" || last.Target != childConv || last.AskID != 7 || last.MessageID != msgID || last.ExpectedRevertClock == nil || *last.ExpectedRevertClock != 2 {
		t.Fatalf("unexpected answer request: %+v", last)
	}
	if last.Response == nil || len(last.Response.Answers["q1"].Answers) != 1 || last.Response.Answers["q1"].Answers[0] != "Yes" {
		t.Fatalf("unexpected parsed response: %+v", last.Response)
	}

	// Reject a forged answered item without an admission receipt.
	forged := RunWithAsk(t.Context(), caller, []string{"ask", "answer", childConv + ":7", "--json", ansJSON}, nil, func(_ context.Context, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
		return op.ManagedAskResult{
			RevertClock:       2,
			ConversationID:    childConv,
			AnsweredMessageID: req.MessageID,
			Items:             []op.ManagedAskItem{{AskID: 7, Status: "answered"}},
		}, nil
	})
	if forged.ExitCode != exitUnavailable || !strings.Contains(string(forged.Stderr), "Ask outcome unknown.") || len(forged.Stdout) != 0 {
		t.Fatalf("forged answer receipt should fail closed: %+v", forged)
	}
}

package agent

import (
	"cmp"
	"context"

	v1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/readbody"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const flagBody = "body"

func runBody(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	cursor, err := readbody.Parse(inv.String(flagBody))
	if err != nil || inv.Bool("count") || inv.FlagSet("from") || inv.FlagSet("to") || inv.FlagSet("types") || inv.FlagSet("first") || inv.FlagSet("last") {
		return clikit.Usagef("pass a commit index or next_body without history range options")
	}
	rng := buildConversationRange(inv)
	rng.AfterCommitIndex, rng.UpToCommitIndex = cursor.Commit-1, &cursor.Commit
	if cursor.Revision != nil {
		if rng.ExpectedRevertClock != nil && rng.GetExpectedRevertClock() != *cursor.Revision {
			return clikit.Usagef("body revision does not match --revert-clock")
		}
		rng.ExpectedRevertClock = cursor.Revision
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	client := agentsessionv1connect.NewAgentObservationServiceClient(rpc.Conn())
	res, err := client.GetConversationHistory(ctx, &v1.GetConversationHistoryRequest{Range: rng, PageSize: 1})
	if err != nil {
		return err
	}
	chunk, err := cursor.Read(rng.GetConversationId(), res.GetRevertClock(), historyBodies(res.GetItems()))
	if err != nil {
		return clikit.Usagef("body is unavailable at this position")
	}
	return inv.Print(clikit.Result{Data: chunk})
}

func historyBodies(items []*v1.ConversationRecord) []readbody.Part {
	var parts []readbody.Part
	for _, item := range items {
		m := item.GetMessage()
		text := cmp.Or(m.GetUser().GetText(), m.GetCommentary(), m.GetFinalText(), m.GetProgress(), m.GetFailureNotice())
		field := "text"
		if m.GetReasoningText() != "" {
			field, text = "reasoning", m.GetReasoningText()
		}
		if text != "" {
			parts = append(parts, readbody.Part{Index: item.GetPos().GetPartIndex(), Field: field, Text: text})
		}
	}
	return parts
}

package memohcli_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
)

const readID = "0197a3a0-7c1e-7a53-9d5e-3f1f5a6b7c8d"

func (s sessionServer) ListConversations(_ context.Context, req *pb.ListConversationsRequest) (*pb.ListConversationsResponse, error) {
	s.received <- req
	res := &pb.ListConversationsResponse{Items: []*pb.ConversationSummary{{ConversationId: "page-" + req.GetPageToken()}}}
	if req.GetPageToken() == "" {
		res.NextPageToken = "next"
	}
	return res, nil
}

func (s sessionServer) GetConversationHistory(_ context.Context, req *pb.GetConversationHistoryRequest) (*pb.GetConversationHistoryResponse, error) {
	s.received <- req
	return &pb.GetConversationHistoryResponse{}, nil
}

func (s sessionServer) CountConversationHistory(_ context.Context, req *pb.CountConversationHistoryRequest) (*pb.CountConversationHistoryResponse, error) {
	s.received <- req
	return &pb.CountConversationHistoryResponse{Count: 7}, nil
}

func TestSessionReadCommands(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t, "--output", "table")
	state := &pb.GetConversationStateRequest{ConversationId: readID}
	children := &pb.ListConversationsRequest{ParentConversationId: new(readID)}
	rng := &pb.ConversationRange{
		ConversationId: readID, CommitTypes: []string{"input", "output"}, AfterCommitIndex: 2,
		UpToCommitIndex: new(int64(9)), ExpectedRevertClock: new(int64(0)),
	}
	const filters = " --types input,output --from 3 --to 9 --revert-clock 0"
	for _, tc := range []struct {
		line string
		out  string
		want []proto.Message
	}{
		{"session status " + readID, "stage await_pending phase parked", []proto.Message{state}},
		{"agent status --agent " + readID, "outcome", []proto.Message{state}},
		{"session config get " + readID, "model-a", []proto.Message{state}},
		{"agent config get -a " + readID, "model-a", []proto.Message{state}},
		{"session history " + readID + filters + " --first 5", "", []proto.Message{&pb.GetConversationHistoryRequest{Range: rng, PageSize: 5}}},
		{"session history --last 5 " + readID + filters, "", []proto.Message{&pb.GetConversationHistoryRequest{Range: rng, PageSize: 5, FromEnd: true}}},
		{"session history " + readID + filters + " --count", "7", []proto.Message{&pb.CountConversationHistoryRequest{Range: rng}}},
		{"agent read --agent " + readID + filters + " --last 5", "", []proto.Message{&pb.GetConversationHistoryRequest{Range: rng, PageSize: 5, FromEnd: true}}},
		{"session list", "page-", []proto.Message{&pb.ListConversationsRequest{}}},
		{"session list --parent " + readID, "page-", []proto.Message{children}},
		{"session list --parent-conversation-id " + readID, "page-", []proto.Message{children}},
		{`session list --data {"parentConversationId":"` + readID + `"}`, "page-", []proto.Message{children}},
		{"session list --all --include-archived --page-size 1 --parent " + readID, "page-next", []proto.Message{
			&pb.ListConversationsRequest{ParentConversationId: new(readID), IncludeArchived: true, PageSize: 1},
			&pb.ListConversationsRequest{ParentConversationId: new(readID), IncludeArchived: true, PageSize: 1, PageToken: "next"},
		}},
		{"agent list --parent " + readID, "page-", []proto.Message{children}},
	} {
		code, out, diag, got := run(tc.line)
		out = strings.Join(strings.Fields(out), " ")
		if code != 0 || !strings.Contains(out, tc.out) || !slices.EqualFunc(got, tc.want, proto.Equal) {
			t.Errorf("%s: exit %d, sent %v\nstdout=%s\nstderr=%s", tc.line, code, got, out, diag)
		}
		if strings.HasPrefix(tc.line, "agent status") && (strings.Contains(out, "stage") || strings.Contains(out, "phase")) {
			t.Errorf("agent status changed its released output: %s", out)
		}
	}
}

func TestSessionReadCommandsRejectInvalidTargets(t *testing.T) {
	t.Parallel()
	run := newSessionCLI(t, "--output", "table")
	reject := func(line string) {
		if code, out, diag, got := run(line); code != clikit.ExitUsage || len(got) != 0 {
			t.Errorf("%q: exit %d, sent %v\nstdout=%s\nstderr=%s", line, code, got, out, diag)
		}
	}
	for _, line := range []string{
		"session history " + readID + " --first 1 --last 1",
		"session list --parent " + readID + " --parent-conversation-id " + readID,
		"session list --parent " + readID + ` --data {"parentConversationId":"` + readID + `"}`,
		"session list --parent",
		"agent status",
		"agent status " + readID,
	} {
		reject(line)
	}
	for _, command := range []string{"session status", "session history", "session config get"} {
		reject(command)
		reject(command + " --agent " + readID)
		reject(command + " " + readID + " " + readID)
	}
	for _, command := range []string{"session status ", "session history ", "session config get ", "session list --parent "} {
		// The trailing space passes an empty argument.
		for _, target := range []string{"", "self", "asess_01jqq5keq0f00b72qj1z9ar44e", readID[1:], "00000000-0000-0000-0000-000000000000"} {
			reject(command + target)
		}
	}
}

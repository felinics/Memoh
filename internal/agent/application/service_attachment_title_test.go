package application

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"

	sdk "github.com/felinics/twilight/sdk"

	"github.com/felinics/memoh/internal/accounts"
	session "github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	dbstore "github.com/felinics/memoh/internal/db/store"
)

type attachmentTitleSessions struct {
	fakeBackgroundSessionService
	thread  session.Thread
	updates []string
}

func (s *attachmentTitleSessions) Get(context.Context, string) (session.Thread, error) {
	return s.thread, nil
}

func (s *attachmentTitleSessions) UpdateTitleIfUnchanged(_ context.Context, _ string, expected, title string) (bool, error) {
	if expected != s.thread.Title {
		return false, nil
	}
	s.thread.Title = title
	s.updates = append(s.updates, title)
	return true, nil
}

func TestAttachmentReplyTitle(t *testing.T) {
	owner, err := db.ParseUUID("22222222-2222-2222-2222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		kind     string
		caption  string
		existing string
		acp      bool
		skip     bool
		want     string
	}{
		{name: "image", kind: "image", want: "季度财报"},
		{name: "file", kind: "file", caption: "  ", want: "季度财报"},
		{name: "audio", kind: "audio", want: "季度财报"},
		{name: "caption already triggers normal job", kind: "image", caption: "what is this?"},
		{name: "no attachments"},
		{name: "already titled", kind: "file", existing: "My report"},
		{name: "acp placeholder without title model", kind: "image", acp: true, existing: "ACP", want: "季度财报"},
		{name: "acp custom title", kind: "image", acp: true, existing: "My report"},
		{name: "disabled", kind: "file", skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sessions := &attachmentTitleSessions{thread: session.Thread{Title: tc.existing}}
				if tc.acp {
					sessions.thread.RuntimeType = session.RuntimeACPAgent
					sessions.thread.RuntimeMetadata = map[string]any{"acp_agent_id": "acp"}
				}
				svc := &Service{
					logger: slog.New(slog.DiscardHandler), sessionService: sessions,
					queries:        titleModelQueries{bot: sqlc.GetBotByIDRow{OwnerUserID: owner}},
					accountService: accounts.NewService(nil, titleModelAccountStore{account: dbstore.AccountRecord{ID: owner.String()}}),
				}
				req := ChatRequest{BotID: "11111111-1111-1111-1111-111111111111", ThreadID: "s", Query: "injected attachment header", RawQuery: tc.caption, SkipTitleGeneration: tc.skip}
				if tc.kind != "" {
					req.Attachments = []ChatAttachment{{Type: tc.kind, Name: "private.bin"}}
				}
				svc.maybeTitleFromReply(t.Context(), req, []sdk.Message{sdk.UserMessage("private"), sdk.AssistantMessage("**季度财报**\n第二行")})
				synctest.Wait()
				if tc.want == "" && len(sessions.updates) == 0 {
					return
				}
				if len(sessions.updates) != 1 || sessions.updates[0] != tc.want {
					t.Fatalf("title updates = %q, want %q", sessions.updates, tc.want)
				}
			})
		})
	}
}

func TestReplyTitleText(t *testing.T) {
	messages := []sdk.Message{
		sdk.UserMessage("private"),
		{Role: "assistant", Content: []sdk.MessagePart{sdk.ReasoningPart{Text: "private reasoning"}}},
		{Role: "assistant", Content: []sdk.MessagePart{sdk.TextPart{Text: "tool preamble"}, sdk.ToolCallPart{}}},
		{Role: "tool", Content: []sdk.MessagePart{sdk.TextPart{Text: "private tool result"}}},
		sdk.AssistantMessage("![](https://example.org/private.png)"),
	}
	if got := replyTitleText(messages); got != "" {
		t.Fatalf("unexpected title input %q", got)
	}
	messages = append(messages, sdk.AssistantMessage("**Quarterly sales** [chart](https://example.org/private)"), sdk.AssistantMessage("later"))
	if got := replyTitleText(messages); got != "Quarterly sales chart" {
		t.Fatalf("title input = %q", got)
	}
}

package projects

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/internal/agent/view"
	"github.com/felinics/memoh/internal/chat/message"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
)

// ReplyCandidate is a suggestion. Collection still reports the missing
// workspace file. Only explicit approval can include these bytes in a copy.
type ReplyCandidate struct {
	Content string `json:"content" validate:"required"`
	Size    int    `json:"size" validate:"required"`
	SHA256  string `json:"sha256" validate:"required"`
}

// ReplyForMissing receives a task from the authorized project projection, never
// request parameters. Use the normal chat projection to exclude private parts.
func (s *Service) ReplyForMissing(ctx context.Context, task Task) (*ReplyCandidate, error) {
	row, err := s.store.GetParallelProjectReply(ctx, sqlc.GetParallelProjectReplyParams{
		BotID: db.ParseUUIDOrEmpty(task.BotID), SessionID: db.ParseUUIDOrEmpty(task.SessionID), RunID: db.ParseUUIDOrEmpty(task.RunID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read project reply: %w", err)
	}
	turns := view.ConvertMessagesToUITurns([]message.Message{{
		ID: row.ID.String(), BotID: task.BotID, SessionID: task.SessionID, TurnID: row.TurnID.String(), Role: "assistant",
		Content: row.Content, RawMetadata: row.Metadata, DisplayContent: row.DisplayText.String,
	}})
	if len(turns) != 1 || turns[0].Role != "assistant" {
		return nil, nil
	}
	return singleCodeBlock(turns[0].Messages), nil
}

var openingFence = regexp.MustCompile("^```[A-Za-z0-9_+.-]{0,40}$")

// Accept a single complete fenced reply only. Do not guess which block the
// author intended, synthesize missing text or silently include prose.
func singleCodeBlock(blocks []view.UIMessage) *ReplyCandidate {
	if len(blocks) != 1 || blocks[0].Type != view.UIMessageText {
		return nil
	}
	opening, body, ok := strings.Cut(strings.TrimSpace(blocks[0].Content), "\n")
	if !ok || !openingFence.MatchString(strings.TrimSuffix(opening, "\r")) || !strings.HasSuffix(body, "\n```") {
		return nil
	}
	body = strings.TrimSuffix(body, "```")
	if strings.Contains(body, "```") {
		return nil
	}
	var output Output
	if err := output.Read(strings.NewReader(body)); err != nil {
		return nil
	}
	return &ReplyCandidate{Content: output.Content, Size: output.Size, SHA256: output.SHA256}
}

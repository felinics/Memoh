package application

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	dbstore "github.com/felinics/memoh/internal/db/store"
)

const (
	identityTestBotID        = "33920000-0000-0000-0000-000000000001"
	identityTestChannelID    = "33920000-0000-0000-0000-000000000010"
	identityTestEmptyChanID  = "33920000-0000-0000-0000-000000000011"
	identityTestUserWithName = "33920000-0000-0000-0000-000000000020"
	identityTestUserUsername = "33920000-0000-0000-0000-000000000021"
	identityTestUserBlank    = "33920000-0000-0000-0000-000000000022"
	identityTestMissingID    = "33920000-0000-0000-0000-000000000099"
)

type identityTestQueries struct {
	dbstore.Queries
	channelIdentities map[string]sqlc.ChannelIdentity
	users             map[string]sqlc.User
	channelLookups    int
	userLookups       int
}

func (*identityTestQueries) GetBotByID(_ context.Context, id pgtype.UUID) (sqlc.GetBotByIDRow, error) {
	if id != db.ParseUUIDOrEmpty(identityTestBotID) {
		return sqlc.GetBotByIDRow{}, errors.New("bot not found")
	}
	return sqlc.GetBotByIDRow{
		ID:          id,
		OwnerUserID: db.ParseUUIDOrEmpty(identityTestUserWithName),
	}, nil
}

func (q *identityTestQueries) GetChannelIdentityByID(_ context.Context, id pgtype.UUID) (sqlc.ChannelIdentity, error) {
	q.channelLookups++
	ci, ok := q.channelIdentities[id.String()]
	if !ok {
		return sqlc.ChannelIdentity{}, errors.New("channel identity not found")
	}
	return ci, nil
}

func (q *identityTestQueries) GetUserByID(_ context.Context, id pgtype.UUID) (sqlc.User, error) {
	q.userLookups++
	u, ok := q.users[id.String()]
	if !ok {
		return sqlc.User{}, errors.New("user not found")
	}
	return u, nil
}

func newIdentityTestQueries() *identityTestQueries {
	return &identityTestQueries{
		channelIdentities: map[string]sqlc.ChannelIdentity{
			identityTestChannelID: {
				ID:          db.ParseUUIDOrEmpty(identityTestChannelID),
				DisplayName: pgtype.Text{String: "  Telegram Alice  ", Valid: true},
			},
			identityTestEmptyChanID: {
				ID:          db.ParseUUIDOrEmpty(identityTestEmptyChanID),
				DisplayName: pgtype.Text{String: "   ", Valid: true},
			},
		},
		users: map[string]sqlc.User{
			identityTestUserWithName: {
				ID:          db.ParseUUIDOrEmpty(identityTestUserWithName),
				Username:    pgtype.Text{String: "baran", Valid: true},
				DisplayName: pgtype.Text{String: "  Baran M.  ", Valid: true},
				Timezone:    "UTC",
			},
			identityTestUserUsername: {
				ID:          db.ParseUUIDOrEmpty(identityTestUserUsername),
				Username:    pgtype.Text{String: "  alice_web  ", Valid: true},
				DisplayName: pgtype.Text{String: "   ", Valid: true},
				Timezone:    "UTC",
			},
			identityTestUserBlank: {
				ID:       db.ParseUUIDOrEmpty(identityTestUserBlank),
				Timezone: "UTC",
			},
		},
	}
}

func TestResolveDisplayName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		req       ChatRequest
		want      string
		wantKnown string
	}{
		{
			name: "explicit request display name wins without DB lookup",
			req: ChatRequest{
				DisplayName:             "  Explicit Sender  ",
				UserID:                  identityTestUserWithName,
				SourceChannelIdentityID: identityTestChannelID,
			},
			want:      "Explicit Sender",
			wantKnown: "Explicit Sender",
		},
		{
			name: "channel identity display name wins over linked user account",
			req: ChatRequest{
				UserID:                  identityTestUserWithName,
				SourceChannelIdentityID: identityTestChannelID,
			},
			want:      "Telegram Alice",
			wantKnown: "Telegram Alice",
		},
		{
			name: "web chat falls back to users.display_name",
			req: ChatRequest{
				UserID:                  identityTestUserWithName,
				SourceChannelIdentityID: identityTestUserWithName,
			},
			want:      "Baran M.",
			wantKnown: "Baran M.",
		},
		{
			name: "web chat falls back to users.username when display_name is blank",
			req: ChatRequest{
				UserID:                  identityTestUserUsername,
				SourceChannelIdentityID: identityTestUserUsername,
			},
			want:      "alice_web",
			wantKnown: "alice_web",
		},
		{
			name: "continuation with only SourceChannelIdentityID holding web user id resolves account name",
			req: ChatRequest{
				SourceChannelIdentityID: identityTestUserWithName,
			},
			want:      "Baran M.",
			wantKnown: "Baran M.",
		},
		{
			name: "channel identity with blank display name falls back to linked UserID",
			req: ChatRequest{
				UserID:                  identityTestUserWithName,
				SourceChannelIdentityID: identityTestEmptyChanID,
			},
			want:      "Baran M.",
			wantKnown: "Baran M.",
		},
		{
			name: "blank user record falls back to User",
			req: ChatRequest{
				UserID:                  identityTestUserBlank,
				SourceChannelIdentityID: identityTestUserBlank,
			},
			want:      "User",
			wantKnown: "",
		},
		{
			name: "unknown id falls back to User",
			req: ChatRequest{
				UserID:                  identityTestMissingID,
				SourceChannelIdentityID: identityTestMissingID,
			},
			want:      "User",
			wantKnown: "",
		},
		{
			name: "non-UUID id falls back to User",
			req: ChatRequest{
				UserID:                  "not-a-uuid",
				SourceChannelIdentityID: "not-a-uuid",
			},
			want:      "User",
			wantKnown: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			queries := newIdentityTestQueries()
			svc := &Service{logger: slog.New(slog.DiscardHandler), queries: queries}
			if got := svc.resolveDisplayName(context.Background(), tt.req); got != tt.want {
				t.Fatalf("resolveDisplayName() = %q, want %q", got, tt.want)
			}
			if got := svc.resolveKnownDisplayName(context.Background(), tt.req); got != tt.wantKnown {
				t.Fatalf("resolveKnownDisplayName() = %q, want %q", got, tt.wantKnown)
			}
		})
	}
}

func TestResolveDisplayNameDeduplicatesIdenticalUserAndChannelID(t *testing.T) {
	t.Parallel()

	queries := newIdentityTestQueries()
	svc := &Service{logger: slog.New(slog.DiscardHandler), queries: queries}
	got := svc.resolveDisplayName(context.Background(), ChatRequest{
		UserID:                  identityTestMissingID,
		SourceChannelIdentityID: identityTestMissingID,
	})
	if got != "User" {
		t.Fatalf("resolveDisplayName() = %q, want User", got)
	}
	if queries.userLookups != 1 {
		t.Fatalf("GetUserByID called %d times, want 1", queries.userLookups)
	}
}

func TestResolveDisplayNameWithoutQueries(t *testing.T) {
	t.Parallel()

	svc := &Service{}
	if got := svc.resolveDisplayName(context.Background(), ChatRequest{UserID: identityTestUserWithName}); got != "User" {
		t.Fatalf("resolveDisplayName() without queries = %q, want User", got)
	}
	if got := svc.resolveDisplayName(context.Background(), ChatRequest{DisplayName: "Alice"}); got != "Alice" {
		t.Fatalf("resolveDisplayName() with explicit DisplayName = %q, want Alice", got)
	}
}

func TestRuntimeContextIncludesResolvedWebAccountSender(t *testing.T) {
	t.Parallel()

	queries := newIdentityTestQueries()
	svc := &Service{
		logger:        slog.New(slog.DiscardHandler),
		clockLocation: time.UTC,
		queries:       queries,
	}

	sections, _ := svc.buildRuntimeContextSections(context.Background(), ChatRequest{
		BotID:                   identityTestBotID,
		UserID:                  identityTestUserWithName,
		SourceChannelIdentityID: identityTestUserWithName,
		CurrentChannel:          "web",
	}, "", "")
	markdown, _, _ := runtimeContextViaContextView(context.Background(), nil, sections, "")
	if !strings.Contains(markdown, "Sender: Baran M.") {
		t.Fatalf("runtime context missing resolved web account sender:\n%s", markdown)
	}

	unknownSections, _ := svc.buildRuntimeContextSections(context.Background(), ChatRequest{
		BotID:                   identityTestBotID,
		UserID:                  identityTestMissingID,
		SourceChannelIdentityID: identityTestMissingID,
		CurrentChannel:          "web",
	}, "", "")
	unknownMarkdown, _, _ := runtimeContextViaContextView(context.Background(), nil, unknownSections, "")
	if strings.Contains(unknownMarkdown, "Sender:") {
		t.Fatalf("runtime context should omit Sender when unknown:\n%s", unknownMarkdown)
	}
}

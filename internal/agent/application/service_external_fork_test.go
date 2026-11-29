package application

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/internal/agent/runtime/external"
	sessionruntime "github.com/felinics/memoh/internal/agent/runtime/session"
	"github.com/felinics/memoh/internal/apperror"
	session "github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	dbstore "github.com/felinics/memoh/internal/db/store"
	"github.com/felinics/memoh/internal/runtimekind"
)

const (
	forkTestBotID     = "00000000-0000-0000-0000-000000000701"
	forkTestSessionID = "00000000-0000-0000-0000-000000000702"
	forkTestTurnID    = "00000000-0000-0000-0000-000000000703"
)

type forkAnchorQueries struct {
	dbstore.Queries
	turnRow      *dbstore.HistoryTurn
	turnErr      error
	agentTurnID  string
	agentTurnErr error
}

func (q forkAnchorQueries) GetHistoryTurnByID(context.Context, sqlc.GetHistoryTurnByIDParams) (dbstore.HistoryTurn, error) {
	if q.turnErr != nil {
		return dbstore.HistoryTurn{}, q.turnErr
	}
	if q.turnRow != nil {
		return *q.turnRow, nil
	}
	return dbstore.HistoryTurn{
		AssistantMessageID: pgtype.UUID{Valid: true},
	}, nil
}

func (q forkAnchorQueries) GetTurnAgentTurnID(context.Context, sqlc.GetTurnAgentTurnIDParams) (string, error) {
	if q.agentTurnErr != nil {
		return "", q.agentTurnErr
	}
	if q.agentTurnID != "" {
		return q.agentTurnID, nil
	}
	return "runtime-turn-1", nil
}

type failingForkDriver struct {
	external.Driver
	err error
}

func (failingForkDriver) RuntimeType() string { return string(runtimekind.Codex) }

func (failingForkDriver) Caps() external.Caps {
	return external.Caps{}
}

func (d failingForkDriver) ForkThread(context.Context, string, string, map[string]any, string) (map[string]any, error) {
	return nil, d.err
}

// A runtime failure while forking reaches the session handler with its public
// code; other errors are left for the handler to answer.
func TestPrepareExternalForkAnswersRuntimeFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code apperror.Code
	}{
		{"agent failed", external.Upstream(errors.New("codex refused the fork")), apperror.CodeExternalRuntimeReported},
		{"auth required", external.Fail(external.FailureAuthRequired, nil), apperror.CodeExternalRuntimeAuthRequired},
		{"missing dependency", &external.DependencyMissingError{DependencyID: "codex"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{
				queries:        forkAnchorQueries{},
				sessionRuntime: newScriptedAdmitter(),
				sessionService: &fakeBackgroundSessionService{getFn: func(context.Context, string) (session.Thread, error) {
					return session.Thread{ID: forkTestSessionID, BotID: forkTestBotID, BotAgentID: "agent-1", Type: session.TypeChat, RuntimeType: string(runtimekind.Codex)}, nil
				}},
				runtimes: testRuntimes(t, failingForkDriver{err: tc.err}),
			}
			_, err := svc.PrepareExternalFork(context.Background(), forkTestBotID, forkTestSessionID, forkTestTurnID)
			if got := apperror.CodeOf(err); got != tc.code {
				t.Fatalf("code = %q, want %q: %v", got, tc.code, err)
			}
			if !errors.Is(apperror.CauseOf(err), tc.err) && !errors.Is(err, tc.err) {
				t.Fatalf("error lost the runtime failure: %v", err)
			}
		})
	}
}

func TestPrepareExternalForkRejectsActiveTurnBeforeNativeFork(t *testing.T) {
	admitter := newScriptedAdmitter()
	admitter.admitErr = sessionruntime.ErrSessionBusy
	// No session/driver is installed: a busy request must never reach either.
	svc := &Service{sessionRuntime: admitter}
	_, err := svc.PrepareExternalFork(t.Context(), forkTestBotID, forkTestSessionID, forkTestTurnID)
	if apperror.CodeOf(err) != apperror.CodeSessionBusy || len(admitter.finishes) != 0 {
		t.Fatalf("busy fork: %v", err)
	}
}

func TestPrepareExternalForkWrapsMissingSessionAsForkSourceNotFound(t *testing.T) {
	t.Parallel()
	for name, getErr := range map[string]error{
		"pgx.ErrNoRows":  pgx.ErrNoRows,
		"db.ErrNotFound": db.ErrNotFound,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			svc := &Service{
				sessionRuntime: newScriptedAdmitter(),
				sessionService: &fakeBackgroundSessionService{getFn: func(context.Context, string) (session.Thread, error) {
					return session.Thread{}, getErr
				}},
			}
			_, err := svc.PrepareExternalFork(t.Context(), forkTestBotID, forkTestSessionID, forkTestTurnID)
			if !errors.Is(err, session.ErrForkSourceNotFound) || !errors.Is(err, getErr) {
				t.Fatalf("PrepareExternalFork() error = %v, want ErrForkSourceNotFound wrapping %v", err, getErr)
			}
		})
	}
}

func TestPrepareExternalForkValidatesVisibleAssistantTurnBeforeAnchorLookup(t *testing.T) {
	t.Parallel()

	t.Run("missing or invisible turn returns ErrForkSourceNotReply", func(t *testing.T) {
		t.Parallel()
		svc := &Service{
			queries:        forkAnchorQueries{turnErr: pgx.ErrNoRows},
			sessionRuntime: newScriptedAdmitter(),
			sessionService: &fakeBackgroundSessionService{getFn: func(context.Context, string) (session.Thread, error) {
				return session.Thread{ID: forkTestSessionID, BotID: forkTestBotID, BotAgentID: "agent-1", Type: session.TypeChat, RuntimeType: string(runtimekind.Codex)}, nil
			}},
			runtimes: testRuntimes(t, failingForkDriver{err: errors.New("must not fork invisible turn")}),
		}
		_, err := svc.PrepareExternalFork(t.Context(), forkTestBotID, forkTestSessionID, forkTestTurnID)
		if !errors.Is(err, session.ErrForkSourceNotReply) {
			t.Fatalf("PrepareExternalFork() error = %v, want ErrForkSourceNotReply", err)
		}
	})

	t.Run("user-only turn without assistant reply returns ErrForkSourceNotReply", func(t *testing.T) {
		t.Parallel()
		svc := &Service{
			queries:        forkAnchorQueries{turnRow: &dbstore.HistoryTurn{AssistantMessageID: pgtype.UUID{Valid: false}}},
			sessionRuntime: newScriptedAdmitter(),
			sessionService: &fakeBackgroundSessionService{getFn: func(context.Context, string) (session.Thread, error) {
				return session.Thread{ID: forkTestSessionID, BotID: forkTestBotID, BotAgentID: "agent-1", Type: session.TypeChat, RuntimeType: string(runtimekind.Codex)}, nil
			}},
			runtimes: testRuntimes(t, failingForkDriver{err: errors.New("must not fork user turn")}),
		}
		_, err := svc.PrepareExternalFork(t.Context(), forkTestBotID, forkTestSessionID, forkTestTurnID)
		if !errors.Is(err, session.ErrForkSourceNotReply) {
			t.Fatalf("PrepareExternalFork() error = %v, want ErrForkSourceNotReply", err)
		}
	})

	t.Run("visible assistant turn missing runtime anchor returns ErrExternalForkAnchorMissing", func(t *testing.T) {
		t.Parallel()
		svc := &Service{
			queries:        forkAnchorQueries{agentTurnErr: pgx.ErrNoRows},
			sessionRuntime: newScriptedAdmitter(),
			sessionService: &fakeBackgroundSessionService{getFn: func(context.Context, string) (session.Thread, error) {
				return session.Thread{ID: forkTestSessionID, BotID: forkTestBotID, BotAgentID: "agent-1", Type: session.TypeChat, RuntimeType: string(runtimekind.Codex)}, nil
			}},
			runtimes: testRuntimes(t, failingForkDriver{err: errors.New("must not fork without anchor")}),
		}
		_, err := svc.PrepareExternalFork(t.Context(), forkTestBotID, forkTestSessionID, forkTestTurnID)
		if !errors.Is(err, ErrExternalForkAnchorMissing) {
			t.Fatalf("PrepareExternalFork() error = %v, want ErrExternalForkAnchorMissing", err)
		}
	})
}

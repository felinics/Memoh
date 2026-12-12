package projects

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
	"github.com/felinics/memoh/internal/botagents"
	"github.com/felinics/memoh/internal/bots"
	"github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	postgresstore "github.com/felinics/memoh/internal/db/postgres/store"
)

const pageSize = 24

type Actor struct {
	ID    pgtype.UUID
	Admin bool
}

type runReader interface {
	LatestRun(context.Context, string) (ledger.Run, error)
}

type botAccess interface {
	GetForAccess(context.Context, string) (bots.Bot, error)
	ResolveUserPermissionsForBot(context.Context, bots.Bot, string, bool) ([]string, error)
}

type Service struct {
	store   *postgresstore.Store
	threads *thread.Service
	runs    runReader
	bots    botAccess
	agents  *botagents.Service
}

func NewService(store *postgresstore.Store, threads *thread.Service, runs ledger.Store, botService *bots.Service, agents *botagents.Service) *Service {
	return &Service{store: store, threads: threads, runs: runs, bots: botService, agents: agents}
}

var ErrBotUnavailable = errors.New("project requires a ready bot with chat and workspace access")

func (s *Service) computer(ctx context.Context, actor Actor, id string) (bots.Bot, error) {
	bot, err := s.bots.GetForAccess(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, bots.ErrBotNotFound) {
		return bots.Bot{}, ErrBotUnavailable
	}
	if err != nil {
		return bots.Bot{}, fmt.Errorf("load project bot: %w", err)
	}
	grants, err := s.bots.ResolveUserPermissionsForBot(ctx, bot, actor.ID.String(), actor.Admin)
	if err != nil {
		return bots.Bot{}, fmt.Errorf("resolve project access: %w", err)
	}
	for _, permission := range []string{bots.PermissionChat, bots.PermissionWorkspaceRead, bots.PermissionWorkspaceWrite, bots.PermissionWorkspaceExec} {
		if !bots.HasPermission(grants, permission) {
			return bots.Bot{}, ErrBotUnavailable
		}
	}
	return bot, nil
}

// New work needs a ready computer. Reading an existing project only needs
// access, so a temporarily stopped computer does not hide the conversation.
func (s *Service) readyComputer(ctx context.Context, actor Actor, id string) (bots.Bot, error) {
	bot, err := s.computer(ctx, actor, id)
	if err != nil {
		return bots.Bot{}, err
	}
	if !bot.IsActive || bot.Status != bots.BotStatusReady {
		return bots.Bot{}, ErrBotUnavailable
	}
	return bot, nil
}

// Resolve every assignment before opening the transaction. Never start a
// subset of a plan because another computer was unauthorized.
func (s *Service) resolve(ctx context.Context, actor Actor, tasks []Assignment) error {
	for i := range tasks {
		task := &tasks[i]
		bot, err := s.readyComputer(ctx, actor, task.BotID)
		if err != nil {
			return err
		}
		task.Runtime = thread.RuntimeModel
		if task.BotAgentID == "" {
			if _, err := s.chatModel(ctx, task.BotID); err != nil {
				return err
			}
			continue
		}
		agent, err := s.agents.GetActive(ctx, task.BotID, task.BotAgentID)
		if err != nil {
			return err
		}
		if err := s.agents.ValidateConfiguration(ctx, agent, bot.Metadata); err != nil {
			return err
		}
		task.Runtime = botagents.SessionRuntime(agent.Runtime)
	}
	return nil
}

// Create commits the plan, sessions and bindings together. ON CONFLICT
// serializes racing requests. Only the winner publishes and dispatches.
// A lost HTTP reply can be retried without duplicating a paid model call.
func (s *Service) Create(ctx context.Context, actor Actor, plan Plan) (string, bool, error) {
	plan.Tasks = slices.Clone(plan.Tasks)
	if err := s.resolve(ctx, actor, plan.Tasks); err != nil {
		return "", false, err
	}
	input := sqlc.CreateParallelProjectParams{
		OwnerID: actor.ID, RequestID: db.ParseUUIDOrEmpty(plan.RequestID),
		Title: plan.Title, Goal: plan.Goal, PlanHash: plan.fingerprint(),
	}
	var id string
	var created []thread.Thread
	err := pgx.BeginFunc(ctx, s.store.Pool(), func(tx pgx.Tx) error {
		q := postgresstore.NewQueries(s.store.SQLC().WithTx(tx))
		project, err := q.CreateParallelProject(ctx, input)
		if errors.Is(err, pgx.ErrNoRows) {
			existing, err := q.GetParallelProjectByRequest(ctx, sqlc.GetParallelProjectByRequestParams{OwnerID: actor.ID, RequestID: input.RequestID})
			if err != nil {
				return err
			}
			if !bytes.Equal(existing.PlanHash, input.PlanHash) {
				return ErrPlanConflict
			}
			id = existing.ID.String()
			return nil
		}
		if err != nil {
			return err
		}
		id = project.ID.String()
		var position int32
		for _, task := range plan.Tasks {
			session, err := s.threads.CreateInTransaction(ctx, q, thread.CreateInput{
				BotID: task.BotID, BotAgentID: task.BotAgentID, CreatedByUserID: actor.ID.String(),
				ChannelType: "local", Type: thread.TypeChat, RuntimeType: task.Runtime,
				Title: plan.Title + " · " + task.Title,
			})
			if err != nil {
				return fmt.Errorf("create project chat: %w", err)
			}
			if err := q.CreateParallelProjectTask(ctx, sqlc.CreateParallelProjectTaskParams{
				ProjectID: project.ID, Position: position, SessionID: db.ParseUUIDOrEmpty(session.ID),
				Title: task.Title, Instruction: task.Instruction, Filename: task.Filename,
			}); err != nil {
				return fmt.Errorf("bind project chat: %w", err)
			}
			created = append(created, session)
			position++
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	for _, session := range created {
		s.threads.NotifyCreated(ctx, session)
	}
	return id, len(created) > 0, nil
}

func (s *Service) List(ctx context.Context, actor Actor, archived bool, before pgtype.UUID) (Page, error) {
	rows, err := s.store.ListParallelProjects(ctx, sqlc.ListParallelProjectsParams{
		OwnerID: actor.ID, Archived: archived, BeforeID: before, PageSize: pageSize + 1,
	})
	if err != nil {
		return Page{}, err
	}
	page := Page{Items: make([]Summary, 0, len(rows))}
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		page.Next = rows[pageSize-1].ID.String()
	}
	for _, row := range rows {
		page.Items = append(page.Items, Summary{ID: row.ID.String(), Title: row.Title, Archived: row.Archived, CreatedAt: row.CreatedAt.Time, TaskCount: row.TaskCount})
	}
	return page, nil
}

func (s *Service) Archive(ctx context.Context, actor Actor, id pgtype.UUID, archive bool) error {
	n, err := s.store.ArchiveParallelProject(ctx, sqlc.ArchiveParallelProjectParams{OwnerID: actor.ID, ID: id, Archived: archive})
	if err == nil && n == 0 {
		return pgx.ErrNoRows
	}
	return err
}

func (s *Service) Get(ctx context.Context, actor Actor, id pgtype.UUID) (Project, error) {
	project, err := s.store.GetParallelProject(ctx, sqlc.GetParallelProjectParams{OwnerID: actor.ID, ID: id})
	if err != nil {
		return Project{}, err
	}
	rows, err := s.store.ListParallelProjectTasks(ctx, sqlc.ListParallelProjectTasksParams{OwnerID: actor.ID, ProjectID: id})
	if err != nil {
		return Project{}, err
	}
	p := Project{
		ID: id.String(), TeamID: project.TeamID.String(),
		Title: project.Title, Goal: project.Goal,
		Archived: project.Archived, CreatedAt: project.CreatedAt.Time,
		Tasks: make([]Task, 0, len(rows)),
	}
	for _, row := range rows {
		task, err := s.task(ctx, actor, p.ID, row)
		if err != nil {
			return Project{}, err
		}
		p.Tasks = append(p.Tasks, task)
	}
	return p, nil
}

// Use the session ledger's generation-aware lookup. A review conversation
// started in chat counts, while deleted history cannot resurface an old run.
func (s *Service) task(ctx context.Context, actor Actor, projectID string, row sqlc.ListParallelProjectTasksRow) (Task, error) {
	task := Task{
		Title: row.Title, Instruction: row.Instruction, Filename: row.Filename,
		Path: path.Join("/data/projects", projectID, row.Filename), State: StateUnavailable,
	}
	if !row.SessionID.Valid || !row.BotID.Valid {
		return task, nil
	}
	bot, err := s.computer(ctx, actor, row.BotID.String())
	if errors.Is(err, ErrBotUnavailable) {
		return task, nil
	}
	if err != nil {
		return Task{}, err
	}
	sessionID := row.SessionID.String()
	run, err := s.runs.LatestRun(ctx, sessionID)
	switch {
	case errors.Is(err, ledger.ErrRunNotFound):
		if row.NextTurnPosition.Int64 != 1 {
			return task, nil
		}
		task.State = StateReady
	case err != nil:
		return Task{}, fmt.Errorf("lookup project run: %w", err)
	case run.BotID != bot.ID || run.SessionID != sessionID:
		return task, nil
	default:
		task.State = string(run.State)
		task.RunID = run.RunID
		task.StartedAt = &run.CreatedAt
		task.Stopping = run.State.Active() && !run.AbortRequestedAt.IsZero()
		if run.State.Terminal() {
			task.FinishedAt = &run.UpdatedAt
			task.ErrorCode = run.ErrorCode
		}
	}
	task.BotID = bot.ID
	task.SessionID = sessionID
	task.Runtime = row.RuntimeType.String
	if row.BotAgentID.Valid {
		task.BotAgentID = row.BotAgentID.String()
	}
	return task, nil
}

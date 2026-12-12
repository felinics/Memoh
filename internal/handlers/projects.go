package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/labstack/echo/v4"

	"github.com/felinics/memoh/internal/accounts"
	"github.com/felinics/memoh/internal/agent/application"
	sessionruntime "github.com/felinics/memoh/internal/agent/runtime/session"
	"github.com/felinics/memoh/internal/agent/view"
	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/bots"
	"github.com/felinics/memoh/internal/channel/adapters/local"
	"github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/errlog"
	"github.com/felinics/memoh/internal/errs"
	"github.com/felinics/memoh/internal/projects"
	"github.com/felinics/memoh/internal/workdir"
	"github.com/felinics/memoh/internal/workspace"
)

type ProjectsHandler struct {
	service    *projects.Service
	turns      localTurns
	runtime    *sessionruntime.Manager
	workspaces *workspace.Manager
	folders    *workdir.Service
	threads    *thread.Service
	logger     *slog.Logger
}

func NewProjectsHandler(
	log *slog.Logger,
	service *projects.Service,
	agent *application.Service,
	botService *bots.Service,
	accountsService *accounts.Service,
	runtime *sessionruntime.Manager,
	workspaces *workspace.Manager,
	folders *workdir.Service,
	threads *thread.Service,
) *ProjectsHandler {
	return &ProjectsHandler{
		service:    service,
		runtime:    runtime,
		workspaces: workspaces,
		folders:    folders,
		threads:    threads,
		logger:     log,
		turns: localTurns{
			channel:        local.WebType,
			agentService:   agent,
			botService:     botService,
			accountService: accountsService,
		},
	}
}

func (h *ProjectsHandler) Register(e *echo.Echo) {
	g := e.Group("/projects")
	g.GET("", h.List)
	g.POST("", h.Create)
	g.POST("/plan", h.Propose)
	g.GET("/:project_id", h.Get)
	g.PATCH("/:project_id", h.Archive)
	g.POST("/:project_id/tasks/:session_id/run", h.Run)
	g.POST("/:project_id/tasks/:session_id/stop", h.Stop)
	g.POST("/:project_id/collect", h.Collect)
	g.POST("/:project_id/assemble", h.Assemble)
}

func (h *ProjectsHandler) actor(c echo.Context) (projects.Actor, error) {
	user, err := RequireChannelIdentityID(c)
	if err != nil {
		return projects.Actor{}, err
	}
	id, err := db.ParseUUID(user)
	if err != nil {
		return projects.Actor{}, errs.Wrap(err, "parse project owner")
	}
	admin, err := h.turns.accountService.IsAdmin(c.Request().Context(), user)
	if err != nil {
		return projects.Actor{}, errs.Wrap(err, "check project role")
	}
	c.Response().Header().Set("Cache-Control", "private, no-store")
	return projects.Actor{ID: id, Admin: admin}, nil
}

func (h *ProjectsHandler) load(c echo.Context) (projects.Actor, projects.Project, error) {
	actor, err := h.actor(c)
	if err != nil {
		return actor, projects.Project{}, err
	}
	id, err := db.ParseUUID(c.Param("project_id"))
	if err != nil {
		return actor, projects.Project{}, apperror.FieldInvalid("project_id", err)
	}
	p, err := h.service.Get(c.Request().Context(), actor, id)
	if err != nil {
		return actor, projects.Project{}, resourceLookupError(err, "project_id", apperror.CodeProjectNotFound, "get project")
	}
	return actor, p, nil
}

// List godoc
// @Summary List the signed-in developer's parallel projects
// @Tags projects
// @Param archived query bool false "List archived projects"
// @Param before query string false "Continue before this project ID"
// @Success 200 {object} projects.Page
// @Failure default {object} server.Problem "Problem details (including 400, 500)"
// @Router /projects [get].
func (h *ProjectsHandler) List(c echo.Context) error {
	actor, err := h.actor(c)
	if err != nil {
		return err
	}
	var before pgtype.UUID
	if cursor := strings.TrimSpace(c.QueryParam("before")); cursor != "" {
		before, err = db.ParseUUID(cursor)
		if err != nil {
			return apperror.FieldInvalid("before", err)
		}
	}
	var archived bool
	if value := c.QueryParam("archived"); value != "" {
		archived, err = strconv.ParseBool(value)
		if err != nil {
			return apperror.FieldInvalid("archived", err)
		}
	}
	page, err := h.service.List(c.Request().Context(), actor, archived, before)
	if err != nil {
		return errs.Wrap(err, "list projects")
	}
	return c.JSON(http.StatusOK, page)
}

// Propose godoc
// @Summary Suggest a division of work without starting any sessions
// @Tags projects
// @Param body body projects.Brief true "Project goal and computer count"
// @Success 200 {object} projects.Proposal
// @Failure 409 {object} server.Problem
// @Failure 502 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 403, 500)"
// @Router /projects/plan [post].
func (h *ProjectsHandler) Propose(c echo.Context) error {
	actor, err := h.actor(c)
	if err != nil {
		return err
	}
	var brief projects.Brief
	if err := c.Bind(&brief); err != nil {
		return err
	}
	if invalid := brief.Normalize(); invalid != nil {
		return apperror.FieldInvalid(invalid.Field, invalid)
	}
	p, err := h.service.Propose(c.Request().Context(), actor, brief, h.turns.agentService.GenerateProjectPlan)
	if err != nil {
		return projectPlanError(err)
	}
	return c.JSON(http.StatusOK, p)
}

func projectPlanError(err error) error {
	switch {
	case errors.Is(err, projects.ErrPlanConflict):
		return apperror.Wrap(apperror.CodeProjectPlanConflict, err, nil)
	case errors.Is(err, projects.ErrBotUnavailable):
		return apperror.Wrap(apperror.CodeProjectComputerUnavailable, err, nil)
	case errors.Is(err, projects.ErrNoModel):
		return apperror.Wrap(apperror.CodeAgentChatModelNotConfigured, err, nil)
	case errors.Is(err, projects.ErrPlanFailed):
		return apperror.Wrap(apperror.CodeProjectPlanFailed, err, nil)
	}
	if mapped := botAgentHTTPError(err); mapped != nil {
		return mapped
	}
	return sessionServiceError(err)
}

// Create godoc
// @Summary Create a parallel project and start one independent turn per computer
// @Description Repeating the same request_id returns the existing project without starting more turns. A task still in ready state has no admitted run and can be started separately.
// @Tags projects
// @Param body body projects.Plan true "Plan with two to six distinct bot workspaces"
// @Success 201 {object} projects.Project
// @Success 200 {object} projects.Project
// @Failure 409 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 403, 404, 500)"
// @Router /projects [post].
func (h *ProjectsHandler) Create(c echo.Context) error {
	actor, err := h.actor(c)
	if err != nil {
		return err
	}
	var plan projects.Plan
	if err := c.Bind(&plan); err != nil {
		return err
	}
	if invalid := plan.Normalize(); invalid != nil {
		return apperror.FieldInvalid(invalid.Field, invalid)
	}
	ctx := c.Request().Context()
	id, created, err := h.service.Create(ctx, actor, plan)
	if err != nil {
		return projectPlanError(err)
	}
	// After commit, a browser disconnect is not a request to abandon the
	// remaining computers. A crashed server leaves recoverable ready slots.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer cancel()
	projectID := db.ParseUUIDOrEmpty(id)
	p, err := h.service.Get(ctx, actor, projectID)
	if err != nil {
		return errs.Wrap(err, "load created project")
	}
	if !created {
		return c.JSON(http.StatusOK, p)
	}
	failures := h.startAssignments(ctx, c, actor, p)
	p, err = h.service.Get(ctx, actor, projectID)
	if err != nil {
		return errs.Wrap(err, "load dispatched project")
	}
	for i, task := range p.Tasks {
		if task.State == projects.StateReady {
			p.Tasks[i].ErrorCode = failures[i]
		}
	}
	return c.JSON(http.StatusCreated, p)
}

// Failures that precede admission have no ledger run. Associate them with
// their assignment in the create response so it can be retried independently.
func (h *ProjectsHandler) startAssignments(ctx context.Context, c echo.Context, actor projects.Actor, p projects.Project) []string {
	failures := make([]string, len(p.Tasks))
	var wg sync.WaitGroup
	for i, task := range p.Tasks {
		if task.State != projects.StateReady || p.Archived {
			continue
		}
		// Build commands on the request goroutine: echo.Context must never
		// escape it. Each computer boots and starts its turn independently.
		cmd, err := h.command(ctx, c, actor, p, task, "")
		if err != nil {
			failures[i] = h.partialError(ctx, "project.command", task, err)
			continue
		}
		wg.Go(func() {
			if err := h.dispatch(ctx, cmd, task); err != nil {
				failures[i] = h.partialError(ctx, "project.dispatch", task, err)
			}
		})
	}
	wg.Wait()
	return failures
}

// Get godoc
// @Summary Inspect a project and the latest run of each accessible task
// @Tags projects
// @Param project_id path string true "Project ID"
// @Success 200 {object} projects.Project
// @Failure 404 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 500)"
// @Router /projects/{project_id} [get].
func (h *ProjectsHandler) Get(c echo.Context) error {
	_, p, err := h.load(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	for i, task := range p.Tasks {
		if !task.Active() {
			continue
		}
		snapshot, err := h.runtime.Snapshot(ctx, task.BotID, task.SessionID)
		if err != nil {
			return errs.Wrap(err, "read project run")
		}
		if current := snapshot.CurrentRunView; current != nil && current.RunID == task.RunID {
			// A small activity indicator, never raw arguments, output or reasoning.
			for _, block := range current.Messages {
				if block.Type == view.UIMessageTool && block.Running != nil && *block.Running {
					p.Tasks[i].ActiveTool = block.Name
					break
				}
			}
		}
	}
	return c.JSON(http.StatusOK, p)
}

type projectArchiveRequest struct {
	Archived *bool `json:"archived" validate:"required"`
}

// Archive godoc
// @Summary Archive or restore a project without stopping its sessions
// @Tags projects
// @Param project_id path string true "Project ID"
// @Param body body projectArchiveRequest true "Archive status"
// @Success 204
// @Failure 404 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 500)"
// @Router /projects/{project_id} [patch].
func (h *ProjectsHandler) Archive(c echo.Context) error {
	actor, err := h.actor(c)
	if err != nil {
		return err
	}
	id, err := db.ParseUUID(c.Param("project_id"))
	if err != nil {
		return apperror.FieldInvalid("project_id", err)
	}
	var req projectArchiveRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	if req.Archived == nil {
		return apperror.FieldRequired("archived")
	}
	if err := h.service.Archive(c.Request().Context(), actor, id, *req.Archived); err != nil {
		return resourceLookupError(err, "project_id", apperror.CodeProjectNotFound, "archive project")
	}
	return c.NoContent(http.StatusNoContent)
}

func (h *ProjectsHandler) partialError(ctx context.Context, op string, task projects.Task, err error) string {
	result := errlog.Event(ctx, op, err, errlog.Options{})
	h.logger.LogAttrs(ctx, result.Level, "project task failed", append([]slog.Attr{
		slog.String("bot_id", task.BotID), slog.String("session_id", task.SessionID),
	}, result.Attrs()...)...)
	if code := apperror.CodeOf(err); code != "" {
		return string(code)
	}
	return string(apperror.CodeInternal)
}

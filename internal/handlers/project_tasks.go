package handlers

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v4"

	sessionruntime "github.com/felinics/memoh/internal/agent/runtime/session"
	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
	"github.com/felinics/memoh/internal/agent/turn"
	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/errs"
	"github.com/felinics/memoh/internal/projects"
	"github.com/felinics/memoh/internal/workspace"
)

type projectRunRequest struct {
	// Empty only when no run has ever been admitted in this session.
	ExpectedRunID string `json:"expected_run_id"`
	Revision      string `json:"revision,omitempty" maxlength:"4000"`
}

type projectStopRequest struct {
	RunID string `json:"run_id" validate:"required"`
}

// Run godoc
// @Summary Start, retry or revise one assignment in its own conversation
// @Tags projects
// @Param project_id path string true "Project ID"
// @Param session_id path string true "Assignment session ID"
// @Param body body projectRunRequest true "Latest observed run and optional revision"
// @Success 202
// @Failure 409 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 403, 404, 500)"
// @Router /projects/{project_id}/tasks/{session_id}/run [post].
func (h *ProjectsHandler) Run(c echo.Context) error {
	actor, p, err := h.load(c)
	if err != nil {
		return err
	}
	var req projectRunRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	task := p.TaskBySession(c.Param("session_id"))
	if task == nil {
		return apperror.New(apperror.CodeSessionNotFound, nil)
	}
	if p.Archived {
		return apperror.New(apperror.CodeProjectArchived, nil)
	}
	if req.ExpectedRunID != task.RunID {
		return apperror.New(apperror.CodeSessionTurnNotLatest, nil)
	}
	if task.Active() {
		return apperror.New(apperror.CodeSessionBusy, nil)
	}
	revision := strings.TrimSpace(req.Revision)
	if utf8.RuneCountInString(revision) > 4000 || strings.ContainsRune(revision, 0) || (task.State == string(ledger.StateCompleted) && revision == "") {
		return apperror.FieldInvalid("revision", nil)
	}
	ctx := c.Request().Context()
	cmd, err := h.command(ctx, c, actor, p, *task, revision)
	if err != nil {
		return err
	}
	if err := h.dispatch(ctx, cmd, *task); err != nil {
		return err
	}
	return c.NoContent(http.StatusAccepted)
}

func (h *ProjectsHandler) command(ctx context.Context, c echo.Context, actor projects.Actor, p projects.Project, task projects.Task, revision string) (turn.StartTurnCommand, error) {
	cmd, info, err := h.turns.text(ctx, c, actor.ID.String(), task.BotID, task.SessionID, p.Prompt(task, revision))
	if err != nil {
		return turn.StartTurnCommand{}, err
	}
	cmd.TeamID = p.TeamID
	// The standard chat view shows the developer's own words and the file
	// path. Keep the model's formatting instructions out of the visible turn.
	cmd.UserVisibleText = strings.Join([]string{p.Title + " · " + task.Title, p.Goal, task.Instruction, task.Path}, "\n\n")
	if revision != "" {
		cmd.UserVisibleText += "\n\n" + revision
	}
	// A second tab retrying the same predecessor must not pay twice, even if
	// it got through the read above before this request reached admission.
	cmd.IdempotencyKey = "project:" + p.ID + ":after:" + task.RunID
	if !info.RequiresWorkspaceExec {
		cmd.WorkspaceTargetID = workspace.WorkspaceTargetNative
	}
	return cmd, nil
}

func (h *ProjectsHandler) dispatch(ctx context.Context, cmd turn.StartTurnCommand, task projects.Task) error {
	// An agent should never have to guess whether a path names a file or a
	// directory. Prepare the directory before spending any model tokens.
	prepare, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := h.workspaces.EnsureNativeRunning(prepare, task.BotID); err != nil {
		if errors.Is(err, workspace.ErrContainerNotFound) {
			return apperror.Wrap(apperror.CodeWorkspaceNotFound, err, nil)
		}
		return workspaceUnavailableError(err)
	}
	client, err := h.workspaces.NativeMCPClient(prepare, task.BotID)
	if err != nil {
		return workspaceUnavailableError(err)
	}
	if err := client.Mkdir(prepare, path.Dir(task.Path)); err != nil {
		return fsHTTPError(err)
	}
	err = h.turns.agentService.StartBackgroundTurn(ctx, cmd)
	switch {
	case errors.Is(err, turn.ErrSessionBusy):
		return apperror.Wrap(apperror.CodeSessionBusy, err, nil)
	case errors.Is(err, sessionruntime.ErrInvocationConflict):
		return apperror.Wrap(apperror.CodeSessionInvocationConflict, err, nil)
	case errors.Is(err, turn.ErrDuplicateTurn):
		return nil
	default:
		return err
	}
}

// Stop godoc
// @Summary Stop only the specified run, leaving sibling computers running
// @Tags projects
// @Param project_id path string true "Project ID"
// @Param session_id path string true "Assignment session ID"
// @Param body body projectStopRequest true "Run to stop"
// @Success 202
// @Failure 409 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 404, 500)"
// @Router /projects/{project_id}/tasks/{session_id}/stop [post].
func (h *ProjectsHandler) Stop(c echo.Context) error {
	_, p, err := h.load(c)
	if err != nil {
		return err
	}
	var req projectStopRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	task := p.TaskBySession(c.Param("session_id"))
	if task == nil {
		return apperror.New(apperror.CodeSessionNotFound, nil)
	}
	if req.RunID == "" || req.RunID != task.RunID || !task.Active() {
		return apperror.New(apperror.CodeSessionTurnNotLatest, nil)
	}
	applied, err := h.turns.agentService.AbortRuntimeRun(c.Request().Context(), task.BotID, task.SessionID, task.RunID, "project-stop:"+task.RunID)
	if err != nil {
		return errs.Wrap(err, "stop project task")
	}
	if !applied {
		return apperror.New(apperror.CodeSessionTurnNotLatest, nil)
	}
	return c.NoContent(http.StatusAccepted)
}

package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/projects"
	"github.com/felinics/memoh/internal/workspace/bridge"
)

type projectCollection struct {
	Files []projects.Output `json:"files" validate:"required"`
}

// Collect godoc
// @Summary Read the declared output of each finished computer for review
// @Description Each file comes from the bot's native workspace. No caller-supplied path or recursive reads are allowed. A missing file may offer a separate fenced-code suggestion from the final reply for explicit review. It is never accepted automatically.
// @Tags projects
// @Param project_id path string true "Project ID"
// @Success 200 {object} projectCollection
// @Failure default {object} server.Problem "Problem details (including 400, 404, 500)"
// @Router /projects/{project_id}/collect [post].
func (h *ProjectsHandler) Collect(c echo.Context) error {
	_, p, err := h.load(c)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, projectCollection{Files: h.collect(c.Request().Context(), p)})
}

func (h *ProjectsHandler) collect(parent context.Context, p projects.Project) []projects.Output {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	// Assign each completed task a stable slot before starting its read.
	// The reviewed manifest is ordered by assignment, not completion time.
	files := make([]projects.Output, len(p.Tasks))
	n := 0
	var wg sync.WaitGroup
	for _, task := range p.Tasks {
		if task.State != string(ledger.StateCompleted) {
			continue
		}
		slot := n
		n++
		wg.Go(func() { files[slot] = h.collectOutput(ctx, task) })
	}
	wg.Wait()
	return files[:n]
}

func (h *ProjectsHandler) collectOutput(ctx context.Context, task projects.Task) projects.Output {
	out := projects.Output{Filename: task.Filename, RunID: task.RunID}
	err := h.readOutput(ctx, task, &out)
	if err == nil {
		return out
	}
	out.ErrorCode = h.partialError(ctx, "project.collect", task, err)
	if apperror.CodeOf(err) != apperror.CodeWorkspaceFileNotFound {
		return out
	}

	// A missing file may have a separately reviewable reply. Preserve the
	// original file error even when a candidate exists.
	reply, err := h.service.ReplyForMissing(ctx, task)
	if err != nil {
		h.partialError(ctx, "project.reply", task, err)
		return out
	}
	out.Reply = reply
	return out
}

func (h *ProjectsHandler) readOutput(ctx context.Context, task projects.Task, out *projects.Output) error {
	client, err := h.workspaces.NativeMCPClient(ctx, task.BotID)
	if err != nil {
		return workspaceUnavailableError(err)
	}
	r, err := client.ReadRegularData(ctx, strings.TrimPrefix(task.Path, "/data/"))
	// The request's ordinary path is deliberately absent. Older bridges
	// reject that with InvalidArgument. Never downgrade to a link-following read.
	if errors.Is(err, bridge.ErrBadRequest) || bridge.IsUnsupported(err) {
		return apperror.Wrap(apperror.CodeProjectWorkspaceUpgrade, err, nil)
	}
	if errors.Is(err, bridge.ErrForbidden) {
		return apperror.Wrap(apperror.CodeProjectOutputInvalid, err, nil)
	}
	if err != nil {
		return fsHTTPError(err)
	}
	defer func() { _ = r.Close() }()
	err = out.Read(r)
	if errors.Is(err, projects.ErrFileInvalid) {
		return apperror.Wrap(apperror.CodeProjectOutputInvalid, err, nil)
	}
	if err != nil {
		return fsHTTPError(err)
	}
	return nil
}

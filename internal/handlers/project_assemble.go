package handlers

import (
	"context"
	"net/http"
	"path"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/projects"
	"github.com/felinics/memoh/internal/workdir"
	"github.com/felinics/memoh/internal/workspace"
	"github.com/felinics/memoh/internal/workspace/bridge"
)

type reviewedProjectFile struct {
	UseReply bool   `json:"use_reply,omitempty"`
	Filename string `json:"filename" validate:"required"`
	RunID    string `json:"run_id" validate:"required"`
	SHA256   string `json:"sha256" validate:"required"`
}

type assembleProjectRequest struct {
	RunNodeTests    bool                  `json:"run_node_tests,omitempty"`
	TargetSessionID string                `json:"target_session_id" validate:"required"`
	Files           []reviewedProjectFile `json:"files" validate:"required"`
}

type assembledProject struct {
	TestResult     *projectTestResult `json:"test_result,omitempty"`
	BotID          string             `json:"bot_id" validate:"required"`
	Path           string             `json:"path" validate:"required"`
	WorkdirID      string             `json:"workdir_id,omitempty"`
	SessionID      string             `json:"session_id,omitempty"`
	SetupErrorCode string             `json:"setup_error_code,omitempty"`
}

// Assemble godoc
// @Summary Copy reviewed files into a fresh folder on one participating computer
// @Description Requires Manage on the destination. Supply the ordered filenames, run IDs and SHA-256 digests returned by collect. Use use_reply only for an explicitly reviewed alternative to a missing file. No user-supplied content or destination path is accepted. By default this only copies files and opens a review chat. Setting run_node_tests explicitly runs the fixed Node test command in the fresh directory for a reviewed module and test pair.
// @Tags projects
// @Param project_id path string true "Project ID"
// @Param body body assembleProjectRequest true "Destination session and reviewed file identities"
// @Success 201 {object} assembledProject
// @Failure 409 {object} server.Problem
// @Failure 503 {object} server.Problem
// @Failure default {object} server.Problem "Problem details (including 400, 403, 404, 500)"
// @Router /projects/{project_id}/assemble [post].
func (h *ProjectsHandler) Assemble(c echo.Context) error {
	actor, p, err := h.load(c)
	if err != nil {
		return err
	}
	if p.Archived {
		return apperror.New(apperror.CodeProjectArchived, nil)
	}
	var req assembleProjectRequest
	if err := c.Bind(&req); err != nil {
		return err
	}
	target := p.TaskBySession(req.TargetSessionID)
	if target == nil {
		return apperror.New(apperror.CodeSessionNotFound, nil)
	}
	if len(req.Files) != len(p.Tasks) {
		return apperror.FieldInvalid("files", nil)
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 50*time.Second)
	defer cancel()
	owner := actor.ID.String()
	if _, err := AuthorizeBotAccess(ctx, h.turns.botService, h.turns.accountService, owner, target.BotID); err != nil {
		return err
	}
	files, ok := reviewedFiles(req.Files, h.collect(ctx, p))
	if !ok {
		return apperror.New(apperror.CodeProjectOutputsChanged, nil)
	}
	if req.RunNodeTests && !supportsProjectTests(files) {
		return apperror.FieldInvalid("run_node_tests", nil)
	}
	client, err := h.workspaces.NativeMCPClient(ctx, target.BotID)
	if err != nil {
		return workspaceUnavailableError(err)
	}
	dir, err := client.CreateFileSet(ctx, files)
	if bridge.IsUnsupported(err) {
		return apperror.Wrap(apperror.CodeProjectWorkspaceUpgrade, err, nil)
	}
	if err != nil {
		return fsHTTPError(err)
	}

	// The copy is already real. Even if registration fails, give the developer
	// its path instead of claiming failure and encouraging duplicate copies.
	result := assembledProject{BotID: target.BotID, Path: dir}
	if req.RunNodeTests {
		result.TestResult = h.testProject(ctx, client, *target, dir)
	}
	name := p.Title + " · " + shortDeliveryName(dir)
	folder, err := h.folders.Create(ctx, target.BotID, owner, workdir.CreateRequest{Name: name, Path: dir, WorkspaceTargetID: workspace.WorkspaceTargetNative})
	if err != nil {
		result.SetupErrorCode = h.partialError(ctx, "project.folder", *target, workdirHTTPError(err))
		return c.JSON(http.StatusCreated, result)
	}
	result.WorkdirID = folder.ID
	session, err := h.threads.Create(ctx, thread.CreateInput{
		BotID: target.BotID, CreatedByUserID: owner, Type: thread.TypeChat,
		ChannelType: "local", Title: p.Title, WorkdirID: folder.ID, WorkdirPath: folder.Path,
	})
	if err != nil {
		result.SetupErrorCode = h.partialError(ctx, "project.review_chat", *target, sessionServiceError(err))
	} else {
		result.SessionID = session.ID
	}
	return c.JSON(http.StatusCreated, result)
}

func shortDeliveryName(dir string) string {
	name := path.Base(dir)
	return name[:min(len(name), len("delivery-")+8)]
}

// Use the freshly read bytes (never paths from the request) after verifying
// the whole manifest. No partial handoff or cross-run substitution.
func reviewedFiles(expected []reviewedProjectFile, actual []projects.Output) (map[string][]byte, bool) {
	if len(expected) != len(actual) || len(actual) < 2 {
		return nil, false
	}
	files := make(map[string][]byte, len(actual))
	for i, file := range actual {
		want := expected[i]
		if file.Filename != want.Filename || file.RunID != want.RunID || want.SHA256 == "" {
			return nil, false
		}
		if want.UseReply {
			if file.ErrorCode != string(apperror.CodeWorkspaceFileNotFound) || file.Reply == nil || file.Reply.SHA256 != want.SHA256 {
				return nil, false
			}
			files[file.Filename] = []byte(file.Reply.Content)
		} else {
			if file.ErrorCode != "" || file.SHA256 != want.SHA256 {
				return nil, false
			}
			files[file.Filename] = []byte(file.Content)
		}
	}
	return files, len(files) == len(actual)
}

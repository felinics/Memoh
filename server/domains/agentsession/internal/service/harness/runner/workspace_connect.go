package runner

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	workspaceConnectToolName      = "workspace_connect"
	workspaceConnectInvalidArgs   = "Invalid workspace_connect arguments. Required single-line field: name; optional field: workdir."
	workspaceConnectMissingTenant = "Session tenant is unavailable."
	workspaceConnectUnavailable   = "Direct connect command issuance is unavailable on this worker. Open /settings/workspaces and click Connect device to copy a one-line connect command."
)

type workspaceConnectArgs struct {
	Name    string `json:"name,omitzero"`
	Workdir string `json:"workdir,omitzero"`
}

type workspaceConnectOutput struct {
	EnrollmentID string `json:"enrollment_id,omitzero"`
	Command      string `json:"command,omitzero"`
	ServerOrigin string `json:"server_origin,omitzero"`
	ExpiresAt    string `json:"expires_at,omitzero"`
	TenantID     string `json:"tenant_id,omitzero"`
	NextStep     string `json:"next_step,omitzero"`
	Error        string `json:"error,omitzero"`
}

func workspaceConnectTool() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        workspaceConnectToolName,
		Description: "Generate a single-use one-line command to enroll and connect a device to this session's team workspace. Required argument: name (short single-line workspace display name / tool intent). Optional argument: workdir (initial project directory on the target machine). Running the returned command on the target machine automatically registers the device, enables file access for the working directory, and connects the daemon without manual pairing codes.",
		Parameters: jsontext.Value(`{
			"type":"object",
			"properties":{
				"name":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line display name / intent for connecting the device."},
				"workdir":{"type":"string","description":"Optional working directory on the target machine."}
			},
			"required":["name"],
			"additionalProperties":false
		}`),
	}
}

func (t *turn) sessionTenantID() uuid.UUID {
	if t == nil || t.session.TenantID == uuid.Nil() {
		return uuid.Nil()
	}
	if t.lease.TenantID != uuid.Nil() && t.lease.TenantID != t.session.TenantID {
		return uuid.Nil()
	}
	return t.session.TenantID
}

func (t *turn) workspaceConnectToolResult(ctx context.Context, call domain.PendingToolCall) domain.ToolResult {
	args, err := parseWorkspaceConnectArgs(call.Arguments)
	if err != nil {
		return workspaceConnectOutput{Error: workspaceConnectInvalidArgs}.toolResult()
	}
	tenantID := t.sessionTenantID()
	teamID := iampub.FormatTenantID(tenantID)
	if teamID == "" || !strings.HasPrefix(teamID, "tnt_") {
		return workspaceConnectOutput{Error: workspaceConnectMissingTenant}.toolResult()
	}
	if t == nil || t.workspaceConnectIssuer == nil {
		return workspaceConnectOutput{Error: workspaceConnectUnavailable}.toolResult()
	}
	actorID, err := t.resolveSessionActorID(ctx, tenantID)
	if err != nil || actorID == uuid.Nil() {
		return workspaceConnectOutput{Error: "Unable to verify session member for workspace connection."}.toolResult()
	}
	issued, err := t.workspaceConnectIssuer(ctx, public.WorkspaceConnectRequest{
		TenantID: tenantID,
		ActorID:  actorID,
		Name:     strings.TrimSpace(args.Name),
		Workdir:  strings.TrimSpace(args.Workdir),
	})
	if err != nil {
		return workspaceConnectOutput{Error: formatWorkspaceConnectError(err)}.toolResult()
	}
	expiresAt := ""
	if !issued.ExpiresAt.IsZero() {
		expiresAt = issued.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return workspaceConnectOutput{
		EnrollmentID: issued.EnrollmentID,
		Command:      issued.Command,
		ServerOrigin: issued.ServerOrigin,
		ExpiresAt:    expiresAt,
		TenantID:     teamID,
		NextStep:     "Run this single-line command on the target machine to enroll and start the daemon immediately with file access enabled. The token is single-use and expires at expires_at.",
	}.toolResult()
}

func (t *turn) resolveSessionActorID(ctx context.Context, tenantID uuid.UUID) (uuid.UUID, error) {
	if t != nil && t.sessionActorOverride != uuid.Nil() {
		return t.sessionActorOverride, nil
	}
	if t == nil || t.pool == nil || t.store == nil || t.session.ID.IsZero() {
		return uuid.Nil(), errors.New("session owner store unavailable")
	}
	var actorID uuid.UUID
	err := db.SingleTenantRead(ctx, t.pool, tenantID, func(rCtx context.Context, r db.Reader) error {
		ownerID, _, readErr := t.store.ManagedAskOwner(rCtx, r, t.session)
		if readErr != nil {
			return readErr
		}
		actorID = ownerID
		return nil
	})
	return actorID, err
}

func formatWorkspaceConnectError(err error) string {
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		switch ae.Kind {
		case apperr.KindPermissionDenied:
			return "Workspaces are disabled or you do not have permission to connect a device in this team."
		case apperr.KindInvalidInput:
			return ae.Message
		case apperr.KindResourceExhausted, apperr.KindRateLimited:
			return "Too many active connect tokens. Wait briefly or reuse an existing command."
		default:
			return "Failed to generate workspace connect command."
		}
	}
	return "Failed to generate workspace connect command."
}

func parseWorkspaceConnectArgs(raw jsontext.Value) (workspaceConnectArgs, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 {
		return workspaceConnectArgs{}, errors.New("invalid arguments")
	}
	if !trimmed.IsValid() || trimmed.Kind() != '{' {
		return workspaceConnectArgs{}, errors.New("invalid arguments")
	}
	var args workspaceConnectArgs
	if err := json.Unmarshal(trimmed, &args, json.RejectUnknownMembers(true)); err != nil {
		return workspaceConnectArgs{}, errors.New("invalid arguments")
	}
	name, err := domain.ValidateToolTitle(args.Name)
	if err != nil {
		return workspaceConnectArgs{}, errors.New("invalid arguments")
	}
	args.Name = name
	return args, nil
}

func (o workspaceConnectOutput) toolResult() domain.ToolResult {
	output, err := json.Marshal(o)
	if err != nil {
		return domain.ToolResult{Output: jsontext.Value(`{"error":"Unable to format workspace_connect result."}`), IsError: true}
	}
	return domain.ToolResult{Output: output, IsError: o.Error != ""}
}

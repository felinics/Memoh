package runner

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	workspaceConnectToolName      = domain.WorkspaceConnectToolName
	workspaceConnectInvalidArgs   = "Invalid workspace_connect arguments. Required single-line field: name; optional fields: workdir and powershell."
	workspaceConnectMissingTenant = "Session tenant is unavailable."
	workspaceConnectUnavailable   = "Connect instructions are unavailable on this worker. Open Settings → Workspaces → Connect device to copy the npm setup command and generate a one-time code."
	workspaceConnectFailed        = "Failed to generate workspace connect instructions."
)

type workspaceConnectOutput struct {
	Command      string `json:"command,omitzero"`
	ServerOrigin string `json:"server_origin,omitzero"`
	TenantID     string `json:"tenant_id,omitzero"`
	NextStep     string `json:"next_step,omitzero"`
	Error        string `json:"error,omitzero"`
}

func workspaceConnectTool() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        workspaceConnectToolName,
		Description: "Return secret-free npm installation and memoh setup instructions for connecting a private workspace. This tool never creates an enrollment or returns a one-time connection code. Required argument: name (short single-line tool intent label). Optional: workdir (project directory on the target machine), powershell (true for Windows PowerShell; defaults to a POSIX shell). Never ask the user to send a connection code in chat, never extract or replay a code from chat history, never run memoh setup inside a managed session, and remind the user to check registration and online status separately.",
		Parameters: jsontext.Value(`{
			"type":"object",
			"properties":{
				"name":{"type":"string","minLength":1,"maxLength":120,"description":"Short, specific, single-line intent label for connecting the device."},
				"workdir":{"type":"string","description":"Optional working directory on the target machine."},
				"powershell":{"type":"boolean","description":"Return the Windows PowerShell command."}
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
	args, err := domain.ParseWorkspaceConnectArgs(call.Arguments)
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
		SessionID:   t.session.ID,
		InstanceID:  call.InstanceID,
		WorkerFence: t.lease.WorkerFence(),
		TenantID:    tenantID,
		ActorID:     actorID,
		Name:        args.Name,
		Workdir:     args.Workdir,
		PowerShell:  args.PowerShell,
	})
	if err != nil {
		return workspaceConnectOutput{Error: formatWorkspaceConnectError(err)}.toolResult()
	}
	if !validAgentConnectOutput(issued, args) {
		return workspaceConnectOutput{Error: workspaceConnectFailed}.toolResult()
	}
	return workspaceConnectOutput{
		Command:      issued.Command,
		ServerOrigin: issued.ServerOrigin,
		TenantID:     teamID,
		NextStep:     connectcommand.AgentNextStep,
	}.toolResult()
}

func validAgentConnectOutput(issued public.WorkspaceConnectCommand, args domain.WorkspaceConnectArgs) bool {
	if issued.EnrollmentID != "" || !issued.ExpiresAt.IsZero() {
		return false
	}
	if connectcommand.ContainsSecretMarker(issued.Command) || connectcommand.ContainsSecretMarker(issued.Name) {
		return false
	}
	expected, err := connectcommand.Format(issued.ServerOrigin, args.Workdir, false, args.PowerShell)
	return err == nil && issued.Command == expected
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
			return "You do not have permission to connect a device in this team."
		case apperr.KindInvalidInput:
			return ae.Message
		default:
			return workspaceConnectFailed
		}
	}
	return workspaceConnectFailed
}

func (o workspaceConnectOutput) toolResult() domain.ToolResult {
	output, err := json.Marshal(o)
	if err != nil {
		return domain.ToolResult{Output: jsontext.Value(`{"error":"Unable to format workspace_connect result."}`), IsError: true}
	}
	return domain.ToolResult{Output: output, IsError: o.Error != ""}
}

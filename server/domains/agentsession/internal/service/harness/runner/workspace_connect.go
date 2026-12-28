package runner

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

const (
	workspaceConnectToolName          = "workspace_connect"
	workspaceConnectServerPlaceholder = "<https-origin>"
	workspaceConnectInvalidArgs       = "workspace_connect accepts no arguments."
	workspaceConnectMissingTenant     = "Session tenant is unavailable."
)

type workspaceConnectOutput struct {
	Command    string `json:"command,omitzero"`
	TenantID   string `json:"tenant_id,omitzero"`
	ServerHint string `json:"server_hint,omitzero"`
	NextStep   string `json:"next_step,omitzero"`
	Error      string `json:"error,omitzero"`
}

func workspaceConnectTool() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        workspaceConnectToolName,
		Description: "Return a secret-free command template and instructions for this session's team only. Takes no arguments. This tool does not check or claim that workspaces are enabled or available, that a pairing request exists, or that any device is online. Tell the human to confirm in /settings/workspaces that workspaces are enabled for this team (if disabled, contact a team administrator), fill in the trusted HTTPS server origin, and run the command interactively on the target device outside any workspace shell; the owner selects an absolute working directory (defaulting to the current directory, without auto-confirm) and approves pairing in /settings/workspaces from a trusted browser. Never ask for or send pairing codes, proofs, or machine credentials to the model. Never approves pairings, reads user configuration or internal URLs, executes commands, or changes the session's workspace binding.",
		Parameters: jsontext.Value(`{
			"type":"object",
			"properties":{},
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

func workspaceConnectToolResult(tenantID uuid.UUID, call domain.PendingToolCall) domain.ToolResult {
	if err := parseWorkspaceConnectArgs(call.Arguments); err != nil {
		return workspaceConnectOutput{Error: workspaceConnectInvalidArgs}.toolResult()
	}
	teamID := iampub.FormatTenantID(tenantID)
	if teamID == "" || !strings.HasPrefix(teamID, "tnt_") {
		return workspaceConnectOutput{Error: workspaceConnectMissingTenant}.toolResult()
	}
	return workspaceConnectOutput{
		Command:    "memoh-client daemon connect --server " + workspaceConnectServerPlaceholder + " --team " + teamID,
		TenantID:   teamID,
		ServerHint: "Replace " + workspaceConnectServerPlaceholder + " with the trusted HTTPS origin of this Memoh server; do not supply an internal address or credentials.",
		NextStep:   "This only provides instructions for this session's team and does not mean workspaces are enabled or available, that a pairing request has been started, or that any device is online. First confirm in /settings/workspaces that workspaces are enabled for this team; if disabled, contact a team administrator. Then ask the machine owner to run this command in a private interactive terminal outside any workspace shell, choose an absolute working directory (defaulting to the current directory; no auto-confirm flags), and approve the pairing request in /settings/workspaces from a trusted browser. Never send pairing codes, proofs, or machine credentials to the model.",
	}.toolResult()
}

func parseWorkspaceConnectArgs(raw jsontext.Value) error {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	if len(trimmed) == 0 {
		return nil
	}
	if !trimmed.IsValid() || trimmed.Kind() != '{' {
		return errors.New("invalid arguments")
	}
	var args struct{}
	if err := json.Unmarshal(trimmed, &args, json.RejectUnknownMembers(true)); err != nil {
		return errors.New("invalid arguments")
	}
	return nil
}

func (o workspaceConnectOutput) toolResult() domain.ToolResult {
	output, err := json.Marshal(o)
	if err != nil {
		return domain.ToolResult{Output: jsontext.Value(`{"error":"Unable to format workspace_connect result."}`), IsError: true}
	}
	return domain.ToolResult{Output: output, IsError: o.Error != ""}
}

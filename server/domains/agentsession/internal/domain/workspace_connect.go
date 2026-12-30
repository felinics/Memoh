package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/felinics/memoh/v2/cli/connectcommand"
)

const WorkspaceConnectToolName = "workspace_connect"

type WorkspaceConnectArgs struct {
	Name       string `json:"name,omitzero"`
	Workdir    string `json:"workdir,omitzero"`
	PowerShell bool   `json:"powershell,omitzero"`
}

// ParseWorkspaceConnectArgs applies the same rules to local and persisted calls.
func ParseWorkspaceConnectArgs(raw jsontext.Value) (WorkspaceConnectArgs, error) {
	trimmed := jsontext.Value(bytes.TrimSpace(raw))
	var args WorkspaceConnectArgs
	if !trimmed.IsValid() || trimmed.Kind() != '{' || json.Unmarshal(trimmed, &args, json.RejectUnknownMembers(true)) != nil {
		return WorkspaceConnectArgs{}, errors.New("invalid arguments")
	}
	name, err := ValidateToolTitle(args.Name)
	if err != nil || connectcommand.ContainsSecretMarker(name) {
		return WorkspaceConnectArgs{}, errors.New("invalid arguments")
	}
	workdir, err := connectcommand.ValidateWorkdir(args.Workdir)
	if err != nil {
		return WorkspaceConnectArgs{}, errors.New("invalid arguments")
	}
	args.Name = name
	args.Workdir = workdir
	return args, nil
}

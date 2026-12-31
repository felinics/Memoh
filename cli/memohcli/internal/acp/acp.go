package acp

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	flagID          = "id"
	flagName        = "name"
	flagEnabled     = "enabled"
	flagScope       = "scope"
	flagTargetScope = "target-scope"
	flagEnv         = "env"
	flagCommand     = "command"
	flagArg         = "arg"
	flagDefault     = "default"
	flagCwd         = "cwd"
	flagProbe       = "probe"
	flagCached      = "cached"
	flagMaxAge      = "max-age"

	descClientID    = "ACP client provider ID (llmp_...)"
	fieldProviderID = "provider_id"
	scopeTenant     = "tenant"
	labelUnknown    = "unknown"
)

// NewCommand builds the Kodex-aligned `memoh acp` command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	clientCmd := &clikit.Command{
		Name:  "client",
		Short: "Manage external ACP client providers",
	}
	clientCmd.Add(
		clientListCommand(rt),
		clientGetCommand(rt),
		clientAddCommand(rt),
		clientUpdateCommand(rt),
		clientProbeCommand(rt),
		clientUsageCommand(rt),
		clientDeleteCommand(rt),
		clientTransferScopeCommand(rt),
	)
	cmd := &clikit.Command{
		Name:  "acp",
		Short: "Manage ACP environments and external ACP clients",
	}
	cmd.Add(
		envsCommand(rt),
		clientCmd,
	)
	return cmd
}

func providerClient(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) (llmrequestsv1connect.LlmProviderServiceClient, error) {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return nil, err
	}
	return llmrequestsv1connect.NewLlmProviderServiceClient(rpc.Conn()), nil
}

func envsCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:        "envs",
		Short:       "List workspaces eligible to host ACP clients",
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			cli, err := providerClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			res, err := cli.ListAcpEnvironments(ctx, &llmrequestsv1.ListAcpEnvironmentsRequest{})
			if err != nil {
				return err
			}
			rows := make([][]string, 0, len(res.GetItems()))
			for _, env := range res.GetItems() {
				rows = append(rows, []string{
					env.GetWorkspaceId(),
					env.GetName(),
					strconv.FormatBool(env.GetOnline()),
					strconv.FormatBool(env.GetSupportsAcp()),
				})
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Table{
					Columns: []string{"WORKSPACE_ID", "NAME", "ONLINE", "SUPPORTS_ACP"},
					Rows:    rows,
				},
			})
		},
	}
}

func clientListCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "list",
		Short: "List configured ACP clients",
		Flags: []clikit.FlagSpec{
			{Name: flagEnabled, Type: clikit.FlagExplicitBool, Description: "Filter by enabled state (true|false)"},
			{Name: flagScope, Type: clikit.FlagString, Description: "Filter by ownership scope (user|tenant)"},
			{Name: "page-size", Type: clikit.FlagInt32, Description: "Maximum items per page"},
			{Name: "page-token", Type: clikit.FlagString, Description: "Opaque pagination token"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runClientList(ctx, rt, inv)
		},
	}
}

func runClientList(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	scope, err := parseOptionalScope(inv.String(flagScope))
	if err != nil {
		return err
	}
	cli, err := providerClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	req := &llmrequestsv1.ListProvidersRequest{
		Protocol:   llmrequestsv1.Protocol_PROTOCOL_ACP,
		OwnerScope: scope,
		PageSize:   inv.Int32("page-size"),
		PageToken:  inv.String("page-token"),
	}
	if inv.FlagSet(flagEnabled) {
		v := inv.Bool(flagEnabled)
		req.Enabled = &v
	}
	res, err := cli.ListProviders(ctx, req)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(res.GetItems()))
	for _, item := range res.GetItems() {
		rows = append(rows, formatClientListRow(item))
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: clikit.Table{
			Columns: []string{"ID", "NAME", "SCOPE", "ENVIRONMENT", "ONLINE", "PROBE", "OPTIONS", "ENABLED"},
			Rows:    rows,
		},
	})
}

func formatClientListRow(item *llmrequestsv1.LlmProvider) []string {
	cfg := item.GetAcp()
	envLabel := cfg.GetEnvironmentId()
	if name := cfg.GetEnvironmentName(); name != "" {
		envLabel = name + " (" + cfg.GetEnvironmentId() + ")"
	}
	online := labelUnknown
	if cfg.EnvironmentOnline != nil {
		online = strconv.FormatBool(cfg.GetEnvironmentOnline())
	}
	return []string{
		item.GetId(),
		item.GetDisplayName(),
		formatOwnerScope(item.GetOwnerScope()),
		envLabel,
		online,
		formatProbeHealth(cfg.GetLastProbe().GetStatus()),
		strconv.Itoa(len(cfg.GetCachedConfigOptions())),
		strconv.FormatBool(item.GetEnabled()),
	}
}

func clientGetCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "get",
		Short: "Inspect one ACP client configuration, capabilities, and probe status",
		Args:  []clikit.ArgSpec{{Name: flagID, Description: descClientID}},
		Flags: []clikit.FlagSpec{
			{Name: flagID, Type: clikit.FlagString, Description: descClientID},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			id, err := resolveProviderID(inv)
			if err != nil {
				return err
			}
			cli, err := providerClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			res, err := cli.GetProvider(ctx, &llmrequestsv1.GetProviderRequest{ProviderId: id})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: formatACPProviderFields(res.GetProvider()),
			})
		},
	}
}

func clientAddCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "add",
		Short: "Register a new ACP client bound to a workspace",
		Flags: []clikit.FlagSpec{
			{Name: flagName, Type: clikit.FlagString, Required: true, Description: "Display name for the ACP client"},
			{Name: flagEnv, Type: clikit.FlagString, Required: true, Description: "Workspace ID (wks_...) or unique workspace name"},
			{Name: flagCommand, Type: clikit.FlagString, Required: true, Description: "Executable name or path on the workspace"},
			{Name: flagArg, Type: clikit.FlagStringList, Description: "Command-line argument (repeatable)"},
			{Name: "model", Type: clikit.FlagString, Description: "Optional default model override"},
			{Name: flagDefault, Type: clikit.FlagStringList, Description: "Default ACP config override as KEY=VALUE (repeatable)"},
			{Name: flagProbe, Type: clikit.FlagBool, Description: "Probe the ACP client immediately after registration"},
			{Name: flagCwd, Type: clikit.FlagString, Description: "Optional probe working directory (with --probe)"},
			{Name: flagScope, Type: clikit.FlagString, Description: "Ownership scope: user or tenant (default: tenant)"},
			{Name: "disabled", Type: clikit.FlagBool, Description: "Create the ACP client in disabled state"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runClientAdd(ctx, rt, inv)
		},
	}
}

func runClientAdd(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	scope, err := parseOptionalScope(inv.String(flagScope))
	if err != nil {
		return err
	}
	defaults, err := parseKeyValues(inv.Strings(flagDefault), flagDefault)
	if err != nil {
		return err
	}
	if model := strings.TrimSpace(inv.String("model")); model != "" {
		defaults["model"] = model
	}
	cli, err := providerClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	wsID, err := resolveEnvironmentID(ctx, cli, inv.String(flagEnv))
	if err != nil {
		return err
	}
	if err = rt.VerifyRevision(ctx, inv); err != nil {
		return err
	}
	enabled := !inv.Bool("disabled")
	created, err := cli.CreateProvider(ctx, &llmrequestsv1.CreateProviderRequest{
		DisplayName: inv.String(flagName),
		OwnerScope:  scope,
		AuthMode:    llmrequestsv1.AuthMode_AUTH_MODE_NONE,
		Enabled:     &enabled,
		ProtocolConfig: &llmrequestsv1.CreateProviderRequest_Acp{
			Acp: &llmrequestsv1.AcpProviderConfig{
				EnvironmentId:          wsID,
				Command:                inv.String(flagCommand),
				Args:                   inv.Strings(flagArg),
				DefaultConfigOverrides: defaults,
			},
		},
	})
	if err != nil {
		return err
	}
	provider := created.GetProvider()
	if inv.Bool(flagProbe) {
		probed, probeErr := cli.ProbeAcpProvider(ctx, &llmrequestsv1.ProbeAcpProviderRequest{
			ProviderId:       provider.GetId(),
			WorkingDirectory: strings.TrimSpace(inv.String(flagCwd)),
		})
		if probeErr != nil {
			return fmt.Errorf("ACP client %s was saved, but probing failed: %w", provider.GetId(), probeErr)
		}
		provider = probed.GetProvider()
	}
	return inv.Print(clikit.Result{
		Data: provider,
		View: formatACPProviderFields(provider),
	})
}

func clientUpdateCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "update",
		Short: "Update an existing ACP client configuration",
		Args:  []clikit.ArgSpec{{Name: flagID, Description: descClientID}},
		Flags: []clikit.FlagSpec{
			{Name: flagID, Type: clikit.FlagString, Description: descClientID},
			{Name: flagName, Type: clikit.FlagString, Description: "Updated display name"},
			{Name: flagCommand, Type: clikit.FlagString, Description: "Updated executable command"},
			{Name: flagArg, Type: clikit.FlagStringList, Description: "Replace command arguments (repeatable)"},
			{Name: "clear-args", Type: clikit.FlagBool, Description: "Clear all command arguments"},
			{Name: flagDefault, Type: clikit.FlagStringList, Description: "Set default ACP config override as KEY=VALUE (repeatable)"},
			{Name: "clear-defaults", Type: clikit.FlagBool, Description: "Clear existing default config overrides before applying --default"},
			{Name: flagEnabled, Type: clikit.FlagExplicitBool, Description: "Enable or disable the ACP client (true|false)"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runClientUpdate(ctx, rt, inv)
		},
	}
}

func runClientUpdate(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	id, err := resolveProviderID(inv)
	if err != nil {
		return err
	}
	if inv.FlagSet(flagArg) && inv.Bool("clear-args") {
		return clikit.Usagef("--arg and --clear-args cannot be combined")
	}
	cli, err := providerClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	curResp, err := cli.GetProvider(ctx, &llmrequestsv1.GetProviderRequest{ProviderId: id})
	if err != nil {
		return err
	}
	curACP := curResp.GetProvider().GetAcp()
	if curACP == nil {
		return clikit.Usagef("provider %s is not an ACP client", id)
	}
	req, err := buildClientUpdateRequest(inv, id, curACP)
	if err != nil {
		return err
	}
	if err = rt.VerifyRevision(ctx, inv); err != nil {
		return err
	}
	updated, err := cli.UpdateProvider(ctx, req)
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: updated,
		View: formatACPProviderFields(updated.GetProvider()),
	})
}

func buildClientUpdateRequest(
	inv *clikit.Invocation,
	id string,
	curACP *llmrequestsv1.AcpProviderConfig,
) (*llmrequestsv1.UpdateProviderRequest, error) {
	req := &llmrequestsv1.UpdateProviderRequest{ProviderId: id}
	if inv.FlagSet(flagName) {
		name := inv.String(flagName)
		req.DisplayName = &name
	}
	if inv.FlagSet(flagEnabled) {
		v := inv.Bool(flagEnabled)
		req.Enabled = &v
	}
	if !acpConfigUpdateRequested(inv) {
		return req, nil
	}
	nextACP, err := mergeUpdatedACPConfig(inv, curACP)
	if err != nil {
		return nil, err
	}
	req.ProtocolConfig = &llmrequestsv1.UpdateProviderRequest_Acp{Acp: nextACP}
	return req, nil
}

func acpConfigUpdateRequested(inv *clikit.Invocation) bool {
	return inv.FlagSet(flagCommand) || inv.FlagSet(flagArg) || inv.Bool("clear-args") ||
		inv.FlagSet(flagDefault) || inv.Bool("clear-defaults")
}

func mergeUpdatedACPConfig(inv *clikit.Invocation, curACP *llmrequestsv1.AcpProviderConfig) (*llmrequestsv1.AcpProviderConfig, error) {
	defaults := maps.Clone(curACP.GetDefaultConfigOverrides())
	if inv.Bool("clear-defaults") {
		defaults = nil
	}
	if inv.FlagSet(flagDefault) {
		parsed, err := parseKeyValues(inv.Strings(flagDefault), flagDefault)
		if err != nil {
			return nil, err
		}
		if defaults == nil {
			defaults = make(map[string]string, len(parsed))
		}
		maps.Copy(defaults, parsed)
	}
	args := slices.Clone(curACP.GetArgs())
	if inv.Bool("clear-args") {
		args = nil
	} else if inv.FlagSet(flagArg) {
		args = inv.Strings(flagArg)
	}
	command := curACP.GetCommand()
	if inv.FlagSet(flagCommand) {
		command = inv.String(flagCommand)
	}
	return &llmrequestsv1.AcpProviderConfig{
		EnvironmentId:          curACP.GetEnvironmentId(),
		Command:                command,
		Args:                   args,
		DefaultConfigOverrides: defaults,
		CachedConfigOptions:    curACP.GetCachedConfigOptions(),
	}, nil
}

func clientProbeCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "probe",
		Short: "Probe an ACP client on its bound workspace and cache discovered options",
		Args:  []clikit.ArgSpec{{Name: flagID, Description: descClientID}},
		Flags: []clikit.FlagSpec{
			{Name: flagID, Type: clikit.FlagString, Description: descClientID},
			{Name: flagCwd, Type: clikit.FlagString, Description: "Optional working directory relative to workspace root"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			id, err := resolveProviderID(inv)
			if err != nil {
				return err
			}
			cli, err := providerClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			res, err := cli.ProbeAcpProvider(ctx, &llmrequestsv1.ProbeAcpProviderRequest{
				ProviderId:       id,
				WorkingDirectory: strings.TrimSpace(inv.String(flagCwd)),
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: formatACPProviderFields(res.GetProvider()),
			})
		},
	}
}

func clientUsageCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "usage",
		Short: "Inspect cached or refreshed usage statistics for an ACP client",
		Args:  []clikit.ArgSpec{{Name: flagID, Description: descClientID}},
		Flags: []clikit.FlagSpec{
			{Name: flagID, Type: clikit.FlagString, Description: descClientID},
			{Name: flagCached, Type: clikit.FlagBool, Description: "Return cached usage without triggering a refresh"},
			{Name: flagMaxAge, Type: clikit.FlagInt64, Description: "Reuse cached usage younger than SECONDS"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runClientUsage(ctx, rt, inv)
		},
	}
}

func runClientUsage(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	id, err := resolveProviderID(inv)
	if err != nil {
		return err
	}
	if inv.Bool(flagCached) && inv.FlagSet(flagMaxAge) {
		return clikit.Usagef("--cached and --max-age cannot be combined")
	}
	req := &llmrequestsv1.GetAcpClientUsageRequest{
		ProviderId: id,
		Cached:     inv.Bool(flagCached),
	}
	if inv.FlagSet(flagMaxAge) {
		v := inv.Int64(flagMaxAge)
		if v < 0 {
			return clikit.Usagef("--max-age must be non-negative")
		}
		req.MaxAgeSeconds = &v
	}
	cli, err := providerClient(ctx, rt, inv)
	if err != nil {
		return err
	}
	res, err := cli.GetAcpClientUsage(ctx, req)
	if err != nil {
		return err
	}
	return inv.Print(clikit.Result{
		Data: res,
		View: formatACPUsageFields(res.GetUsage()),
	})
}

func formatACPUsageFields(u *llmrequestsv1.AcpClientUsage) clikit.Fields {
	fetchedAt := ""
	if u.GetFetchedAt() != nil {
		fetchedAt = u.GetFetchedAt().AsTime().UTC().Format("2006-01-02T15:04:05Z")
	}
	lastUsedAt := ""
	if u.GetLastUsedAt() != nil {
		lastUsedAt = u.GetLastUsedAt().AsTime().UTC().Format("2006-01-02T15:04:05Z")
	}
	return clikit.Fields{
		{Key: fieldProviderID, Value: u.GetProviderId()},
		{Key: "status", Value: formatUsageStatus(u.GetStatus())},
		{Key: "from_cache", Value: strconv.FormatBool(u.GetFromCache())},
		{Key: "fetched_at", Value: fetchedAt},
		{Key: "request_count", Value: strconv.FormatInt(u.GetRequestCount(), 10)},
		{Key: "input_tokens", Value: strconv.FormatInt(u.GetInputTokens(), 10)},
		{Key: "output_tokens", Value: strconv.FormatInt(u.GetOutputTokens(), 10)},
		{Key: "cached_tokens", Value: strconv.FormatInt(u.GetCachedTokens(), 10)},
		{Key: "reasoning_tokens", Value: strconv.FormatInt(u.GetReasoningTokens(), 10)},
		{Key: "total_tokens", Value: strconv.FormatInt(u.GetTotalTokens(), 10)},
		{Key: "last_used_at", Value: lastUsedAt},
	}
}

func clientDeleteCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "delete",
		Short: "Delete an ACP client configuration",
		Args:  []clikit.ArgSpec{{Name: flagID, Description: descClientID}},
		Flags: []clikit.FlagSpec{
			{Name: flagID, Type: clikit.FlagString, Description: descClientID},
		},
		Annotations: clikit.Annotations{Destructive: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			id, err := resolveProviderID(inv)
			if err != nil {
				return err
			}
			cli, err := providerClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			if _, err := cli.DeleteProvider(ctx, &llmrequestsv1.DeleteProviderRequest{ProviderId: id}); err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: map[string]any{fieldProviderID: id, "deleted": true},
				View: clikit.Fields{
					{Key: fieldProviderID, Value: id},
					{Key: "deleted", Value: "true"},
				},
			})
		},
	}
}

func clientTransferScopeCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "transfer-scope",
		Short: "Transfer an ACP client between personal user scope and team tenant scope",
		Args:  []clikit.ArgSpec{{Name: flagID, Description: descClientID}},
		Flags: []clikit.FlagSpec{
			{Name: flagID, Type: clikit.FlagString, Description: descClientID},
			{Name: flagTargetScope, Type: clikit.FlagString, Required: true, Description: "Target ownership scope (user|tenant)"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			id, err := resolveProviderID(inv)
			if err != nil {
				return err
			}
			target, err := parseRequiredScope(inv.String(flagTargetScope))
			if err != nil {
				return err
			}
			cli, err := providerClient(ctx, rt, inv)
			if err != nil {
				return err
			}
			res, err := cli.TransferProviderScope(ctx, &llmrequestsv1.TransferProviderScopeRequest{
				ProviderId:  id,
				TargetScope: target,
			})
			if err != nil {
				return err
			}
			p := res.GetProvider()
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: "id", Value: p.GetId()},
					{Key: "name", Value: p.GetDisplayName()},
					{Key: "owner_scope", Value: formatOwnerScope(p.GetOwnerScope())},
					{Key: "changed", Value: strconv.FormatBool(res.GetChanged())},
				},
			})
		},
	}
}

func resolveProviderID(inv *clikit.Invocation) (string, error) {
	flagVal := strings.TrimSpace(inv.String(flagID))
	argVal := ""
	if len(inv.Args) > 0 {
		argVal = strings.TrimSpace(inv.Args[0])
	}
	if flagVal != "" && argVal != "" && flagVal != argVal {
		return "", clikit.Usagef("pass provider ID either as positional argument or via --id, not both")
	}
	id := flagVal
	if id == "" {
		id = argVal
	}
	if id == "" {
		return "", clikit.Usagef("ACP client provider ID is required (--id <llmp_...>)")
	}
	return id, nil
}

func resolveEnvironmentID(ctx context.Context, cli llmrequestsv1connect.LlmProviderServiceClient, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", clikit.Usagef("--env is required")
	}
	if strings.HasPrefix(trimmed, "wks_") {
		return trimmed, nil
	}
	res, err := cli.ListAcpEnvironments(ctx, &llmrequestsv1.ListAcpEnvironmentsRequest{})
	if err != nil {
		return "", err
	}
	var matched []string
	for _, env := range res.GetItems() {
		if strings.EqualFold(strings.TrimSpace(env.GetName()), trimmed) {
			matched = append(matched, env.GetWorkspaceId())
		}
	}
	switch len(matched) {
	case 1:
		return matched[0], nil
	case 0:
		return "", clikit.Usagef("workspace %q not found; run `memoh acp envs` to list available workspaces", trimmed)
	default:
		return "", clikit.Usagef("workspace name %q is ambiguous; pass the workspace ID (wks_...) instead", trimmed)
	}
}

func parseOptionalScope(raw string) (llmrequestsv1.OwnerScope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_UNSPECIFIED, nil
	case scopeTenant:
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_TENANT, nil
	case "user":
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_USER, nil
	default:
		return llmrequestsv1.OwnerScope_OWNER_SCOPE_UNSPECIFIED, clikit.Usagef("invalid scope %q: expected user or tenant", raw)
	}
}

func parseRequiredScope(raw string) (llmrequestsv1.OwnerScope, error) {
	s, err := parseOptionalScope(raw)
	if err != nil {
		return s, err
	}
	if s == llmrequestsv1.OwnerScope_OWNER_SCOPE_UNSPECIFIED {
		return s, clikit.Usagef("--target-scope must be user or tenant")
	}
	return s, nil
}

func parseKeyValues(entries []string, flagName string) (map[string]string, error) {
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, clikit.Usagef("invalid --%s %q: expected KEY=VALUE", flagName, entry)
		}
		out[k] = strings.TrimSpace(v)
	}
	return out, nil
}

func formatACPProviderFields(p *llmrequestsv1.LlmProvider) clikit.Fields {
	cfg := p.GetAcp()
	fields := clikit.Fields{
		{Key: flagID, Value: p.GetId()},
		{Key: flagName, Value: p.GetDisplayName()},
		{Key: "owner_scope", Value: formatOwnerScope(p.GetOwnerScope())},
		{Key: flagEnabled, Value: strconv.FormatBool(p.GetEnabled())},
		{Key: "read_only", Value: strconv.FormatBool(p.GetReadOnly())},
	}
	if cfg == nil {
		return fields
	}
	return appendACPConfigFields(fields, cfg)
}

func appendACPConfigFields(fields clikit.Fields, cfg *llmrequestsv1.AcpProviderConfig) clikit.Fields {
	fields = append(fields,
		clikit.Field{Key: "environment_id", Value: cfg.GetEnvironmentId()},
		clikit.Field{Key: "environment_name", Value: cfg.GetEnvironmentName()},
		clikit.Field{Key: flagCommand, Value: cfg.GetCommand()},
		clikit.Field{Key: "args", Value: strings.Join(cfg.GetArgs(), " ")},
		clikit.Field{Key: "cached_options", Value: strconv.Itoa(len(cfg.GetCachedConfigOptions()))},
	)
	if cfg.EnvironmentOnline != nil {
		fields = append(fields, clikit.Field{Key: "environment_online", Value: strconv.FormatBool(cfg.GetEnvironmentOnline())})
	}
	if lp := cfg.GetLastProbe(); lp != nil {
		fields = append(fields,
			clikit.Field{Key: "probe_status", Value: formatProbeHealth(lp.GetStatus())},
			clikit.Field{Key: "probe_latency_ms", Value: strconv.FormatInt(lp.GetLatencyMs(), 10)},
		)
		if lp.GetMessage() != "" {
			fields = append(fields, clikit.Field{Key: "probe_message", Value: lp.GetMessage()})
		}
	}
	if caps := cfg.GetProbedCapabilities(); caps != nil {
		fields = append(fields,
			clikit.Field{Key: "supports_resume", Value: strconv.FormatBool(caps.GetSupportsResumeSession())},
			clikit.Field{Key: "supports_load", Value: strconv.FormatBool(caps.GetSupportsLoadSession())},
			clikit.Field{Key: "supports_compact", Value: strconv.FormatBool(caps.GetSupportsCompact())},
		)
	}
	return fields
}

func formatOwnerScope(s llmrequestsv1.OwnerScope) string {
	switch s {
	case llmrequestsv1.OwnerScope_OWNER_SCOPE_USER:
		return "user"
	case llmrequestsv1.OwnerScope_OWNER_SCOPE_TENANT:
		return scopeTenant
	default:
		return scopeTenant
	}
}

func formatProbeHealth(h llmrequestsv1.AcpProbeHealth) string {
	switch h {
	case llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_HEALTHY:
		return "healthy"
	case llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_FAILED:
		return "failed"
	case llmrequestsv1.AcpProbeHealth_ACP_PROBE_HEALTH_OFFLINE:
		return "offline"
	default:
		return labelUnknown
	}
}

func formatUsageStatus(s llmrequestsv1.AcpUsageStatus) string {
	switch s {
	case llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_IDLE:
		return "idle"
	case llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_AVAILABLE:
		return "available"
	case llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_UNAVAILABLE:
		return "unavailable"
	case llmrequestsv1.AcpUsageStatus_ACP_USAGE_STATUS_FAILED:
		return "failed"
	default:
		return labelUnknown
	}
}

package provider

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	llmrequestsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	modelSettingsColumn    = "model_settings"
	modelOverridesColumn   = "model_settings.model_overrides"
	emptyModelSettingsText = "{}"
)

// NewCommand builds the Kodex-aligned provider command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	client := func(ctx context.Context, inv *clikit.Invocation) (llmrequestsv1connect.LlmProviderServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return llmrequestsv1connect.NewLlmProviderServiceClient(rpc.Conn()), nil
	}
	readOnlyAuth := clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true})
	writeAuth := clikit.Annotate(clikit.Annotations{RequiresAuth: true})
	destructiveAuth := clikit.Annotate(clikit.Annotations{Destructive: true, RequiresAuth: true})

	modelsCmd := &clikit.Command{
		Name:  "models",
		Short: "Inspect and refresh provider model catalogs",
	}
	modelsCmd.Add(
		clikit.Unary("list", "List models for a provider", client, llmrequestsv1connect.LlmProviderServiceClient.GetModelCatalog,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), readOnlyAuth,
			clikit.Render(renderModelCatalog)),
		clikit.Unary("refresh", "Refresh cached model catalog for a provider", client, llmrequestsv1connect.LlmProviderServiceClient.RefreshModelCatalog,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), writeAuth,
			clikit.Render(renderRefreshModelCatalog)),
	)

	cmd := &clikit.Command{
		Name:  "provider",
		Short: "Manage LLM providers and model catalogs",
	}
	cmd.Add(
		clikit.Unary("list", "List configured LLM providers", client, llmrequestsv1connect.LlmProviderServiceClient.ListProviders,
			readOnlyAuth, clikit.Render(renderListProviders)),
		clikit.Unary("get", "Show details for an LLM provider", client, llmrequestsv1connect.LlmProviderServiceClient.GetProvider,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), readOnlyAuth,
			clikit.Render(renderGetProvider)),
		clikit.Unary("test", "Probe connectivity and model health for a provider", client, llmrequestsv1connect.LlmProviderServiceClient.ProbeProvider,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), writeAuth),
		clikit.Unary("transfer-scope", "Transfer provider ownership between user and tenant scope", client, llmrequestsv1connect.LlmProviderServiceClient.TransferProviderScope,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id", "target_scope"), writeAuth),
		clikit.Unary("delete", "Delete an LLM provider", client, llmrequestsv1connect.LlmProviderServiceClient.DeleteProvider,
			clikit.OptionalArgs("provider_id"), clikit.Require("provider_id"), destructiveAuth),
		modelsCmd,
	)
	return cmd
}

func renderListProviders(inv *clikit.Invocation, res *llmrequestsv1.ListProvidersResponse) error {
	if inv.JSON() {
		return inv.Print(clikit.Result{Data: res})
	}
	msg := res.ProtoReflect()
	itemsFD := msg.Descriptor().Fields().ByName("items")
	tbl := clikit.ListTable(msg.Get(itemsFD).List(), itemsFD.Message())
	replaceModelSettingsColumns(tbl, res.GetItems())
	if err := inv.Print(clikit.Result{Data: res, View: tbl}); err != nil {
		return err
	}
	if next := res.GetNextPageToken(); next != "" {
		inv.Infof("next_page_token: %s", next)
	}
	if prev := res.GetPrevPageToken(); prev != "" {
		inv.Infof("prev_page_token: %s", prev)
	}
	return nil
}

func renderGetProvider(inv *clikit.Invocation, res *llmrequestsv1.GetProviderResponse) error {
	return renderWithModelSettings(inv, res, "provider."+modelSettingsColumn+".", res.GetProvider().GetModelSettings())
}

func renderRefreshModelCatalog(inv *clikit.Invocation, res *llmrequestsv1.RefreshModelCatalogResponse) error {
	return renderWithModelSettings(inv, res, "provider."+modelSettingsColumn+".", res.GetProvider().GetModelSettings())
}

func renderModelCatalog(inv *clikit.Invocation, res *llmrequestsv1.GetModelCatalogResponse) error {
	var ms *llmrequestsv1.ModelSettings
	if http := res.GetHttp(); http != nil {
		ms = http.GetModelSettings()
	}
	return renderWithModelSettings(inv, res, "http."+modelSettingsColumn+".", ms)
}

func renderWithModelSettings(
	inv *clikit.Invocation,
	res proto.Message,
	prefix string,
	ms *llmrequestsv1.ModelSettings,
) error {
	if inv.JSON() {
		return inv.Print(clikit.Result{Data: res})
	}
	sections := clikit.MessageSections(res)
	var fields clikit.Fields
	if len(sections) > 0 {
		fields = sections[0].Fields
	}
	return inv.Print(clikit.Result{Data: res, View: applyModelSettingsFields(fields, prefix, ms)})
}

func applyModelSettingsFields(fields clikit.Fields, prefix string, ms *llmrequestsv1.ModelSettings) clikit.Fields {
	if ms == nil {
		return fields
	}
	if isEmptyModelSettings(ms) {
		return append(fields, clikit.Field{
			Key:   strings.TrimSuffix(prefix, "."),
			Value: emptyModelSettingsText,
		})
	}
	overridesKey := prefix + "model_overrides"
	for i := range fields {
		if fields[i].Key == overridesKey {
			fields[i].Value = formatModelOverrides(ms.GetModelOverrides())
		}
	}
	return fields
}

func replaceModelSettingsColumns(tbl *clikit.Table, items []*llmrequestsv1.LlmProvider) {
	if tbl == nil || len(items) == 0 {
		return
	}
	if colIdx := slices.Index(tbl.Columns, modelOverridesColumn); colIdx >= 0 {
		for i, item := range items {
			if i < len(tbl.Rows) && colIdx < len(tbl.Rows[i]) {
				tbl.Rows[i][colIdx] = formatModelOverrides(item.GetModelSettings().GetModelOverrides())
			}
		}
	}
	hasEmpty := false
	for _, item := range items {
		if isEmptyModelSettings(item.GetModelSettings()) {
			hasEmpty = true
			break
		}
	}
	if !hasEmpty {
		return
	}
	tbl.Columns = append(tbl.Columns, modelSettingsColumn)
	for i, item := range items {
		if i >= len(tbl.Rows) {
			break
		}
		cell := ""
		if isEmptyModelSettings(item.GetModelSettings()) {
			cell = emptyModelSettingsText
		}
		tbl.Rows[i] = append(tbl.Rows[i], cell)
	}
}

func isEmptyModelSettings(ms *llmrequestsv1.ModelSettings) bool {
	return ms != nil && len(ms.GetExtraModelIds()) == 0 && len(ms.GetModelOverrides()) == 0
}

func formatModelOverrides(rules []*llmrequestsv1.ModelOverrideRule) string {
	if len(rules) == 0 {
		return ""
	}
	parts := make([]string, 0, len(rules))
	for _, rule := range rules {
		parts = append(parts, formatModelOverrideRule(rule))
	}
	return strings.Join(parts, "; ")
}

func formatModelOverrideRule(rule *llmrequestsv1.ModelOverrideRule) string {
	if rule == nil {
		return emptyModelSettingsText
	}
	var attrs []string
	if rule.ContextWindow != nil {
		attrs = append(attrs, "context_window="+strconv.FormatInt(rule.GetContextWindow(), 10))
	}
	if rule.MaxOutputTokens != nil {
		attrs = append(attrs, "max_output_tokens="+strconv.FormatInt(rule.GetMaxOutputTokens(), 10))
	}
	if eff := rule.GetEffort(); eff != nil {
		attrs = append(attrs, formatRuleEffort(eff))
	}
	if len(rule.GetServiceTiers()) > 0 {
		attrs = append(attrs, "service_tiers="+strings.Join(rule.GetServiceTiers(), "/"))
	}
	if len(attrs) == 0 {
		return rule.GetPattern()
	}
	return rule.GetPattern() + " (" + strings.Join(attrs, ", ") + ")"
}

func formatRuleEffort(eff *llmrequestsv1.ModelEffort) string {
	var parts []string
	if len(eff.GetSupportedLevels()) > 0 {
		parts = append(parts, "supported="+strings.Join(eff.GetSupportedLevels(), "/"))
	}
	if eff.GetDefaultLevel() != "" {
		parts = append(parts, "default="+eff.GetDefaultLevel())
	}
	if len(parts) == 0 {
		return "effort={}"
	}
	return "effort={" + strings.Join(parts, ", ") + "}"
}

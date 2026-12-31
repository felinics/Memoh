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
	modelsColumn           = "models"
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
	replaceModelsColumn(tbl, res.GetItems())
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
	return renderProviderView(inv, res, res.GetProvider())
}

func renderRefreshModelCatalog(inv *clikit.Invocation, res *llmrequestsv1.RefreshModelCatalogResponse) error {
	return renderProviderView(inv, res, res.GetProvider())
}

func renderModelCatalog(inv *clikit.Invocation, res *llmrequestsv1.GetModelCatalogResponse) error {
	if inv.JSON() {
		return inv.Print(clikit.Result{Data: res})
	}
	fields := messageFields(res)
	if http := res.GetHttp(); http != nil {
		fields = replaceFieldValue(fields, "http.catalog.models", formatModelSpecs(http.GetCatalog().GetModels()))
		if proj := http.GetProjection(); proj != nil {
			fields = replaceFieldValue(fields, "http.projection.known_models", formatModelSpecs(proj.GetKnownModels()))
			fields = replaceFieldValue(fields, "http.projection.provenance", formatModelProvenance(proj.GetProvenance()))
		}
		fields = applyModelSettingsFields(fields, "http."+modelSettingsColumn+".", http.GetModelSettings())
	}
	return inv.Print(clikit.Result{Data: res, View: fields})
}

func renderProviderView(
	inv *clikit.Invocation,
	res proto.Message,
	prov *llmrequestsv1.LlmProvider,
) error {
	if inv.JSON() {
		return inv.Print(clikit.Result{Data: res})
	}
	fields := messageFields(res)
	if prov != nil {
		fields = replaceFieldValue(fields, "provider.models", formatModelSpecs(prov.GetModels()))
		fields = applyModelSettingsFields(fields, "provider."+modelSettingsColumn+".", prov.GetModelSettings())
	}
	return inv.Print(clikit.Result{Data: res, View: fields})
}

func messageFields(res proto.Message) clikit.Fields {
	sections := clikit.MessageSections(res)
	if len(sections) == 0 {
		return nil
	}
	return sections[0].Fields
}

func replaceFieldValue(fields clikit.Fields, key, value string) clikit.Fields {
	for i := range fields {
		if fields[i].Key == key {
			fields[i].Value = value
		}
	}
	return fields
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

func replaceModelsColumn(tbl *clikit.Table, items []*llmrequestsv1.LlmProvider) {
	if tbl == nil || len(items) == 0 {
		return
	}
	colIdx := slices.Index(tbl.Columns, modelsColumn)
	if colIdx < 0 {
		return
	}
	for i, item := range items {
		if i < len(tbl.Rows) && colIdx < len(tbl.Rows[i]) {
			tbl.Rows[i][colIdx] = formatModelSpecs(item.GetModels())
		}
	}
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
	if rule.GetLiteral() {
		attrs = append(attrs, "literal=true")
	}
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
	if set := rule.GetSet(); set != nil {
		attrs = append(attrs, formatModelOverrideSet(set))
	}
	if clearFields := rule.GetClear(); len(clearFields) > 0 {
		attrs = append(attrs, formatModelOverrideClear(clearFields))
	}
	if member := rule.GetMember(); member != llmrequestsv1.ModelMemberAction_MODEL_MEMBER_ACTION_UNSPECIFIED {
		attrs = append(attrs, "member="+strings.ToLower(clikit.EnumShortName(member.Descriptor(), member.Number())))
	}
	if len(attrs) == 0 {
		return rule.GetPattern()
	}
	return rule.GetPattern() + " (" + strings.Join(attrs, ", ") + ")"
}

func formatModelOverrideSet(set *llmrequestsv1.ModelOverrideSet) string {
	var parts []string
	parts = appendOverrideSetLimits(parts, set)
	parts = appendOverrideSetMetadata(parts, set)
	parts = appendOverrideSetRouting(parts, set)
	if len(parts) == 0 {
		return "set={}"
	}
	return "set={" + strings.Join(parts, ", ") + "}"
}

func appendOverrideSetLimits(parts []string, set *llmrequestsv1.ModelOverrideSet) []string {
	if set.ContextWindow != nil {
		parts = append(parts, "context_window="+strconv.FormatInt(set.GetContextWindow(), 10))
	}
	if set.InputTokenLimit != nil {
		parts = append(parts, "input_token_limit="+strconv.FormatInt(set.GetInputTokenLimit(), 10))
	}
	if set.MaxOutputTokens != nil {
		parts = append(parts, "max_output_tokens="+strconv.FormatInt(set.GetMaxOutputTokens(), 10))
	}
	if set.EffectiveContextWindowPercent != nil {
		parts = append(parts, "effective_context_window_percent="+strconv.FormatInt(int64(set.GetEffectiveContextWindowPercent()), 10))
	}
	if set.AutoCompactionTokenLimit != nil {
		parts = append(parts, "auto_compaction_token_limit="+strconv.FormatInt(set.GetAutoCompactionTokenLimit(), 10))
	}
	return parts
}

func appendOverrideSetMetadata(parts []string, set *llmrequestsv1.ModelOverrideSet) []string {
	if set.DisplayName != nil {
		parts = append(parts, "display_name="+strconv.Quote(set.GetDisplayName()))
	}
	if set.SupportsTools != nil {
		parts = append(parts, "supports_tools="+strconv.FormatBool(set.GetSupportsTools()))
	}
	if set.SupportsReasoning != nil {
		parts = append(parts, "supports_reasoning="+strconv.FormatBool(set.GetSupportsReasoning()))
	}
	if set.SupportsVision != nil {
		parts = append(parts, "supports_vision="+strconv.FormatBool(set.GetSupportsVision()))
	}
	return parts
}

func appendOverrideSetRouting(parts []string, set *llmrequestsv1.ModelOverrideSet) []string {
	if levels := set.GetEffortLevels(); levels != nil {
		parts = append(parts, "effort_levels="+formatStringSliceAttr(levels.GetValues()))
	}
	if set.DefaultEffort != nil {
		if v := set.GetDefaultEffort(); v == "" {
			parts = append(parts, `default_effort=""`)
		} else {
			parts = append(parts, "default_effort="+v)
		}
	}
	if tiers := set.GetServiceTiers(); tiers != nil {
		parts = append(parts, "service_tiers="+formatStringSliceAttr(tiers.GetValues()))
	}
	return parts
}

func formatStringSliceAttr(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	return strings.Join(values, "/")
}

func formatModelOverrideClear(fields []llmrequestsv1.ModelOverrideClearField) string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		names = append(names, strings.ToLower(clikit.EnumShortName(field.Descriptor(), field.Number())))
	}
	return "clear=" + strings.Join(names, "/")
}

func formatModelSpecs(models []*llmrequestsv1.ModelSpec) string {
	if len(models) == 0 {
		return ""
	}
	parts := make([]string, 0, len(models))
	for _, model := range models {
		parts = append(parts, formatModelSpec(model))
	}
	return strings.Join(parts, "; ")
}

func formatModelSpec(model *llmrequestsv1.ModelSpec) string {
	if model == nil {
		return emptyModelSettingsText
	}
	var attrs []string
	if name := model.GetDisplayName(); name != "" && name != model.GetId() {
		attrs = append(attrs, "display_name="+strconv.Quote(name))
	}
	attrs = appendModelSpecLimits(attrs, model)
	attrs = appendModelSpecCapabilities(attrs, model)
	if len(attrs) == 0 {
		return model.GetId()
	}
	return model.GetId() + " (" + strings.Join(attrs, ", ") + ")"
}

func appendModelSpecLimits(attrs []string, model *llmrequestsv1.ModelSpec) []string {
	if model.ContextWindow != nil {
		attrs = append(attrs, "context_window="+strconv.FormatInt(model.GetContextWindow(), 10))
	}
	if model.InputTokenLimit != nil {
		attrs = append(attrs, "input_token_limit="+strconv.FormatInt(model.GetInputTokenLimit(), 10))
	}
	if model.MaxOutputTokens != nil {
		attrs = append(attrs, "max_output_tokens="+strconv.FormatInt(model.GetMaxOutputTokens(), 10))
	}
	if model.EffectiveContextWindowPercent != nil {
		attrs = append(attrs, "effective_context_window_percent="+strconv.FormatInt(int64(model.GetEffectiveContextWindowPercent()), 10))
	}
	if model.AutoCompactionTokenLimit != nil {
		attrs = append(attrs, "auto_compaction_token_limit="+strconv.FormatInt(model.GetAutoCompactionTokenLimit(), 10))
	}
	return attrs
}

func appendModelSpecCapabilities(attrs []string, model *llmrequestsv1.ModelSpec) []string {
	if model.SupportsTools != nil {
		attrs = append(attrs, "supports_tools="+strconv.FormatBool(model.GetSupportsTools()))
	}
	if model.SupportsReasoning != nil {
		attrs = append(attrs, "supports_reasoning="+strconv.FormatBool(model.GetSupportsReasoning()))
	}
	if model.SupportsVision != nil {
		attrs = append(attrs, "supports_vision="+strconv.FormatBool(model.GetSupportsVision()))
	}
	if eff := model.GetEffort(); eff != nil {
		attrs = append(attrs, formatRuleEffort(eff))
	}
	if len(model.GetServiceTiers()) > 0 {
		attrs = append(attrs, "service_tiers="+strings.Join(model.GetServiceTiers(), "/"))
	}
	return attrs
}

func formatModelProvenance(items []*llmrequestsv1.ModelFieldProvenance) string {
	if len(items) == 0 {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if item == nil {
			parts = append(parts, emptyModelSettingsText)
			continue
		}
		fields := item.GetFields()
		if len(fields) == 0 {
			parts = append(parts, item.GetModelId())
			continue
		}
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		attrs := make([]string, 0, len(keys))
		for _, k := range keys {
			src := fields[k]
			attrs = append(attrs, k+"="+strings.ToLower(clikit.EnumShortName(src.Descriptor(), src.Number())))
		}
		parts = append(parts, item.GetModelId()+" ("+strings.Join(attrs, ", ")+")")
	}
	return strings.Join(parts, "; ")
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

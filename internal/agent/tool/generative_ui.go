package tools

import (
	"context"
	_ "embed"
	"log/slog"
	"strings"

	sdk "github.com/felinics/twilight/sdk"

	"github.com/felinics/memoh/internal/agent/sessionmode"
	"github.com/felinics/memoh/internal/agent/toolexec"
)

//go:embed prompts/generative_ui.md
var generativeUIGuideRaw string

var generativeUIGuideText = strings.TrimSpace(generativeUIGuideRaw)

// GenerativeUIProvider registers the read-only on-demand guide tool for inline
// Generative UI (`spec` blocks) strictly for Memoh's native agent runtime in
// chat sessions whose client renders them (Memoh Web and Desktop). External
// runtimes (Claude Code, Codex, OpenCode, ACP/MCP tool gateways), external IM
// platforms, subagents, discuss, and scheduled runs never see the tool, keeping
// the catalog and layout specification out of the static system prompt until a
// native Web/Desktop chat turn actually needs it.
type GenerativeUIProvider struct{}

func NewGenerativeUIProvider(_ *slog.Logger) *GenerativeUIProvider {
	return &GenerativeUIProvider{}
}

func (*GenerativeUIProvider) Usage(_ context.Context, _ SessionContext, available AvailableTools) string {
	guideRef, ok := available.Ref(ToolGetGenerativeUIGuide())
	if !ok {
		return ""
	}
	fileDeliverableBullet := "Only write a workspace or HTML file when the user explicitly names a file path or asks for a saved file; requests to build an estimator, calculator, dashboard, or diagram must use inline `spec` UI, never files or local servers."
	if writeRef, hasWrite := available.Ref(ToolWrite()); hasWrite {
		fileDeliverableBullet = "Only use " + writeRef + " when the user explicitly names a file path or asks for a saved HTML or workspace file; requests to build an estimator, calculator, dashboard, or diagram must use inline `spec` UI, never files or local servers."
	}
	return usageSection("Inline Generative UI", []string{
		fileDeliverableBullet,
		"Retrieve needed workspace or web data first; never call " + guideRef + " before or alongside data lookup.",
		"Render inline UI (`spec` blocks) when spatial layout, vector diagrams, or live controls beat prose: architecture layers, trade-off curves, wireframes, ranked or multi-series numeric comparisons (even with user-supplied numbers), metrics, composition shares, multi-option research, workflows, or tunable estimates.",
		"Reply in plain Markdown for verbal causal explanations, single-result math, code or config, copyable text drafts, or missing core baseline inputs.",
		"If the guide is already in history, reuse it directly; otherwise call " + guideRef + " once before emitting `spec`.",
	})
}

type getGenerativeUIGuideArgs struct{}

// Tools exposes get_generative_ui_guide exclusively to Memoh's native chat
// runtime on platforms that render inline Generative UI (Web and Desktop).
func (*GenerativeUIProvider) Tools(_ context.Context, session SessionContext) ([]toolexec.Tool, error) {
	if session.IsSubagent {
		return nil, nil
	}
	if session.SessionType != "" && session.SessionType != sessionmode.Chat {
		return nil, nil
	}
	if !PlatformRendersGenerativeUI(session.CurrentPlatform) {
		return nil, nil
	}
	return []toolexec.Tool{{
		Name: ToolGetGenerativeUIGuide().String(),
		Description: "Load schema and components for inline Generative UI (`spec` blocks). " +
			"Retrieve workspace/web data first. " +
			"Call for estimators/calculators/dashboards (never HTML files), architecture/curve/wireframe diagrams, ranked or multi-series numeric comparisons, metrics, shares, multi-option research, or stages. " +
			"If in history, reuse it and do not call this tool a second time. " +
			"Skip for verbal Q&A, single math, code/config, copyable text, or missing inputs.",
		Parameters: toolexec.SchemaFor[getGenerativeUIGuideArgs](),
		Execute: toolexec.Typed(func(_ *toolexec.ToolExecContext, _ getGenerativeUIGuideArgs) (sdk.ToolOutput, error) {
			return toolexec.OutputFromValue(map[string]any{
				"guide":     generativeUIGuideText,
				"next_step": "Guide loaded. Do not call get_generative_ui_guide again while this guide remains in context. Finish any remaining data lookups if needed, then include a ```spec code fence when visual structure or interactive controls materially clarify the answer—or reply in plain Markdown if prose alone is clearer.",
				"status":    "loaded",
			}), nil
		}),
	}}, nil
}

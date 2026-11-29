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

func (*GenerativeUIProvider) ProviderLabel() string { return "generative_ui" }

func (*GenerativeUIProvider) Usage(_ context.Context, _ SessionContext, available AvailableTools) string {
	guideRef, ok := available.Ref(ToolGetGenerativeUIGuide())
	if !ok {
		return ""
	}
	fileDeliverableBullet := "When the user explicitly asks to create or update a workspace or HTML file, write it directly and skip inline UI; otherwise never create files or local servers just to display an answer."
	if writeRef, hasWrite := available.Ref(ToolWrite()); hasWrite {
		fileDeliverableBullet = "When the user explicitly asks to create or update a workspace or HTML file, use " + writeRef + " directly and skip inline UI; otherwise never create files or local servers just to display an answer."
	}
	return usageSection("Inline Generative UI", []string{
		fileDeliverableBullet,
		"Retrieve any needed workspace or web data first; never call " + guideRef + " before or alongside data lookup.",
		"Render inline UI (`spec` blocks) when spatial layout or live controls beat linear prose: parallel metrics or share breakdowns, multi-option research and trade-offs, ordered series, staged plans, or tunable estimates, including when synthesizing retrieved data.",
		"Reply in plain Markdown for linear causal or conceptual explanations, single-result calculations, code or config, copy-pasteable text drafts, or missing core baseline inputs.",
		"If the guide is already in history, reuse it directly; otherwise call " + guideRef + " once before emitting `spec`.",
	})
}

// ToolNotice warns non-rendering external IM chat sessions not to continue
// emitting ```spec blocks when a shared thread previously loaded the guide on
// Web or Desktop.
func (*GenerativeUIProvider) ToolNotice(_ context.Context, session SessionContext) string {
	if session.IsSubagent {
		return ""
	}
	if session.SessionType != "" && session.SessionType != sessionmode.Chat {
		return ""
	}
	if strings.TrimSpace(session.CurrentPlatform) == "" || PlatformRendersGenerativeUI(session.CurrentPlatform) {
		return ""
	}
	return usageSection("Inline Generative UI", []string{
		"This channel does not render `spec` blocks; reply in ordinary Markdown even if earlier turns loaded the UI guide or emitted `spec` blocks.",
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
		Description: "Load the schema and components for inline Generative UI (`spec` blocks). " +
			"Retrieve workspace/web data first. " +
			"Call when spatial layout or live controls beat prose: parallel metrics, shares, multi-option research, series, staged plans, or tunable estimates. " +
			"If in history, reuse it and do not call this tool a second time. " +
			"Skip for linear Q&A, single-result math, code/config, copyable text, or missing core inputs.",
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

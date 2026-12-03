package tools

import (
	"context"
	"strings"
	"testing"

	sdk "github.com/felinics/twilight/sdk"

	"github.com/felinics/memoh/internal/agent/sessionmode"
	"github.com/felinics/memoh/internal/agent/toolexec"
)

func TestGenerativeUIProviderGating(t *testing.T) {
	t.Parallel()

	provider := NewGenerativeUIProvider(nil)

	cases := []struct {
		name    string
		session SessionContext
		want    bool
	}{
		{name: "web chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "web"}, want: true},
		{name: "web mixed case", session: SessionContext{SessionType: "", CurrentPlatform: "Web "}, want: true},
		{name: "local desktop chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "local"}, want: true},
		{name: "empty platform", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: ""}, want: false},
		{name: "telegram", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "telegram"}, want: false},
		{name: "discord", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "discord"}, want: false},
		{name: "feishu", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "feishu"}, want: false},
		{name: "slack", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "slack"}, want: false},
		{name: "weixin", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "weixin"}, want: false},
		{name: "acp agent mode on web", session: SessionContext{SessionType: sessionmode.ACPAgent, CurrentPlatform: "web"}, want: false},
		{name: "discuss mode on web", session: SessionContext{SessionType: sessionmode.Discuss, CurrentPlatform: "web"}, want: false},
		{name: "schedule mode on web", session: SessionContext{SessionType: sessionmode.Schedule, CurrentPlatform: "web"}, want: false},
		{name: "subagent mode on web", session: SessionContext{SessionType: sessionmode.Subagent, CurrentPlatform: "web"}, want: false},
		{name: "subagent flag on web", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "web", IsSubagent: true}, want: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registered, err := provider.Tools(context.Background(), tc.session)
			if err != nil {
				t.Fatalf("Tools() error = %v", err)
			}
			got := len(registered) == 1 && registered[0].Name == ToolGetGenerativeUIGuide().String()
			if got != tc.want {
				t.Fatalf("registered get_generative_ui_guide = %v (len=%d), want %v", got, len(registered), tc.want)
			}
		})
	}
}

func TestGenerativeUIProviderNoToolNoticeOrNonRenderingLeak(t *testing.T) {
	t.Parallel()

	provider := NewGenerativeUIProvider(nil)
	var asProvider ToolProvider = provider
	if _, ok := asProvider.(ToolNotice); ok {
		t.Fatal("GenerativeUIProvider must not implement ToolNotice")
	}

	nonRendering := []struct {
		name    string
		session SessionContext
	}{
		{name: "empty session", session: SessionContext{}},
		{name: "telegram chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "telegram"}},
		{name: "discord chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "discord"}},
		{name: "feishu chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "feishu"}},
		{name: "slack chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "slack"}},
		{name: "weixin chat", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "weixin"}},
		{name: "web discuss", session: SessionContext{SessionType: sessionmode.Discuss, CurrentPlatform: "web"}},
		{name: "web schedule", session: SessionContext{SessionType: sessionmode.Schedule, CurrentPlatform: "web"}},
		{name: "web subagent mode", session: SessionContext{SessionType: sessionmode.Subagent, CurrentPlatform: "web"}},
		{name: "web subagent flag", session: SessionContext{SessionType: sessionmode.Chat, CurrentPlatform: "web", IsSubagent: true}},
		{name: "web acp mode", session: SessionContext{SessionType: sessionmode.ACPAgent, CurrentPlatform: "web"}},
	}

	for _, tc := range nonRendering {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			registered, err := provider.Tools(context.Background(), tc.session)
			if err != nil {
				t.Fatalf("Tools() error = %v", err)
			}
			if len(registered) != 0 {
				t.Fatalf("Tools() len = %d, want 0", len(registered))
			}
			if got := provider.Usage(context.Background(), tc.session, NewAvailableTools(registered)); got != "" {
				t.Fatalf("Usage() = %q, want empty", got)
			}
		})
	}
}

func TestGenerativeUIProviderReturnsEmbeddedGuide(t *testing.T) {
	t.Parallel()

	provider := NewGenerativeUIProvider(nil)
	registered, err := provider.Tools(context.Background(), SessionContext{
		SessionType:     sessionmode.Chat,
		CurrentPlatform: "web",
	})
	if err != nil {
		t.Fatalf("Tools() error = %v", err)
	}
	if len(registered) != 1 {
		t.Fatalf("len(Tools) = %d, want 1", len(registered))
	}

	if !strings.Contains(registered[0].Description, "do not call this tool a second time") {
		t.Fatalf("Description should tell the model not to re-call when already in context: %q", registered[0].Description)
	}

	wrapped := WrapToolOutputLimits(registered, ToolOutputLimit{
		MaxBytes: 32768,
		MaxLines: 2000,
	})
	out, err := wrapped[0].Execute(&toolexec.ToolExecContext{Context: context.Background()}, sdk.ToolArguments{})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	guide, ok := toolexec.OutputValue(out).(string)
	if !ok {
		t.Fatalf("output value = %T, want string", toolexec.OutputValue(out))
	}
	if strings.Contains(guide, "[memoh pruned]") {
		t.Fatalf("guide output exceeded 32 KiB tool output limit and got pruned:\n%s", guide[:min(512, len(guide))])
	}
	if !strings.Contains(guide, "Do not call get_generative_ui_guide again") {
		t.Fatalf("guide output should tell the model not to call again")
	}
	for _, want := range []string{"```spec", "`Card`:", "`BarList`:", "`SegmentedBar`:", "`StatusList`:", "`Steps`:", "`Svg`:", "`$cmp`", "`sendPrompt`:", "`setState`:", "`copyText`:", "`openUrl`:"} {
		if !strings.Contains(guide, want) {
			t.Fatalf("guide missing expected marker %q", want)
		}
	}
}

func TestGenerativeUIProviderUsageGatesRegisteredTool(t *testing.T) {
	t.Parallel()

	provider := NewGenerativeUIProvider(nil)
	if got := provider.Usage(context.Background(), SessionContext{}, AvailableTools{}); got != "" {
		t.Fatalf("Usage without tool = %q, want empty", got)
	}
	got := provider.Usage(context.Background(), SessionContext{}, NewAvailableTools([]toolexec.Tool{{Name: ToolGetGenerativeUIGuide().String()}}))
	assertUsageItemsAreBulleted(t, got)
	assertNoMultipleToolSentencesOnOneLine(t, got)
	if !strings.Contains(got, "`get_generative_ui_guide`") || !strings.Contains(got, "`spec`") {
		t.Fatalf("unexpected Usage output:\n%s", got)
	}
	if !strings.Contains(got, "reuse it directly") {
		t.Fatalf("Usage should instruct the model to reuse the guide when already in history:\n%s", got)
	}
}

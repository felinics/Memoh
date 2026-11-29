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

	out, err := registered[0].Execute(&toolexec.ToolExecContext{Context: context.Background()}, sdk.ToolArguments{})
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	val, ok := toolexec.OutputValue(out).(map[string]any)
	if !ok {
		t.Fatalf("output value = %T, want map[string]any", toolexec.OutputValue(out))
	}
	if val["status"] != "loaded" {
		t.Fatalf("status = %v, want loaded", val["status"])
	}
	nextStep, _ := val["next_step"].(string)
	if !strings.Contains(nextStep, "Do not call get_generative_ui_guide again") {
		t.Fatalf("next_step should tell the model not to call again: %q", nextStep)
	}
	guide, _ := val["guide"].(string)
	for _, want := range []string{"```spec", "`Card`:", "`sendPrompt`:", "`setState`:", "`copyText`:"} {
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
	if !strings.Contains(got, "`get_generative_ui_guide`") || !strings.Contains(got, "`spec`") {
		t.Fatalf("unexpected Usage output:\n%s", got)
	}
	if !strings.Contains(got, "reuse it directly") {
		t.Fatalf("Usage should instruct the model to reuse the guide when already in history:\n%s", got)
	}
}

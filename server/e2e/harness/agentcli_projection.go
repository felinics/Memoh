//go:build linux || darwin

package harness

import (
	"fmt"
	"slices"
	"strings"

	agent "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
)

type cliStatusSnapshot struct {
	Now      string   `json:"now"`
	Clock    int64    `json:"turn_clock"`
	Open     bool     `json:"turn_open"`
	Stage    string   `json:"stage"`
	Phase    string   `json:"phase"`
	Active   string   `json:"active_message_id"`
	Tools    int      `json:"pending_tool_count"`
	Recorded []string `json:"recorded_message_ids"`
	Head     int64    `json:"head_commit_index"`
	Revision int64    `json:"revert_clock"`
	Config   *struct {
		ProviderID string `json:"provider_id"`
		Model      string `json:"model"`
	} `json:"config"`
	ContextWindow *struct {
		Window int64 `json:"context_window_tokens"`
	} `json:"context_window"`
}

func (sh *agentCLIShell) checkValidation() {
	t := sh.t
	for _, file := range []string{"file-spawn", "file-submit"} {
		if sh.output(file+".err") != "memoh tool: invalid input\n" {
			t.Fatalf("unexpected %s diagnostic", file)
		}
	}
	for _, file := range []string{"both", "bad-clock", "zero", "login"} {
		if sh.output(file+".err") != cliUsage {
			t.Fatalf("unexpected %s usage diagnostic", file)
		}
	}
	if sh.output("management.err") == "" {
		t.Fatal("management entry point failed without a diagnostic")
	}
}

func (sh *agentCLIShell) checkQueries(parked *agent.ConversationState) {
	t := sh.t
	names := []string{"acp", "agent", "ask", "event", "help", "list", "mcp", "provider", "schedule", "session"}
	if sh.output("names") != strings.Join(names, "\n")+"\n" ||
		!slices.Equal(RequireCompactJSON[[]string](t, sh.output("json")), names) {
		t.Fatal("the two entry points disagree on available domains")
	}
	sh.checkHelp("help", true)
	direct := sh.output("direct")
	if direct != sh.output("discovery") || !strings.Contains(direct, "memoh agent commit") ||
		!strings.Contains(direct, "[--message-id UUID]") || !strings.Contains(direct, "(--message TEXT | --file PATH)") {
		t.Fatal("commit help differs from discovery or omits required inputs")
	}
	sh.checkStatus(parked)
	sh.checkHistory(parked.GetHeadCommitIndex())
	sh.checkProviderCatalog()
	spawn := RequireCompactJSON[struct {
		Status            string `json:"status"`
		MessageID         string `json:"message_id"`
		ConversationID    string `json:"conversation_id"`
		CompletionEventID string `json:"completion_event_id"`
	}](t, sh.output("spawn"))
	if spawn.Status != "admitted" || spawn.MessageID != sh.first || spawn.ConversationID != sh.spawned ||
		!strings.HasPrefix(spawn.CompletionEventID, "session:asess_") || !strings.HasSuffix(spawn.CompletionEventID, ":complete") {
		t.Fatal("unexpected independent conversation receipt")
	}
}

func (sh *agentCLIShell) checkStatus(parked *agent.ConversationState) {
	t := sh.t
	status := RequireCompactJSON[cliStatusSnapshot](t, sh.output("status"))
	if status.Now == "" || status.Clock != parked.GetTurnClock() || !status.Open || status.Stage != parked.GetStage() {
		t.Fatal("managed status did not identify the parked turn and its user input")
	}
	sh.checkStatusDetails(parked, &status)
	sh.checkUsageAndConfig(parked)
}

func (sh *agentCLIShell) checkStatusDetails(parked *agent.ConversationState, status *cliStatusSnapshot) {
	sh.t.Helper()
	if status.Phase != parked.GetPhase() || status.Active != sh.opening || status.Tools != 1 ||
		status.Head != parked.GetHeadCommitIndex() || status.Revision != parked.GetRevertClock() ||
		!slices.Equal(status.Recorded, []string{sh.opening}) {
		sh.t.Fatal("managed status did not identify the parked turn and its user input")
	}
	if status.Config == nil || status.Config.ProviderID != sh.provider || status.Config.Model != cliPrivateModel ||
		status.ContextWindow == nil || status.ContextWindow.Window != 256000 {
		sh.t.Fatal("managed status missing model configuration or context window budget")
	}
}

func (sh *agentCLIShell) checkUsageAndConfig(parked *agent.ConversationState) {
	t := sh.t
	usage := RequireCompactJSON[struct {
		Requests int64 `json:"request_count"`
		Total    int64 `json:"total_tokens"`
	}](t, sh.output("usage"))
	if usage.Requests != 1 || usage.Total != parked.GetLatestUsage().GetTotalTokens() {
		t.Fatal("managed usage differs from the opening model request")
	}
	config := RequireCompactJSON[struct {
		Provider   string `json:"provider_id"`
		Protocol   string `json:"protocol"`
		Model      string `json:"model"`
		Configured bool   `json:"model_configured"`
	}](t, sh.output("config"))
	if config.Provider != sh.provider || config.Protocol != "chat_completions" || config.Model != cliPrivateModel || !config.Configured {
		t.Fatal("managed configuration does not describe the selected model")
	}
}

func (sh *agentCLIShell) checkHelp(name string, write bool) {
	t := sh.t
	help := sh.output(name)
	for _, forbidden := range []string{"memohctl", "memoh auth", "memoh config", "memoh team", "--token", "--server"} {
		if strings.Contains(help, forbidden) {
			t.Fatalf("managed help exposed %s", forbidden)
		}
	}
	want := []string{
		"agent sql", "session sql",
		"agent list", "agent spawn", "agent throw",
		"session list", "session spawn", "session submit", "session commit", "session rename", "session archive", "session unarchive", "agent status", "agent read", "agent index", "agent usage", "agent config get",
		"agent config set", "agent submit", "agent commit", "agent resume", "agent compact", "agent revert", "agent stop", "event await",
		"session new", "session note", "session fail", "session stop",
		"provider list", "provider get", "provider models list", "acp envs", "acp client list", "acp client usage", "schedule create", "schedule list", "schedule update", "schedule delete",
		"mcp list", "mcp status", "mcp add", "mcp remove", "mcp enable", "mcp disable", "mcp reconnect", "mcp transfer-scope",
	}
	if write {
		want = append(want, "provider test", "acp client add", "acp client probe", "acp client delete", "acp client transfer-scope")
	}
	var found []string
	for line := range strings.SplitSeq(help, "\n") {
		path, ok := strings.CutPrefix(line, "memoh ")
		if !ok || strings.HasPrefix(path, "tool ") || strings.HasPrefix(path, "ask ") {
			continue
		}
		cmd, _, _ := strings.Cut(path, " --")
		cmd, _, _ = strings.Cut(cmd, " [")
		cmd, _, _ = strings.Cut(cmd, " (")
		cmd = strings.TrimSuffix(cmd, " UUID|SESSION_ID|self")
		cmd = strings.TrimSuffix(cmd, " ID")
		cmd = strings.TrimSuffix(cmd, " UUID|self")
		found = append(found, strings.TrimSuffix(cmd, " SERVER"))
	}
	slices.Sort(want)
	slices.Sort(found)
	if !slices.Equal(found, want) || !strings.Contains(help, "memoh ask create") || !strings.Contains(help, "memoh tool list") {
		t.Fatalf("managed help does not match the current provider write grant (%t)", write)
	}
	sh.checkSharedListFlags(help)
}

func (sh *agentCLIShell) checkSharedListFlags(help string) {
	var sawSessionList, sawAgentList bool
	for line := range strings.SplitSeq(help, "\n") {
		switch {
		case line == "memoh session list" || strings.HasPrefix(line, "memoh session list "):
			sawSessionList = true
			if strings.Contains(line, "--parent") {
				sh.t.Fatalf("managed help exposed --parent on session list: %s", line)
			}
		case line == "memoh agent list" || strings.HasPrefix(line, "memoh agent list "):
			sawAgentList = true
			if !strings.Contains(line, "--parent") {
				sh.t.Fatalf("managed help omitted --parent on agent list: %s", line)
			}
		}
	}
	if !sawSessionList || !sawAgentList {
		sh.t.Fatalf("managed help missing list commands: session=%t agent=%t", sawSessionList, sawAgentList)
	}
}

func (sh *agentCLIShell) checkHistory(head int64) {
	t := sh.t
	count := RequireCompactJSON[struct {
		Count int64 `json:"count"`
	}](t, sh.output("count"))
	if count.Count <= 0 {
		t.Fatal("empty history count for a running turn")
	}
	for _, name := range []string{"read", "index"} {
		page := RequireCompactJSON[struct {
			Head  int64 `json:"head_commit_index"`
			Items []struct {
				Message  string `json:"message_id"`
				Kind     string `json:"commit_type"`
				Text     string `json:"text"`
				Position *struct {
					Commit int64 `json:"commit_index"`
				} `json:"pos"`
			} `json:"items"`
		}](t, sh.output(name))
		found := 0
		for _, item := range page.Items {
			if item.Message == sh.opening && item.Text == cliPrivateInput && item.Kind != "" && item.Position != nil && item.Position.Commit > 0 {
				found++
			}
		}
		if found != 1 || page.Head != head {
			t.Fatalf("agent %s lost the opening message identity or history head", name)
		}
	}
}

func (sh *agentCLIShell) checkProviderCatalog() {
	t := sh.t
	summary := fmt.Sprintf(`{"id":%q,"display_name":"private-provider-label","protocol":"chat_completions","default_model":%q,"enabled":true}`, sh.provider, cliPrivateModel)
	if sh.output("providers") != `{"items":[`+summary+"]}\n" || sh.output("get") != summary+"\n" {
		t.Fatalf("unexpected provider summary: providers=%s get=%s", sh.output("providers"), sh.output("get"))
	}
	want := fmt.Sprintf(`{"kind":"http","provider_id":%q,"default_model":%q,"custom_models_allowed":false,"model_count":2,`+
		`"models":[{"id":%q,"is_default":true,"context_window":256000,"supports_tools":true},{"id":"private-alternate","is_default":false,"supports_tools":false}]}`+"\n",
		sh.provider, cliPrivateModel, cliPrivateModel)
	if sh.output("models") != want {
		t.Fatalf("unexpected provider models catalog: got=%s want=%s", sh.output("models"), want)
	}
	if sh.output("success") != fmt.Sprintf(`{"provider_id":%q,"ok":true}`+"\n", sh.healthy) ||
		sh.output("failed") != fmt.Sprintf(`{"provider_id":%q,"ok":false}`+"\n", sh.failing) {
		t.Fatal("probe results must distinguish failure without disclosing upstream diagnostics")
	}
}

func (sh *agentCLIShell) checkAccess() {
	t := sh.t
	sh.checkHelp("member", false)
	if sh.output("still-readable") != sh.output("get") {
		t.Fatal("role downgrade removed read access")
	}
	for _, name := range []string{"denied", "other-user", "other-write"} {
		if sh.output(name+".err") != "Tool access denied.\n" {
			t.Fatalf("unexpected diagnostic for %s", name)
		}
	}
	siblingCommit := RequireCompactJSON[struct {
		Status    string `json:"status"`
		MessageID string `json:"message_id"`
	}](t, sh.output("other-target-write"))
	if siblingCommit.Status != "admitted" || siblingCommit.MessageID == "" {
		t.Fatalf("same-member cross-session commit failed: %+v", siblingCommit)
	}
	sh.checkExecutionEventRead("other-target", cliPrivateInput)
	sh.checkSessions()
	if sh.output("commit") != fmt.Sprintf(`{"status":"admitted","message_id":%q}`+"\n", sh.noteID) {
		t.Fatal("a progress receipt must identify the original write without claiming completion")
	}
}

func (sh *agentCLIShell) checkSessions() {
	t := sh.t
	page := RequireCompactJSON[struct {
		Items []struct {
			ID    string `json:"conversation_id"`
			Clock int64  `json:"turn_clock"`
			Open  bool   `json:"turn_open"`
		} `json:"items"`
		Next string `json:"next_page_token"`
	}](t, sh.output("sessions"))
	var active, finished bool
	for _, row := range page.Items {
		active = active || row.ID == sh.conv && row.Open
		finished = finished || row.ID == sh.spawned && row.Clock == 1 && !row.Open
	}
	if len(page.Items) != 2 || page.Next != "" || !active || !finished {
		t.Fatal("session list must show exactly the caller's current and independent conversations")
	}
}

func (sh *agentCLIShell) checkExecutionEventRead(name, text string) {
	t := sh.t
	t.Helper()
	page := RequireCompactJSON[struct {
		Items []struct {
			Event *struct {
				Kind    string `json:"kind"`
				Source  string `json:"source"`
				EventID string `json:"event_id"`
				Message string `json:"message"`
			} `json:"event"`
		} `json:"items"`
	}](t, sh.output(name))
	found := false
	for _, item := range page.Items {
		if item.Event != nil && item.Event.Kind == "im_event" && item.Event.Source == cliExecutionSource &&
			item.Event.EventID == sh.executionID && item.Event.Message == text {
			found = true
		}
	}
	if !found {
		t.Fatalf("agent read %s did not return execution event %q for %s", name, text, sh.executionID)
	}
}

func (sh *agentCLIShell) checkSubmittedRead() {
	sh.t.Helper()
	if sh.output("submit") != fmt.Sprintf(`{"status":"admitted","message_id":%q}`+"\n", sh.submitted) {
		sh.t.Fatal("unexpected execution submit receipt")
	}
	sh.checkExecutionEventRead("submit-read", cliSubmittedInput)
}

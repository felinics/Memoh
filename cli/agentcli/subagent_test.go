package agentcli

import (
	"testing"
	"uuid"
)

func TestParseSubagentCommands(t *testing.T) {
	t.Parallel()
	parentUUID := uuid.NewV7().String()
	ctx := t.Context()

	t.Run("agent list root and parent", func(t *testing.T) {
		req, err := Parse(ctx, []string{"agent", "list"})
		if err != nil || req.Path != "agent list" || req.Parent != "" {
			t.Fatalf("agent list: req=%+v err=%v", req, err)
		}
		req, err = Parse(ctx, []string{"agent", "list", "--parent", parentUUID, "--include-archived", "--limit", "10"})
		if err != nil || req.Parent != parentUUID || !req.IncludeArchived || req.Limit != 10 {
			t.Fatalf("agent list --parent: req=%+v err=%v", req, err)
		}
		if _, err = Parse(ctx, []string{"agent", "list", "--parent", "not-a-valid-id"}); err == nil {
			t.Fatal("expected invalid --parent to be rejected")
		}
	})

	t.Run("agent spawn subagent and root", func(t *testing.T) {
		req, err := Parse(ctx, []string{"agent", "spawn", "--name", "researcher", "--role", "analysis", "--message", "inspect logs", "--model", "gpt-5"})
		if err != nil {
			t.Fatalf("agent spawn subagent: %v", err)
		}
		if req.Path != "agent spawn" || req.Root || req.Name != "researcher" || req.Role != "analysis" || req.Message != "inspect logs" || req.Model != "gpt-5" || req.MessageID == "" {
			t.Fatalf("unexpected spawn request: %+v", req)
		}
		if !req.HasSideEffects() {
			t.Fatal("agent spawn must report HasSideEffects()=true")
		}
		if _, err = Parse(ctx, []string{"agent", "spawn", "--message", "no name"}); err == nil {
			t.Fatal("expected non-root agent spawn without --name to fail")
		}
		rootReq, err := Parse(ctx, []string{"agent", "spawn", "--root", "--message", "independent session"})
		if err != nil || !rootReq.Root || rootReq.Message != "independent session" {
			t.Fatalf("agent spawn --root: req=%+v err=%v", rootReq, err)
		}
		if _, err = Parse(ctx, []string{"agent", "spawn", "--name", "c", "--message", "hi", "--provider", "llmp_01h455vb4pex5vsknk084sn02q", "--acp-client", "llmp_01h455vb4pex5vsknk084sn02q"}); err == nil {
			t.Fatal("expected conflicting --provider and --acp-client to fail")
		}
		acpReq, err := Parse(ctx, []string{
			"agent", "spawn", "--root", "--name", "ops root", "--message", "check cluster",
			"--acp-client", "llmp_01h455vb4pex5vsknk084sn02q",
			"--acp-config", "thought_level=high", "--acp-config", "mode=plan",
			"--workspace", "wks_01h455vb4pex5vsknk084sn02q", "--workdir", "apps/server",
		})
		if err != nil {
			t.Fatalf("agent spawn --root with acp-config failed: %v", err)
		}
		if !acpReq.Root || acpReq.Name != "ops root" || acpReq.ACPClient != "llmp_01h455vb4pex5vsknk084sn02q" ||
			acpReq.ACPConfigOverrides["thought_level"] != "high" || acpReq.ACPConfigOverrides["mode"] != "plan" ||
			acpReq.WorkspaceID != "wks_01h455vb4pex5vsknk084sn02q" || acpReq.WorkingDirectory != "apps/server" {
			t.Fatalf("unexpected root acp spawn request: %+v", acpReq)
		}
		if _, err = Parse(ctx, []string{"agent", "spawn", "--name", "c", "--message", "hi", "--acp-config", "mode=plan", "--acp-config", "mode=edit"}); err == nil {
			t.Fatal("expected duplicate --acp-config key to fail")
		}
	})

	t.Run("agent throw", func(t *testing.T) {
		req, err := Parse(ctx, []string{"agent", "throw", "--message", "blocked on credentials"})
		if err != nil || req.Path != "agent throw" || req.Message != "blocked on credentials" || !req.HasSideEffects() {
			t.Fatalf("agent throw: req=%+v err=%v", req, err)
		}
		if _, err = Parse(ctx, []string{"agent", "throw"}); err == nil {
			t.Fatal("expected agent throw without message/file to fail")
		}
	})
}

package integration_test

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestSessionSQLVisibilityAndProjection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database, pools, _ := openTestEnv(t)
	admin := database.OpenSuperuser(t)
	tenant, actor, conversation := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	for _, pair := range [][2]uuid.UUID{{tenant, actor}, {tenant, uuid.NewV7()}, {uuid.NewV7(), actor}} {
		id, conv := uuid.NewV7(), uuid.NewV7()
		if pair[0] == tenant && pair[1] == actor {
			conv = conversation
		}
		_, err := admin.Exec(ctx, `INSERT INTO public.agent_sessions
			(id,tenant_id,actor_id,conversation_id,title,lease_token_hash) VALUES ($1,$2,$3,$4,'Title','private')`,
			id, pair[0], pair[1], conv)
		if err != nil {
			t.Fatal(err)
		}
		_, err = admin.Exec(ctx, `INSERT INTO public.agent_session_schedules
			(id, tenant_id, agent_session_id, description, message) VALUES (uuidv7(),$1,$2,'Alarm','private')`, pair[0], id)
		if err != nil {
			t.Fatal(err)
		}
		_, err = admin.Exec(ctx, `INSERT INTO public.agent_session_commits
			(id, tenant_id, agent_session_id, commit_index, commit_type, payload)
			VALUES
			(uuidv7(),$1,$2,1,'Snapshot.LlmSettings','{"type":"Snapshot.LlmSettings","model":"demo","acp_config_overrides":{"key":"private"}}'),
			(uuidv7(),$1,$2,2,'Log.ProviderRequest','{"type":"Log.ProviderRequest","total_tokens":9,"metadata":{"token":"private"}}'),
			(uuidv7(),$1,$2,3,'Snapshot.AskUser','{"type":"Snapshot.AskUser","entries":[{"ask_id":1,"status":"answered","answer":{"response":"private"}}]}'),
			(uuidv7(),$1,$2,4,'Work.CompletedTool','{"type":"Work.CompletedTool","call":{"name":"spawn_script","arguments":{"env":"private"}},"result":{"output":{"exit_code":0,"data":"private"}}}'),
			(uuidv7(),$1,$2,5,'Work.Reasoning','{"type":"Work.Reasoning","encrypted_content":"private"}'),
			(uuidv7(),$1,$2,6,'AssistantMessage.Final','{"type":"AssistantMessage.Final","parts":[{"type":"text","text":"Visible"}],"signature":"private"}')`,
			pair[0], id)
		if err != nil {
			t.Fatal(err)
		}
	}
	mod := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{Pool: pools.App})
	t.Cleanup(func() { _ = mod.Close() })
	owner := authctxtest.Customer(actor, tenant, public.PermChatUse)
	srv := rpckittest.NewEdgeServer(t, mod.RegisterBusiness, rpckittest.WithStaticAuth(owner))
	client := agentsessionv1connect.NewAgentObservationServiceClient(srv.ConnectClient())
	query := func(q string) []byte {
		t.Helper()
		resp, err := client.QuerySessionSQL(ctx, &pb.QuerySessionSQLRequest{Query: q})
		if err != nil || bytes.Contains(resp.GetResultJson(), []byte("private")) {
			t.Fatalf("query failed or returned private data: %v", err)
		}
		return resp.GetResultJson()
	}
	for name, expected := range map[string]int{"sessions": 1, "commits": 6, "timeline": 6, "usage": 1, "asks": 1, "schedules": 1} {
		data := query("SELECT * FROM " + name) //nolint:unqueryvet // Check every projected column for leaks.
		var result struct {
			Rows [][]any `json:"rows"`
		}
		if err := json.Unmarshal(data, &result); err != nil || len(result.Rows) != expected {
			t.Fatalf("%s result %s: %v", name, data, err)
		}
		for _, row := range result.Rows {
			if row[0] != conversation.String() {
				t.Fatalf("foreign row in %s", name)
			}
		}
	}
	for q, want := range map[string]string{
		"WITH s AS (SELECT * FROM sessions) SELECT s.model, u.total_tokens FROM s JOIN usage u ON s.conversation_id=u.conversation_id": `["demo",9]`,
		"SELECT payload->>'tool', payload->>'exit_code' FROM commits WHERE commit_type='Work.CompletedTool'":                           `["spawn_script","0"]`,
		"SELECT preview FROM timeline WHERE commit_index=6":                                                                            `["Visible"]`,
		"SELECT 1 FROM commits a JOIN commits b ON true JOIN commits c ON true JOIN commits d ON true":                                 `"truncated":true`,
		"SELECT '" + strings.Repeat("z", 9000) + "'":                                                                                   `"truncated_cells":1`,
		"SELECT * FROM agent_session_commits":                                                                                          `"DENIED"`,
	} {
		if data := query(q); !bytes.Contains(data, []byte(want)) {
			t.Fatalf("missing %s: %.200s", want, data)
		}
	}
}

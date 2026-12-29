package link

import (
	"reflect"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestContextReadAuthoritySurvivesForwarding(t *testing.T) {
	t.Parallel()
	keys, workspace, actor := forwardingKeys(t), public.NewWorkspaceID(), uuid.NewV7()
	route := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2}
	call := holderCall{
		ID: uuid.NewV7(), Expires: time.Now().Add(time.Second).UnixMilli(),
		Access: shared.ForwardAccess{Tenant: uuid.NewV7(), Principal: actor, Revision: 3, Scope: domain.Caller{MemberID: actor, Session: true}},
	}
	for _, tc := range []struct {
		action files.Action
		path   string
		valid  bool
	}{
		{files.Read, "../AGENTS.md", true},
		{files.Read, ".agents/skills/build/SKILL.md", true},
		{files.Read, ".agents/skills/../SKILL.md", false},
		{files.Stat, "~/.agents", true},
		{files.Stat, "~/.memoh", true},
		{files.Stat, "~/.codex", true},
		{files.Read, "~/.agents/AGENTS.md", true},
		{files.Read, "~/.memoh/AGENTS.override.md", true},
		{files.List, "~/.codex/skills", true},
		{files.Read, "~/.agents/skills/build/SKILL.md", true},
		{files.Read, "~/.agents/secret.txt", false},
		{files.Read, "~/.ssh/id_rsa", false},
		{files.Read, "~/.agents/../.ssh/id_rsa", false},
		{files.Write, "~/.agents/AGENTS.md", false},
		{files.Read, "~/.agents/skills/.hidden/SKILL.md", false},
		{files.Read, "other.txt", false},
		{files.Write, "AGENTS.md", false},
	} {
		limit := int32(64)
		if tc.action != files.Read {
			limit = 0
		}
		req := files.Request{Action: tc.action, Directories: []string{"project"}, Path: tc.path, Limit: limit, AccessRevision: 3}
		call.Payload = holderFile{Request: req, ContextRead: true}
		wire, err := sealCall(keys, call, workspace, route)
		if (err == nil) != tc.valid || validContextRead(call.Access, req) != tc.valid {
			t.Fatalf("inconsistent read scope for %s %s: %v", tc.action, tc.path, err)
		}
		if err != nil {
			continue
		}
		got, err := openCall(keys, wire, workspace, route)
		if err != nil || !reflect.DeepEqual(got, call) {
			t.Fatalf("read authority or request changed: %v", err)
		}
	}
}

package clientops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// Exercise the real Files request path against a target with a separate namespace.
type scanLink struct {
	filesystem.ClientLink
	tree      fstest.MapFS
	calls     int
	changeCwd bool
}

func (l *scanLink) FileCall(_ context.Context, _ shared.Machine, r filesystem.Request) (filesystem.Result, error) {
	l.calls++
	var result filesystem.Result
	if !r.ContextRead || !r.ClientAccess.ValidClientScope() || !slices.Equal(r.Directories, []string{"repo/sub/app"}) {
		return result, fs.ErrPermission
	}
	name := path.Join(r.Directories[0], r.Path)
	if tail, ok := strings.CutPrefix(r.Path, "~/"); ok {
		name = "home/" + tail
	}
	switch r.Action {
	case filesystem.Canonicalize:
		result.Path = "/" + name
		if l.changeCwd && l.calls > 2 {
			result.Path = "/changed"
		}
	case filesystem.Stat, filesystem.StatTarget:
		info, err := fs.Stat(l.tree, name)
		if err != nil {
			return result, err
		}
		result.Info = public.FileInfo{Mode: info.Mode(), Size: info.Size()}
	case filesystem.List:
		items, err := fs.ReadDir(l.tree, name)
		if err != nil {
			return result, err
		}
		for _, item := range items {
			result.Entries = append(result.Entries, public.FileInfo{Name: item.Name(), Mode: item.Type()})
		}
	case filesystem.Read:
		data, err := fs.ReadFile(l.tree, name)
		if err != nil {
			return result, err
		}
		if len(data) > filesystem.MaxBytes {
			return result, public.ErrFileLimit
		}
		result.Data = data[:min(int(r.Limit), len(data))]
	default:
		return result, fs.ErrInvalid
	}
	return result, nil
}

func (l *scanLink) scan(ctx context.Context) (*sessionpub.WorkspaceContext, error) {
	member := uuid.NewV7()
	access := shared.ForwardAccess{Tenant: uuid.NewV7(), Principal: member, Scope: domain.Caller{MemberID: member, Session: true}}
	files := filesystem.ContextFiles(l, shared.Machine{Tenant: access.Tenant}, access, "repo/sub/app")
	return scanContext(ctx, files)
}

func TestProjectSnapshotOrderingAndBounds(t *testing.T) {
	t.Parallel()
	fill := strings.Repeat("x", maxInstructionBytes-5)
	link := scanLink{tree: fstest.MapFS{
		"repo/.git":                                 {},
		"repo/AGENTS.md":                            {Data: []byte("root")},
		"repo/sub/AGENTS.override.md":               {Data: []byte(fill + "\U0001F600")},
		"repo/sub/app/AGENTS.md":                    {Data: []byte("z")},
		"repo/skills/test/SKILL.md":                 {Data: []byte("---\nname: test\ndescription: root\n---\n")},
		"repo/sub/app/.agents/skills/test/SKILL.md": {Data: []byte("---\ndescription: >\n  near\n  cwd\n---\nprivate body")},
		"repo/sub/app/skills/.ignored/SKILL.md":     {Data: []byte("---\ndescription: hidden\n---\n")},
		"repo/sub/app/skills/link":                  {Mode: fs.ModeSymlink, Data: []byte("../.agents/skills")},
	}}
	got, err := link.scan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []sessionpub.ProjectInstruction{{Path: "../../AGENTS.md", Text: "root"}, {Path: "../AGENTS.override.md", Text: fill}}
	if !got.Incomplete || !slices.Equal(got.Instructions, want) {
		t.Fatal("instruction order, UTF-8 cutoff or no-backfill invariant failed")
	}
	skills := []sessionpub.Skill{{Name: "test", Description: "near cwd", Path: ".agents/skills/test/SKILL.md"}}
	if !slices.Equal(got.Skills, skills) {
		t.Fatalf("metadata projection: %+v", got.Skills)
	}
	link.changeCwd = true
	link.calls = 0
	if view, err := link.scan(t.Context()); view != nil || !errors.Is(err, public.ErrRevisionConflict) {
		t.Fatalf("changed directory returned evidence: %v", err)
	}
}

func TestScanBudgetPreservesInstructions(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("a", maxInstructionBytes)
	link := scanLink{tree: fstest.MapFS{"repo/sub/app/.git": {}, "repo/sub/app/AGENTS.md": {Data: []byte(full)}}}
	for i := range 300 {
		link.tree[fmt.Sprintf("repo/sub/app/skills/%03d/SKILL.md", i)] = &fstest.MapFile{Data: []byte("---\ndescription: " + strings.Repeat("x", 1024) + "\n---\n")}
	}
	view, err := link.scan(t.Context())
	if err != nil || !view.Incomplete || link.calls != 256 || len(view.Instructions) != 1 || view.Instructions[0].Text != full {
		t.Fatalf("scan limit: %d calls, %v", link.calls, err)
	}
	size := len(view.Cwd) + len(full) + len(view.Instructions[0].Path)
	for _, skill := range view.Skills {
		size += len(skill.Name) + len(skill.Path) + len(skill.Description)
	}
	if size > maxTotalContextBytes || len(view.Skills) == 0 {
		t.Fatalf("bounded result: %d bytes", size)
	}
}

func TestInstructionLimitDoesNotBackfill(t *testing.T) {
	t.Parallel()
	link := scanLink{tree: fstest.MapFS{
		"repo/.git":              {},
		"repo/AGENTS.md":         {Data: []byte{0xff}},
		"repo/sub/AGENTS.md":     {Data: make([]byte, filesystem.MaxBytes+1)},
		"repo/sub/app/AGENTS.md": {Data: []byte("must not backfill")},
	}}
	view, err := link.scan(t.Context())
	if err != nil || !view.Incomplete || len(view.Instructions) != 0 {
		t.Fatalf("unexpected coverage: %+v, %v", view, err)
	}
}

func TestUserGlobalContextDiscoveryAndProjectPrecedence(t *testing.T) {
	t.Parallel()
	link := scanLink{tree: fstest.MapFS{
		"home/.agents/AGENTS.md":                 {Data: []byte("global agents")},
		"home/.memoh/AGENTS.override.md":         {Data: []byte("global memoh override")},
		"home/.codex/AGENTS.md":                  {Data: []byte("global codex")},
		"home/.agents/skills/shared/SKILL.md":    {Data: []byte("---\nname: shared\ndescription: global shared\n---\n")},
		"home/.codex/skills/globalonly/SKILL.md": {Data: []byte("---\nname: globalonly\ndescription: codex skill\n---\n")},
		"repo/.git":                              {},
		"repo/AGENTS.md":                         {Data: []byte("project root")},
		"repo/sub/app/skills/shared/SKILL.md":    {Data: []byte("---\nname: shared\ndescription: project override\n---\n")},
	}}
	got, err := link.scan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wantInstructions := []sessionpub.ProjectInstruction{
		{Path: "~/.agents/AGENTS.md", Text: "global agents"},
		{Path: "~/.memoh/AGENTS.override.md", Text: "global memoh override"},
		{Path: "~/.codex/AGENTS.md", Text: "global codex"},
		{Path: "../../AGENTS.md", Text: "project root"},
	}
	if got.Incomplete || !slices.Equal(got.Instructions, wantInstructions) {
		t.Fatalf("instructions = %+v (incomplete=%t), want %+v", got.Instructions, got.Incomplete, wantInstructions)
	}
	wantSkills := []sessionpub.Skill{
		{Name: "globalonly", Description: "codex skill", Path: "~/.codex/skills/globalonly/SKILL.md"},
		{Name: "shared", Description: "project override", Path: "skills/shared/SKILL.md"},
	}
	if !slices.Equal(got.Skills, wantSkills) {
		t.Fatalf("skills = %+v, want %+v", got.Skills, wantSkills)
	}
}

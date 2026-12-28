package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

var ErrScanBudget = errors.New("project scan request limit reached")

// A scan runs serially on one already selected connection. The holder checks
// the original member and target on each call, including forwarded reads.
type contextScan struct {
	target    shared.Machine
	access    shared.ForwardAccess
	remaining int
}

func ContextFiles(link ClientLink, target shared.Machine, access shared.ForwardAccess, directory string) *Files {
	return &Files{link: link, dirs: []string{directory}, scan: &contextScan{target: target, access: access, remaining: 256}}
}

func (s *contextScan) read(ctx context.Context, link Link, r Request) (Result, error) {
	if _, login := authctx.FromContext(ctx); login || !s.access.ValidClientScope() || s.target.Tenant != s.access.Tenant || !r.ValidContextRead() {
		return Result{}, shared.Forbidden()
	}
	// Reserve the last request to verify the original working directory.
	if s.remaining == 0 || (s.remaining == 1 && r.Action != Canonicalize) {
		return Result{}, ErrScanBudget
	}
	s.remaining--
	r.ContextRead, r.ClientAccess, r.AccessRevision = true, s.access, s.access.Revision
	return link.FileCall(ctx, s.target, r)
}

// ValidContextRead is shared by the connector and the connection holder.
// Only the scanner chooses parent hops. The daemon enforces the file root.
func (r Request) ValidContextRead() bool {
	if len(r.Directories) != 1 || r.Validate() != nil || r.Offset != 0 || r.Cursor != "" || r.Destination != "" || len(r.Data) != 0 || r.Mode != 0 || r.ClientPatch != nil {
		return false
	}
	if r.Action != Read && r.Limit != 0 {
		return false
	}
	return r.validContextPath()
}

func (r Request) validContextPath() bool {
	if r.Action == Canonicalize || r.Action == StatTarget {
		return r.Path == "."
	}
	p := r.Path
	if tail, ok := strings.CutPrefix(p, "~/"); ok {
		return r.validUserContextPath(tail)
	}
	for strings.HasPrefix(p, "../") {
		p = p[3:]
	}
	switch p {
	case ".git", ".agents":
		return r.Action == Stat
	case "AGENTS.md", "AGENTS.override.md":
		return r.Action == Stat || r.Action == Read && r.Limit > 0 && r.Limit <= 32769
	}
	return r.validSkillPath(strings.TrimPrefix(p, ".agents/"))
}

func (r Request) validUserContextPath(p string) bool {
	if !fs.ValidPath(p) || strings.ContainsAny(p, `:\`) {
		return false
	}
	root, rest, hasRest := strings.Cut(p, "/")
	switch root {
	case ".agents", ".memoh", ".codex":
	default:
		return false
	}
	if !hasRest {
		return r.Action == Stat
	}
	switch rest {
	case "AGENTS.md", "AGENTS.override.md":
		return r.Action == Stat || r.Action == Read && r.Limit > 0 && r.Limit <= 32769
	}
	return r.validSkillPath(rest)
}

func (r Request) validSkillPath(p string) bool {
	root, tail, _ := strings.Cut(p, "/")
	if root != "skills" || !fs.ValidPath(p) || strings.ContainsAny(p, `:\`) {
		return false
	}
	for part := range strings.SplitSeq(tail, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	if r.Action == Stat || r.Action == List {
		return true
	}
	return r.Action == Read && strings.HasSuffix(p, "/SKILL.md") && r.Limit > 0 && r.Limit <= 8192
}

package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxUserInstructionRead = 32769
	maxUserSkillRead       = 8192
)

// doUserContext serves strictly read-only context scans of built-in user
// instruction and skill roots (~/.agents, ~/.memoh, ~/.codex) while keeping
// daemon state, profiles, credentials, and arbitrary home files unreachable.
func (f *Files) doUserContext(ctx context.Context, r Request) (Result, error) {
	rootName, rel, ok := parseUserContextPath(r)
	if !ok {
		return Result{}, fs.ErrPermission
	}
	if err := f.acquire(ctx); err != nil {
		return Result{}, err
	}
	defer func() { <-f.gate }()
	if _, err := f.Base(); err != nil {
		return Result{}, err
	}
	userRoot, physical, err := f.openUserContextRoot(rootName)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = userRoot.Close() }()
	localName := "."
	if rel != "" {
		localName = filepath.FromSlash(rel)
		if !filepath.IsLocal(localName) || !canonicalComponents(localName) {
			return Result{}, fs.ErrPermission
		}
	}
	scoped := &Files{root: userRoot, base: physical}
	switch r.Action {
	case Stat:
		return scoped.stat(localName, false)
	case List:
		return scoped.list(localName, int(r.Limit), r.Cursor)
	case Read:
		return read(userRoot, localName, r.Offset, r.Limit)
	default:
		return Result{}, fs.ErrPermission
	}
}

func (f *Files) openUserContextRoot(rootName string) (*os.Root, string, error) {
	homeFn := f.homeDir
	if homeFn == nil {
		homeFn = os.UserHomeDir
	}
	home, err := homeFn()
	if err != nil || !filepath.IsAbs(home) {
		return nil, "", fs.ErrNotExist
	}
	physical, info, err := physicalDirectory(filepath.Join(home, rootName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
			return nil, "", fs.ErrNotExist
		}
		return nil, "", fs.ErrPermission
	}
	if excludeState(f.state, physical, info) != nil || excludeProfile(f.profile, info) != nil {
		return nil, "", fs.ErrPermission
	}
	userRoot, err := os.OpenRoot(physical)
	if err != nil {
		return nil, "", fs.ErrPermission
	}
	pinned, err := userRoot.Stat(".")
	if err != nil || !os.SameFile(pinned, info) {
		_ = userRoot.Close()
		return nil, "", fs.ErrPermission
	}
	return userRoot, physical, nil
}

func parseUserContextPath(r Request) (string, string, bool) {
	if !validUserContextRequestShape(r) {
		return "", "", false
	}
	tail, ok := strings.CutPrefix(r.Path, "~/")
	if !ok || !fs.ValidPath(tail) || strings.ContainsAny(tail, `:\`) {
		return "", "", false
	}
	rootName, rest, hasRest := strings.Cut(tail, "/")
	if !isBuiltInUserContextRoot(rootName) {
		return "", "", false
	}
	if !hasRest {
		return rootName, "", r.Action == Stat
	}
	if validUserContextSubpath(r, rest) {
		return rootName, rest, true
	}
	return "", "", false
}

func validUserContextRequestShape(r Request) bool {
	if r.Offset != 0 || r.Cursor != "" || r.Destination != "" || len(r.Data) != 0 || r.Mode != 0 {
		return false
	}
	return r.Action == Read || r.Limit == 0
}

func isBuiltInUserContextRoot(name string) bool {
	return name == ".agents" || name == ".memoh" || name == ".codex"
}

func validUserContextSubpath(r Request, rest string) bool {
	if rest == "AGENTS.md" || rest == "AGENTS.override.md" {
		return r.Action == Stat || (r.Action == Read && r.Limit > 0 && r.Limit <= maxUserInstructionRead)
	}
	root, sub, _ := strings.Cut(rest, "/")
	if root != "skills" {
		return false
	}
	for part := range strings.SplitSeq(sub, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	if r.Action == Stat || r.Action == List {
		return true
	}
	return r.Action == Read && strings.HasSuffix(rest, "/SKILL.md") && r.Limit > 0 && r.Limit <= maxUserSkillRead
}

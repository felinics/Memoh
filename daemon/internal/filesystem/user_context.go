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
	return f.executeUserContext(userRoot, physical, rel, r)
}

func (f *Files) executeUserContext(userRoot *os.Root, physical, rel string, r Request) (Result, error) {
	localName, ok := userContextLocalPath(rel)
	if !ok {
		return Result{}, fs.ErrPermission
	}
	scoped := &Files{root: userRoot, base: physical}
	if f.private != nil {
		if baseRel, inHome := relativeParts(physical, f.private.home); inHome {
			scoped.private = f.private
			scoped.baseRel = baseRel
		}
	}
	mode, ok := actionAccessMode(r.Action)
	if !ok {
		return Result{}, fs.ErrPermission
	}
	relPath, checkedInfo, err := scoped.private.checkAccess(userRoot, scoped.baseRel, localName, mode)
	if err != nil {
		return Result{}, fs.ErrPermission
	}
	return scoped.dispatchUserContext(localName, relPath, checkedInfo, r)
}

func userContextLocalPath(rel string) (string, bool) {
	if rel == "" {
		return ".", true
	}
	localName := filepath.FromSlash(rel)
	return localName, filepath.IsLocal(localName) && canonicalComponents(localName)
}

func (f *Files) dispatchUserContext(localName string, relPath []string, checkedInfo fs.FileInfo, r Request) (Result, error) {
	switch r.Action {
	case Stat:
		return f.stat(localName, false)
	case List:
		return f.list(localName, relPath, checkedInfo, int(r.Limit), r.Cursor)
	case Read:
		return f.readChecked(localName, r.Offset, r.Limit)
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
	if excludePrivate(physical, info, f.state, f.profile) != nil {
		return nil, "", fs.ErrPermission
	}
	if excludeAdditionalPaths(physical, info, f.privateDirs) != nil {
		return nil, "", fs.ErrPermission
	}
	if f.private.checkExternal(physical, info) != nil {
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

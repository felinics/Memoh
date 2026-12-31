package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type pinnedParents struct {
	current *os.Root
	parents []*os.Root
	rel     []string
	relLens []int
	private *privateBoundary
}

// Mutations must not follow a link substituted after preflight, even
// if it points at an identical file elsewhere inside the authorized tree.
// Pin each component and check its identity before descending or creating.
func editParentChecked(root *os.Root, dir string, create bool, mode fs.FileMode, private *privateBoundary, baseRel []string) (*os.Root, []string, error) {
	current, err := root.OpenRoot(".")
	if err != nil {
		return nil, nil, err
	}
	p := &pinnedParents{current: current, rel: slices.Clone(baseRel), private: private}
	defer p.closeAll()
	if err = checkPinnedDir(p.current, p.rel, private); err != nil {
		return nil, nil, err
	}
	for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
		if err = p.step(part, create, mode); err != nil {
			return nil, nil, err
		}
	}
	if err = checkPinnedDir(p.current, p.rel, private); err != nil {
		return nil, nil, err
	}
	result := p.current
	p.current = nil
	return result, p.rel, nil
}

func (p *pinnedParents) step(part string, create bool, mode fs.FileMode) error {
	switch part {
	case "", ".":
		return nil
	case "..":
		return p.pop()
	default:
		return p.descend(part, create, mode)
	}
}

func (p *pinnedParents) pop() error {
	if len(p.parents) == 0 {
		return fs.ErrPermission
	}
	_ = p.current.Close()
	last := len(p.parents) - 1
	p.current = p.parents[last]
	p.parents = p.parents[:last]
	p.rel = p.rel[:p.relLens[len(p.relLens)-1]]
	p.relLens = p.relLens[:len(p.relLens)-1]
	return checkPinnedDir(p.current, p.rel, p.private)
}

func (p *pinnedParents) descend(part string, create bool, mode fs.FileMode) error {
	if len(p.parents) >= 128 {
		return ErrLimit
	}
	nextRel := append(slices.Clone(p.rel), part)
	next, err := editChildChecked(p.current, part, create, mode, p.private, nextRel)
	if err != nil {
		return err
	}
	p.parents = append(p.parents, p.current)
	p.relLens = append(p.relLens, len(p.rel))
	p.current = next
	p.rel = nextRel
	return nil
}

func (p *pinnedParents) closeAll() {
	for _, parent := range p.parents {
		_ = parent.Close()
	}
	if p.current != nil {
		_ = p.current.Close()
	}
}

func checkPinnedDir(dir *os.Root, rel []string, private *privateBoundary) error {
	if private == nil {
		return nil
	}
	info, err := dir.Stat(".")
	if err != nil {
		return err
	}
	return private.checkDir(rel, info)
}

func editChildChecked(parent *os.Root, name string, create bool, mode fs.FileMode, private *privateBoundary, nextRel []string) (*os.Root, error) {
	if err := private.checkDescend(nextRel); err != nil {
		return nil, err
	}
	before, err := parent.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		if private.forbidCreateParent(nextRel) {
			return nil, fs.ErrPermission
		}
		if err = parent.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		before, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if before.Mode().Type() != fs.ModeDir {
		if private.matchesInfo(before) {
			return nil, fs.ErrPermission
		}
		return nil, ErrConflict
	}
	if err = private.checkDir(nextRel, before); err != nil {
		return nil, err
	}
	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := next.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = next.Close()
		return nil, ErrConflict
	}
	if err = private.checkDir(nextRel, after); err != nil {
		_ = next.Close()
		return nil, err
	}
	return next, nil
}

func (f *Files) mkdirAll(name string, mode fs.FileMode) error {
	dir, leaf := filepath.Split(strings.TrimRight(name, string(filepath.Separator)))
	parent, parentRel, err := editParentChecked(f.root, dir, true, mode, f.private, f.baseRel)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if leaf == "." || leaf == ".." {
		return nil
	}
	if err = f.checkParentAndLeaf(parent, parentRel, leaf, accessMutate); err != nil {
		return err
	}
	// A newly created directory need not grant read access to its creator.
	if err = parent.Mkdir(leaf, mode); !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := parent.Lstat(leaf)
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeDir {
		return ErrConflict
	}
	return nil
}

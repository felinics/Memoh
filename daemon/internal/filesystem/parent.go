package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Mutations must not follow a link substituted after preflight, even
// if it points at an identical file elsewhere inside the authorized tree.
// Pin each component and check its identity before descending or creating.
func editParent(root *os.Root, dir string, create bool, mode fs.FileMode) (*os.Root, error) {
	current, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	var parents []*os.Root
	defer func() {
		for _, p := range parents {
			_ = p.Close()
		}
		if current != nil {
			_ = current.Close()
		}
	}()
	for part := range strings.SplitSeq(dir, string(filepath.Separator)) {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parents) == 0 {
				return nil, fs.ErrPermission
			}
			_ = current.Close()
			current = parents[len(parents)-1]
			parents = parents[:len(parents)-1]
			continue
		}
		if len(parents) >= 128 {
			return nil, ErrLimit
		}
		next, err := editChild(current, part, create, mode)
		if err != nil {
			return nil, err
		}
		parents = append(parents, current)
		current = next
	}
	result := current
	current = nil
	return result, nil
}

func editChild(parent *os.Root, name string, create bool, mode fs.FileMode) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err = parent.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		before, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, err
	}
	if before.Mode().Type() != fs.ModeDir {
		return nil, ErrConflict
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
	return next, nil
}

func mkdirAll(root *os.Root, name string, mode fs.FileMode) error {
	dir, leaf := filepath.Split(strings.TrimRight(name, string(filepath.Separator)))
	parent, err := editParent(root, dir, true, mode)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if leaf == "." || leaf == ".." {
		return nil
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

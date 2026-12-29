package cliapp

import (
	"os"
	"path/filepath"
)

// disjointFromDirs ensures stateDir is neither equal to, inside, nor an
// ancestor of any target directory by walking resolved OS file identities in
// both directions.
func disjointFromDirs(stateDir string, targets ...string) bool {
	resolvedState, stateInfo, ok := resolveDirIdentity(stateDir)
	if !ok {
		return false
	}
	for _, target := range targets {
		if target == "" {
			continue
		}
		resolvedTarget, targetInfo, targetOK := resolveDirIdentity(target)
		if !targetOK {
			return false
		}
		if hasAncestorSameFile(resolvedState, targetInfo) ||
			hasAncestorSameFile(resolvedTarget, stateInfo) {
			return false
		}
	}
	return true
}

func hasAncestorSameFile(path string, target os.FileInfo) bool {
	for cur := path; ; {
		info, err := os.Stat(cur)
		if err != nil {
			return true
		}
		if os.SameFile(info, target) {
			return true
		}
		next := filepath.Dir(cur)
		if next == cur {
			return false
		}
		cur = next
	}
}

package cliapp

import (
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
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

// projectAllowedWithPrivateDirs verifies that project does not conflict with
// any private directory. Non-home projects must remain disjoint in both
// directions; when project is the current user's physical home directory,
// private directories may live strictly beneath it, while project must still
// not equal or lie inside any private directory. Any resolution failure fails
// closed.
func projectAllowedWithPrivateDirs(project string, privateDirs ...string) bool {
	resolvedProject, projectInfo, ok := resolveDirIdentity(project)
	if !ok {
		return false
	}
	if !trustedpath.IsUserHome(projectInfo) {
		return disjointFromDirs(project, privateDirs...)
	}
	for _, target := range privateDirs {
		if target == "" {
			continue
		}
		_, targetInfo, targetOK := resolveDirIdentity(target)
		if !targetOK || hasAncestorSameFile(resolvedProject, targetInfo) {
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

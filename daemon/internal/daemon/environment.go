package daemon

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

// Inherit the daemon's working environment, including the adjusted PWD, while
// keeping daemon settings and the owner's login out of every terminal script.
func processEnv(spawn upstream.SpawnSpec, base, profilePath, stateDir string) ([]string, []string, string, error) {
	dir, err := filesystem.Resolve(spawn.Directories, spawn.Dir)
	if err != nil {
		return nil, nil, "", err
	}
	if base != "" {
		dir, err = filesystem.Resolve([]string{base}, dir)
		if err != nil {
			return nil, nil, "", err
		}
	}
	env := slices.DeleteFunc(proc.Environment(dir), func(entry string) bool {
		name, value, _ := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		// Scripts may select their own destination, never the owner's default.
		if key == "MEMOH_SERVER" || key == "MEMOH_TENANT" || key == "MEMOH_TEAM" || toolipc.ReservedEnv(key) {
			return true
		}
		// Strip inherited XDG dirs when they point to the daemon's own config/state root
		// so internal daemon paths never leak into managed PTY subprocesses.
		switch key {
		case "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME":
			return pointsToDaemonDir(value, profilePath, stateDir)
		}
		return false
	})
	// This also applies when no tool credential exists or socket setup fails.
	env = append(env, "MEMOH_NO_PROFILE=1")
	seen := make(map[string]bool, len(spawn.Env))
	for _, entry := range spawn.Env {
		name, _, ok := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		if !ok || key == "" || strings.ContainsRune(entry, 0) || toolipc.ReservedEnv(key) || seen[key] {
			return nil, nil, "", errors.New("daemon: invalid command environment")
		}
		seen[key] = true
	}
	return env, spawn.Env, dir, nil
}

// acpBaseEnv returns the sanitized working environment for external ACP subprocesses,
// stripping daemon credentials, login settings, and internal daemon XDG roots.
func acpBaseEnv(dir, profilePath, stateDir string) []string {
	env := slices.DeleteFunc(proc.Environment(dir), func(entry string) bool {
		name, value, _ := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		if key == "MEMOH_SERVER" || key == "MEMOH_TENANT" || key == "MEMOH_TEAM" || toolipc.ReservedEnv(key) {
			return true
		}
		switch key {
		case "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME":
			return pointsToDaemonDir(value, profilePath, stateDir)
		}
		return false
	})
	return append(env, "MEMOH_NO_PROFILE=1")
}

func pointsToDaemonDir(val, profilePath, stateDir string) bool {
	cleaned := strings.TrimSpace(val)
	if cleaned == "" {
		return false
	}
	cleaned = filepath.Clean(cleaned)
	if profilePath != "" {
		profileDir := filepath.Dir(filepath.Clean(profilePath))
		xdgRoot := filepath.Dir(profileDir)
		if cleaned == profileDir || cleaned == xdgRoot || pathWithin(profileDir, cleaned) {
			return true
		}
	}
	if stateDir != "" {
		sd := filepath.Clean(stateDir)
		if cleaned == sd || pathWithin(sd, cleaned) {
			return true
		}
	}
	return false
}

func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

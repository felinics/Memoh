package daemon

import (
	"errors"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Inherit the daemon's working environment, including the adjusted PWD, while
// keeping daemon settings and the owner's login out of every terminal script.
func processEnv(spawn upstream.SpawnSpec, base string) ([]string, []string, string, error) {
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
		name, _, _ := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		// Scripts may select their own destination, never the owner's default.
		return key == "MEMOH_SERVER" || key == "MEMOH_TENANT" || key == "MEMOH_TEAM" || toolipc.ReservedEnv(key)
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

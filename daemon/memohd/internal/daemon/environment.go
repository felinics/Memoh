package daemon

import (
	"errors"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// Inherit the daemon's working environment, including the adjusted PWD, while
// keeping its internal MEMOHD_* settings out of every terminal script.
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
		key, _, _ := strings.Cut(entry, "=")
		return strings.HasPrefix(strings.ToUpper(key), "MEMOHD_")
	})
	seen := make(map[string]bool, len(spawn.Env))
	for _, entry := range spawn.Env {
		name, _, ok := strings.Cut(entry, "=")
		key := strings.ToUpper(name)
		if !ok || key == "" || strings.ContainsRune(entry, 0) || strings.HasPrefix(key, "MEMOHD_") || seen[key] {
			return nil, nil, "", errors.New("daemon: invalid command environment")
		}
		seen[key] = true
	}
	return env, spawn.Env, dir, nil
}

//go:build unix

package npmupdate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type updateLock struct {
	file *os.File
}

func acquireUpdateLock(root *os.Root) (*updateLock, error) {
	f, err := root.OpenFile(LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
			return nil, ErrUpdateLocked
		}
		return nil, err
	}
	return &updateLock{file: f}, nil
}

func (l *updateLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	err := errors.Join(syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN), l.file.Close())
	l.file = nil
	return err
}

func locateNpmCLI(nodePath string, lookupEnv func(string) (string, bool)) (string, error) {
	binDir := filepath.Dir(nodePath)
	nodeRoot := filepath.Dir(binDir)
	candidates := []string{
		filepath.Join(nodeRoot, "lib", "node_modules", "npm", "bin", "npm-cli.js"),
		filepath.Join(binDir, "npm"),
	}
	if pathVal, ok := lookupEnv("PATH"); ok {
		for dir := range strings.SplitSeq(pathVal, string(os.PathListSeparator)) {
			if filepath.IsAbs(dir) {
				candidates = append(candidates, filepath.Join(dir, "npm"))
			}
		}
	}
	for _, cand := range candidates {
		resolved, err := resolveRealPath(cand)
		if err != nil {
			continue
		}
		if filepath.Base(resolved) == "npm-cli.js" {
			return resolved, nil
		}
	}
	return "", ErrInstallationInvalid
}

func isolatedBaseEnv(nodePath, npmrcPath string, lookupEnv func(string) (string, bool)) []string {
	allow := []string{"HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "SSL_CERT_FILE", "SSL_CERT_DIR"}
	env := make([]string, 0, len(allow)+8)
	for _, key := range allow {
		if val, ok := lookupEnv(key); ok && val != "" {
			env = append(env, key+"="+val)
		}
	}
	pathVal := "/usr/bin:/bin"
	if nodeDir := filepath.Dir(nodePath); filepath.IsAbs(nodeDir) {
		pathVal = nodeDir + ":" + pathVal
	}
	env = append(env,
		"PATH="+pathVal,
		"NPM_CONFIG_USERCONFIG="+npmrcPath,
		"NPM_CONFIG_GLOBALCONFIG="+npmrcPath,
		"NPM_CONFIG_REGISTRY="+DefaultRegistry,
		"NPM_CONFIG_IGNORE_SCRIPTS=true",
		"NPM_CONFIG_AUDIT=false",
		"NPM_CONFIG_FUND=false",
		"NPM_CONFIG_UPDATE_NOTIFIER=false",
		"NPM_CONFIG_STRICT_SSL=true",
	)
	return env
}

func verifySameVolume(a, b string) bool {
	var statA, statB syscall.Stat_t
	if syscall.Stat(a, &statA) != nil || syscall.Stat(b, &statB) != nil {
		return false
	}
	return statA.Dev == statB.Dev
}

func checkBinaryWritable(_ string) error { return nil }

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func waitProcessExit(ctx context.Context, pid int) error {
	if pid <= 0 {
		return nil
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for processAlive(pid) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func runNativeVersionJSON(ctx context.Context, binary string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, "version", "--json")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	return cmd.Output()
}

func setExecMode(f *os.File) error {
	return f.Chmod(0o700)
}

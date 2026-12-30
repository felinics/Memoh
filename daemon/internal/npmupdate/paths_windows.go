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

	"golang.org/x/sys/windows"
)

type updateLock struct {
	file *os.File
}

func acquireUpdateLock(root *os.Root) (*updateLock, error) {
	f, err := root.OpenFile(LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	var ol windows.Overlapped
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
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
	var ol windows.Overlapped
	err := errors.Join(windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &ol), l.file.Close())
	l.file = nil
	return err
}

func locateNpmCLI(nodePath string, _ func(string) (string, bool)) (string, error) {
	nodeDir := filepath.Dir(nodePath)
	candidates := []string{
		filepath.Join(nodeDir, "node_modules", "npm", "bin", "npm-cli.js"),
		filepath.Join(filepath.Dir(nodeDir), "node_modules", "npm", "bin", "npm-cli.js"),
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
	allow := []string{"SystemRoot", "WINDIR", "TEMP", "TMP", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "SystemDrive", "PATHEXT", "COMSPEC"}
	env := make([]string, 0, len(allow)+8)
	sysRoot := `C:\Windows`
	for _, key := range allow {
		if val, ok := lookupEnv(key); ok && val != "" {
			if strings.EqualFold(key, "SystemRoot") {
				sysRoot = val
			}
			env = append(env, key+"="+val)
		}
	}
	pathVal := filepath.Dir(nodePath) + ";" + filepath.Join(sysRoot, "System32")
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
	volA := strings.ToLower(filepath.VolumeName(a))
	volB := strings.ToLower(filepath.VolumeName(b))
	return volA != "" && volA == volB
}

func checkBinaryWritable(path string) error {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Opening without share flags succeeds only when no process has the image mapped or open.
	h, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL|syscall.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if errors.Is(err, syscall.Errno(32)) || errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			return ErrBinaryBusy
		}
		if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
			return nil
		}
		return err
	}
	_ = syscall.CloseHandle(h)
	return nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)) //nolint:gosec // G115: validated positive PID.
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

func waitProcessExit(ctx context.Context, pid int) error {
	if pid <= 0 {
		return nil
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec // G115: validated positive PID.
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(h) }()
	for {
		event, waitErr := windows.WaitForSingleObject(h, 200)
		if waitErr != nil || event == windows.WAIT_OBJECT_0 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func runNativeVersionJSON(ctx context.Context, binary string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, "version", "--json") //nolint:gosec // G204: verified absolute native binary path.
	cmd.Env = []string{}
	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+sysRoot)
	}
	return cmd.Output()
}

func setExecMode(_ *os.File) error { return nil }

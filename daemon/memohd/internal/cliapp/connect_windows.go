package cliapp

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
)

const (
	requirePinnedLauncher = true

	// Win32 flags for GetFinalPathNameByHandle.
	winFileNameNormalized = 0x0
	winVolumeNameDOS      = 0x0
	winVolumeNameGUID     = 0x1

	winVolumeGUIDPrefix = `\\?\Volume`
	winUNCPrefix        = `\\?\UNC\`
	maxFinalPathRetries = 4
)

func resolveDirIdentity(dir string) (string, os.FileInfo, bool) {
	if !filepath.IsAbs(dir) {
		return "", nil, false
	}
	h, err := openDirHandle(dir)
	if err != nil {
		return "", nil, false
	}
	f := os.NewFile(uintptr(h), dir)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return "", nil, false
	}
	finalPath, ok := selectWindowsFinalPath(func(flags uint32) (string, error) {
		return finalPathByHandle(h, flags)
	})
	runtime.KeepAlive(f)
	if !ok {
		return "", nil, false
	}
	resolvedInfo, err := os.Stat(finalPath)
	if err != nil || !resolvedInfo.IsDir() || !os.SameFile(info, resolvedInfo) {
		return "", nil, false
	}
	return finalPath, info, true
}

func openDirHandle(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(
		name,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
}

func finalPathByHandle(h windows.Handle, flags uint32) (string, error) {
	size := uint32(windows.MAX_PATH)
	for range maxFinalPathRetries {
		buf := make([]uint16, size)
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], size, flags)
		if err != nil {
			return "", err
		}
		if n == 0 || n > windows.MAX_LONG_PATH {
			return "", errors.New("invalid final path length")
		}
		if n < size {
			return windows.UTF16ToString(buf[:n]), nil
		}
		size = n + 1
	}
	return "", errors.New("final path size did not stabilize")
}

// selectWindowsFinalPath prefers a normalized local VOLUME_NAME_GUID path so
// SUBST drive mappings and mount points expose their real traversable parent
// chain. If a volume GUID path is unavailable (such as on SMB shares), only a
// normalized extended-length UNC path is accepted.
func selectWindowsFinalPath(query func(flags uint32) (string, error)) (string, bool) {
	if guidPath, err := query(winVolumeNameGUID | winFileNameNormalized); err == nil && isWindowsVolumeGUIDPath(guidPath) {
		return guidPath, true
	}
	dosPath, err := query(winVolumeNameDOS | winFileNameNormalized)
	if err == nil && isWindowsUNCPath(dosPath) {
		return dosPath, true
	}
	return "", false
}

func isWindowsVolumeGUIDPath(path string) bool {
	if len(path) <= len(winVolumeGUIDPrefix) || !strings.EqualFold(path[:len(winVolumeGUIDPrefix)], winVolumeGUIDPrefix) {
		return false
	}
	guidText, _, ok := strings.Cut(path[len(winVolumeGUIDPrefix):], `\`)
	if !ok || !strings.HasPrefix(guidText, "{") || !strings.HasSuffix(guidText, "}") {
		return false
	}
	_, err := windows.GUIDFromString(guidText)
	return err == nil
}

func isWindowsUNCPath(path string) bool {
	if len(path) <= len(winUNCPrefix) || !strings.EqualFold(path[:len(winUNCPrefix)], winUNCPrefix) {
		return false
	}
	server, shareAndRest, ok := strings.Cut(path[len(winUNCPrefix):], `\`)
	if !ok || server == "" {
		return false
	}
	share, _, _ := strings.Cut(shareAndRest, `\`)
	return share != ""
}

func ensurePrivateBaseDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !statelock.PrivateToUser(dir, info) {
			return clikit.Configf("pairing config directory is not private to the current user")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return clikit.Configf("cannot inspect the pairing config directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return clikit.Configf("cannot create the pairing config directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !statelock.PrivateToUser(dir, info) {
		return clikit.Configf("pairing config directory is not private to the current user")
	}
	return nil
}

func verifyExclusivePrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && statelock.PrivateToUser(dir, info)
}

func handoffPairedDaemon(launcher string, pinned *service.Executable, canonicalArgs []string, cfg config, stderr io.Writer) int {
	if launcher == "" {
		return serveWithRestart("", nil, canonicalArgs, cfg, stderr)
	}
	if pinned == nil || installedLauncher() != launcher || !service.OutsideProject(launcher, cfg.workdir, cfg.fileRoot) {
		return refuseLauncher(stderr)
	}
	stdin, err := restartPipe(cfg.token)
	if err != nil {
		return refuseLauncher(stderr)
	}
	defer func() { _ = stdin.Close() }()
	argv := append([]string{launcher, daemonCmd, daemonRunCmd}, canonicalArgs...)
	return handoff(pinned, argv, stdin, cleanDaemonEnv(os.Environ()), stderr)
}

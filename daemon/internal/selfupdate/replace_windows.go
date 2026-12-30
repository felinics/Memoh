//go:build windows

package selfupdate

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const replaceFileWriteThrough = 0x1

var replaceFileWProc = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

type oldProcessWaiter struct {
	handle windows.Handle
}

func prepareOldProcessWait(pid int) oldProcessWaiter {
	if pid <= 0 {
		return oldProcessWaiter{}
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid)) //nolint:gosec // G115: validated positive PID.
	if err != nil {
		return oldProcessWaiter{}
	}
	return oldProcessWaiter{handle: h}
}

func (w *oldProcessWaiter) hasHandle() bool {
	return w != nil && w.handle != 0
}

func (w *oldProcessWaiter) wait(ctx context.Context) error {
	if !w.hasHandle() {
		return nil
	}
	return waitHandleSignaled(ctx, w.handle)
}

func (w *oldProcessWaiter) close() {
	if w.hasHandle() {
		_ = windows.CloseHandle(w.handle)
		w.handle = 0
	}
}

func replaceBinaryAtomic(nativePath, stagedPath, backupPath, txID string) error {
	dir := filepath.Dir(nativePath)
	if filepath.Dir(stagedPath) != dir || filepath.Dir(backupPath) != dir {
		return errors.New("staged and backup paths must reside beside native binary")
	}
	if !verifySameVolume(nativePath, stagedPath) {
		return errors.New("staged binary must share a volume with the installed binary")
	}
	prevPath := filepath.Join(dir, stagedTempPrefix+txID+stagedTempPrevSuffix)
	err := callReplaceFileW(nativePath, stagedPath, prevPath)
	if err == nil {
		_ = os.Remove(prevPath)
		return nil
	}
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		return ErrBinaryBusy
	}
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		return moveFileReplace(stagedPath, nativePath)
	}
	return renameAsideWithRollback(nativePath, stagedPath, prevPath)
}

func restoreBinaryAtomic(nativePath, backupPath, expectedDigest string) error {
	if backupPath == "" || expectedDigest == "" {
		return errors.New(ErrCodeRollbackRequired)
	}
	gotDigest, err := fileSHA256(backupPath)
	if err != nil || gotDigest != expectedDigest {
		return errors.New(ErrCodeRollbackRequired)
	}
	dir := filepath.Dir(nativePath)
	tmpPath := filepath.Join(dir, ".memoh.restore."+rand.Text())
	if copyErr := copySingleFile(backupPath, tmpPath, true); copyErr != nil {
		_ = os.Remove(tmpPath)
		return copyErr
	}
	tmpDigest, err := fileSHA256(tmpPath)
	if err != nil || tmpDigest != expectedDigest {
		_ = os.Remove(tmpPath)
		return errors.New(ErrCodeRollbackRequired)
	}
	prevPath := filepath.Join(dir, ".memoh.restore."+rand.Text()+stagedTempPrevSuffix)
	if callErr := callReplaceFileW(nativePath, tmpPath, prevPath); callErr == nil {
		_ = os.Remove(prevPath)
		return nil
	}
	if moveErr := renameAsideWithRollback(nativePath, tmpPath, prevPath); moveErr != nil {
		_ = os.Remove(tmpPath)
		return moveErr
	}
	return nil
}

func restoreServiceDef(_, _ string) error { return nil }

func callReplaceFileW(nativePath, stagedPath, prevPath string) error {
	targetPtr, err := syscall.UTF16PtrFromString(nativePath)
	if err != nil {
		return err
	}
	stagedPtr, err := syscall.UTF16PtrFromString(stagedPath)
	if err != nil {
		return err
	}
	prevPtr, err := syscall.UTF16PtrFromString(prevPath)
	if err != nil {
		return err
	}
	r1, _, callErr := replaceFileWProc.Call(
		uintptr(unsafe.Pointer(targetPtr)), //nolint:gosec // G103: Win32 ReplaceFileW requires UTF-16 string pointers.
		uintptr(unsafe.Pointer(stagedPtr)), //nolint:gosec // G103: Win32 ReplaceFileW requires UTF-16 string pointers.
		uintptr(unsafe.Pointer(prevPtr)),   //nolint:gosec // G103: Win32 ReplaceFileW requires UTF-16 string pointers.
		replaceFileWriteThrough,
		0,
		0,
	)
	if r1 != 0 {
		return nil
	}
	return callErr
}

func moveFileReplace(src, dst string) error {
	srcPtr, err := syscall.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := syscall.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(srcPtr, dstPtr, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func renameAsideWithRollback(nativePath, stagedPath, prevPath string) error {
	_ = os.Remove(prevPath)
	if err := moveFileReplace(nativePath, prevPath); err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
			return ErrBinaryBusy
		}
		if !errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
			return err
		}
		return moveFileReplace(stagedPath, nativePath)
	}
	if err := moveFileReplace(stagedPath, nativePath); err != nil {
		_ = moveFileReplace(prevPath, nativePath)
		return err
	}
	_ = os.Remove(prevPath)
	return nil
}

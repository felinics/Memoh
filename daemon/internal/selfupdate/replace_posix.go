//go:build unix

package selfupdate

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

type oldProcessWaiter struct{}

func prepareOldProcessWait(_ int) oldProcessWaiter {
	return oldProcessWaiter{}
}

func (oldProcessWaiter) hasHandle() bool { return false }

func (oldProcessWaiter) wait(_ context.Context) error { return nil }

func (oldProcessWaiter) close() {}

func replaceBinaryAtomic(nativePath, stagedPath, backupPath, _ string) error {
	dir := filepath.Dir(nativePath)
	if filepath.Dir(stagedPath) != dir || filepath.Dir(backupPath) != dir {
		return errors.New("staged and backup paths must reside beside native binary")
	}
	if !verifySameVolume(dir, dir) || !trustedpath.TrustedFile(stagedPath, true) {
		return errors.New(ErrCodeValidationFailed)
	}
	if err := os.Rename(stagedPath, nativePath); err != nil {
		return err
	}
	syncParentDir(nativePath)
	return nil
}

func restoreBinaryAtomic(nativePath, backupPath, expectedDigest string) error {
	if backupPath == "" || expectedDigest == "" {
		return errors.New(ErrCodeRollbackRequired)
	}
	gotDigest, err := fileSHA256(backupPath)
	if err != nil || gotDigest != expectedDigest {
		return errors.New(ErrCodeRollbackRequired)
	}
	tmpPath := filepath.Join(filepath.Dir(nativePath), ".memoh.restore."+rand.Text())
	if copyErr := copySingleFile(backupPath, tmpPath, true); copyErr != nil {
		_ = os.Remove(tmpPath)
		return copyErr
	}
	tmpDigest, err := fileSHA256(tmpPath)
	if err != nil || tmpDigest != expectedDigest {
		_ = os.Remove(tmpPath)
		return errors.New(ErrCodeRollbackRequired)
	}
	if renameErr := os.Rename(tmpPath, nativePath); renameErr != nil {
		_ = os.Remove(tmpPath)
		return renameErr
	}
	syncParentDir(nativePath)
	return nil
}

func restoreServiceDef(serviceDefPath, serviceBackup string) error {
	if serviceDefPath == "" || serviceBackup == "" {
		return nil
	}
	tmpPath := filepath.Join(filepath.Dir(serviceDefPath), ".memoh.svc-restore."+rand.Text())
	if err := copySingleFile(serviceBackup, tmpPath, false); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, serviceDefPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	syncParentDir(serviceDefPath)
	return nil
}

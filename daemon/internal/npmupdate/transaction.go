package npmupdate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	// PhaseStaging and sibling constants name transaction phases persisted in transaction.json.
	PhaseStaging          = "staging"
	PhaseBackedUp         = "backed_up"
	PhaseHandingOff       = "handing_off"
	PhaseInstalling       = "installing"
	PhaseValidating       = "validating"
	PhaseRestarting       = "restarting"
	PhaseHealthy          = "healthy"
	PhaseRolledBack       = "rolled_back"
	PhaseRollbackRequired = "rollback_required"

	TransactionFile   = "transaction.json"
	HealthReceiptFile = "health-receipt.json"
	ReadyFile         = "ready"
	transactionTTL    = 24 * time.Hour
	txSchema          = 1
)

var txIDPattern = regexp.MustCompile(`^[a-z0-9]{16,64}$`)

// BackupEntry describes one backed-up file, directory, or bin shim owned by @felinics/memoh.
type BackupEntry struct {
	Source     string `json:"source"`
	Backup     string `json:"backup"`
	IsDir      bool   `json:"is_dir,omitzero"`
	IsSymlink  bool   `json:"is_symlink,omitzero"`
	LinkTarget string `json:"link_target,omitzero"`
}

// HealthReceipt is written by the newly started daemon after acquiring its state lock.
type HealthReceipt struct {
	TransactionID string `json:"transaction_id"`
	Version       string `json:"version"`
	ClientRelease string `json:"client_release"`
	LockAcquired  bool   `json:"lock_acquired"`
	RecordedAt    string `json:"recorded_at"`
}

// Transaction captures durable recovery metadata for one npm upgrade attempt.
type Transaction struct {
	Schema          int           `json:"schema"`
	ID              string        `json:"id"`
	Phase           string        `json:"phase"`
	FromVersion     string        `json:"from_version"`
	TargetVersion   string        `json:"target_version"`
	TargetRelease   string        `json:"target_release"`
	RequiredRelease string        `json:"required_release"`
	OldPID          int           `json:"old_pid"`
	Installation    Installation  `json:"installation"`
	OldNativeDigest string        `json:"old_native_digest"`
	ServiceDefPath  string        `json:"service_def_path,omitzero"`
	BackupFiles     []BackupEntry `json:"backup_files,omitzero"`
	CreatedAt       string        `json:"created_at"`
}

// ValidTransactionID checks that id is an opaque lowercase alphanumeric token.
func ValidTransactionID(id string) bool {
	return txIDPattern.MatchString(id)
}

// NewTransactionID generates a fresh opaque transaction identifier.
func NewTransactionID() string {
	return strings.ToLower(rand.Text())
}

// TxDir returns the private directory path for transaction txID under serviceDir.
func TxDir(serviceDir, txID string) string {
	return filepath.Join(serviceDir, UpdateDir, txID)
}

// CreateTransaction initializes a private transaction directory and writes transaction.json.
func CreateTransaction(serviceRoot *os.Root, inst Installation, fromVersion string, plan Plan, oldPID int, serviceDefPath string) (Transaction, string, error) {
	txID := NewTransactionID()
	updateRoot, err := ensureSubdir(serviceRoot, UpdateDir)
	if err != nil {
		return Transaction{}, "", err
	}
	defer func() { _ = updateRoot.Close() }()
	if !verifySameVolume(serviceRoot.Name(), inst.Prefix) {
		return Transaction{}, "", errors.New("staging and npm prefix must share the same volume")
	}
	digest, err := fileSHA256(inst.Native)
	if err != nil {
		return Transaction{}, "", err
	}
	if err := updateRoot.Mkdir(txID, 0o700); err != nil {
		return Transaction{}, "", err
	}
	tx := Transaction{
		Schema:          txSchema,
		ID:              txID,
		Phase:           PhaseStaging,
		FromVersion:     fromVersion,
		TargetVersion:   plan.TargetVersion,
		TargetRelease:   strconv.FormatUint(plan.TargetRelease, 10),
		RequiredRelease: strconv.FormatUint(plan.RequiredRelease, 10),
		OldPID:          oldPID,
		Installation:    inst,
		OldNativeDigest: digest,
		ServiceDefPath:  serviceDefPath,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	}
	txDir := TxDir(serviceRoot.Name(), txID)
	if err := SaveTransaction(txDir, tx); err != nil {
		return Transaction{}, "", err
	}
	return tx, txDir, nil
}

// LoadTransaction reads and validates transaction.json from txDir.
func LoadTransaction(txDir string) (Transaction, error) {
	root, err := os.OpenRoot(txDir)
	if err != nil {
		return Transaction{}, err
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(TransactionFile)
	if err != nil {
		return Transaction{}, err
	}
	var tx Transaction
	if err := json.Unmarshal(raw, &tx, json.RejectUnknownMembers(true)); err != nil {
		return Transaction{}, err
	}
	if tx.Schema != txSchema || !ValidTransactionID(tx.ID) || filepath.Base(txDir) != tx.ID {
		return Transaction{}, errors.New("invalid transaction record")
	}
	return tx, nil
}

// SaveTransaction atomically writes transaction.json inside txDir.
func SaveTransaction(txDir string, tx Transaction) error {
	root, err := os.OpenRoot(txDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	data, err := json.Marshal(tx)
	if err != nil {
		return err
	}
	return store.WriteAtomicPrivate(root, TransactionFile, data)
}

// IsExpired reports whether tx exceeded its allowed execution window.
func (tx Transaction) IsExpired(now time.Time) bool {
	created, err := time.Parse(time.RFC3339, tx.CreatedAt)
	if err != nil {
		return true
	}
	return now.Sub(created) > transactionTTL
}

// Stage pre-installs the exact target version into a private staging prefix and verifies it.
func Stage(ctx context.Context, txDir string, tx *Transaction, run Runner, verify Verifier) (string, error) {
	stagingPrefix := filepath.Join(txDir, "staging")
	if err := os.MkdirAll(stagingPrefix, 0o700); err != nil {
		return "", errors.New(ErrCodeStageFailed)
	}
	args, err := InstallArgs(stagingPrefix, tx.TargetVersion)
	if err != nil {
		return "", errors.New(ErrCodeStageFailed)
	}
	installCtx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()
	if _, runErr := run(installCtx, tx.Installation, txDir, args...); runErr != nil {
		return "", errors.New(ErrCodeStageFailed)
	}
	reqRelease, _ := strconv.ParseUint(tx.RequiredRelease, 10, 64)
	globalRoot := PrefixGlobalRoot(stagingPrefix)
	nativePath, gotRelease, err := verify(installCtx, stagingPrefix, globalRoot, tx.Installation.Platform, tx.TargetVersion, reqRelease)
	if err != nil {
		return "", errors.New(ErrCodeStageFailed)
	}
	wantRelease, _ := clientversion.Encode(tx.TargetVersion)
	if gotRelease != wantRelease {
		return "", errors.New(ErrCodeStageFailed)
	}
	return nativePath, nil
}

// Backup copies only artifacts strictly owned by @felinics/memoh into txDir/backup.
func Backup(txDir string, tx *Transaction) error {
	backupRoot := filepath.Join(txDir, "backup")
	if err := os.MkdirAll(backupRoot, 0o700); err != nil {
		return err
	}
	_, platPkg, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return ErrInstallationInvalid
	}
	targets := collectOwnedTargets(tx.Installation, platPkg, binName, tx.ServiceDefPath)
	entries := make([]BackupEntry, 0, len(targets))
	for i, src := range targets {
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		dst := filepath.Join(backupRoot, strconv.Itoa(i))
		entry, err := backupOne(src, dst, info)
		if err != nil {
			return err
		}
		entries = append(entries, entry)
	}
	tx.BackupFiles = entries
	tx.Phase = PhaseBackedUp
	return SaveTransaction(txDir, *tx)
}

// Restore recovers every backed-up package directory, shim, and service definition.
func Restore(tx *Transaction) error {
	for _, entry := range tx.BackupFiles {
		if err := restoreOne(entry); err != nil {
			return err
		}
	}
	return nil
}

// CopyUpdaterBinary copies the current trusted native executable into txDir and checks its SHA-256.
func CopyUpdaterBinary(txDir, srcBinary string) (string, string, error) {
	_, _, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return "", "", ErrInstallationInvalid
	}
	if !trustedpath.TrustedFile(srcBinary, true) {
		return "", "", ErrInstallationInvalid
	}
	srcDigest, err := fileSHA256(srcBinary)
	if err != nil {
		return "", "", err
	}
	dst := filepath.Join(txDir, binName)
	if copyErr := copySingleFile(srcBinary, dst, true); copyErr != nil {
		return "", "", copyErr
	}
	dstDigest, err := fileSHA256(dst)
	if err != nil || dstDigest != srcDigest || !trustedpath.TrustedFile(dst, true) {
		_ = os.Remove(dst)
		return "", "", ErrInstallationInvalid
	}
	return dst, dstDigest, nil
}

// WriteHealthReceipt records that the restarted daemon acquired its state lock at version.
func WriteHealthReceipt(serviceDir, txID, version string) error {
	if !ValidTransactionID(txID) {
		return errors.New("invalid transaction id")
	}
	rel, err := clientversion.Encode(version)
	if err != nil {
		return err
	}
	txDir := TxDir(serviceDir, txID)
	root, err := os.OpenRoot(txDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	receipt := HealthReceipt{
		TransactionID: txID,
		Version:       version,
		ClientRelease: strconv.FormatUint(rel, 10),
		LockAcquired:  true,
		RecordedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return store.WriteAtomicPrivate(root, HealthReceiptFile, data)
}

// VerifyHealthReceipt checks that the expected transaction wrote a matching healthy receipt.
func VerifyHealthReceipt(txDir, txID, expectedVersion string) bool {
	root, err := os.OpenRoot(txDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile(HealthReceiptFile)
	if err != nil {
		return false
	}
	var receipt HealthReceipt
	if unmarshalErr := json.Unmarshal(raw, &receipt, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return false
	}
	wantRel, err := clientversion.Encode(expectedVersion)
	if err != nil {
		return false
	}
	return receipt.TransactionID == txID &&
		receipt.Version == expectedVersion &&
		receipt.ClientRelease == strconv.FormatUint(wantRel, 10) &&
		receipt.LockAcquired
}

// FindPendingRestartTransaction returns the active restarting transaction ID matching runningVersion, if any.
func FindPendingRestartTransaction(serviceDir, runningVersion string) string {
	updatePath := filepath.Join(serviceDir, UpdateDir)
	entries, err := os.ReadDir(updatePath)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if !entry.IsDir() || !ValidTransactionID(entry.Name()) {
			continue
		}
		txDir := filepath.Join(updatePath, entry.Name())
		tx, err := LoadTransaction(txDir)
		if err != nil {
			continue
		}
		if tx.Phase == PhaseRestarting && tx.TargetVersion == runningVersion {
			return tx.ID
		}
	}
	return ""
}

// CleanupCompleted best-effort deletes finished or rolled-back transaction directories.
func CleanupCompleted(serviceDir string) {
	updatePath := filepath.Join(serviceDir, UpdateDir)
	entries, err := os.ReadDir(updatePath)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !ValidTransactionID(entry.Name()) {
			continue
		}
		txDir := filepath.Join(updatePath, entry.Name())
		tx, err := LoadTransaction(txDir)
		if err != nil {
			continue
		}
		if tx.Phase == PhaseHealthy || tx.Phase == PhaseRolledBack {
			_ = os.RemoveAll(txDir)
		}
	}
}

func ensureSubdir(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return parent.OpenRoot(name)
}

func collectOwnedTargets(inst Installation, platPkg, binName, serviceDefPath string) []string {
	targets := []string{inst.PackageRoot}
	for _, cand := range []string{
		filepath.Join(inst.GlobalRoot, filepath.FromSlash(platPkg)),
	} {
		if _, err := os.Lstat(cand); err == nil {
			targets = append(targets, cand)
		}
	}
	shimName := nativeBinaryName
	if runtime.GOOS == osWindows {
		shimName = "memoh.cmd"
		targets = append(targets, filepath.Join(inst.Prefix, nativeBinaryName), filepath.Join(inst.Prefix, "memoh.ps1"))
	}
	shimPath := filepath.Join(inst.Prefix, "bin", shimName)
	if runtime.GOOS == osWindows {
		shimPath = filepath.Join(inst.Prefix, shimName)
	}
	targets = append(targets, shimPath)
	if serviceDefPath != "" {
		targets = append(targets, serviceDefPath)
	}
	_ = binName
	return targets
}

func backupOne(src, dst string, info os.FileInfo) (BackupEntry, error) {
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return BackupEntry{}, err
		}
		return BackupEntry{Source: src, Backup: dst, IsSymlink: true, LinkTarget: target}, nil
	}
	if info.IsDir() {
		if err := copyDirRecursive(src, dst); err != nil {
			return BackupEntry{}, err
		}
		return BackupEntry{Source: src, Backup: dst, IsDir: true}, nil
	}
	if err := copySingleFile(src, dst, info.Mode()&0o111 != 0); err != nil {
		return BackupEntry{}, err
	}
	return BackupEntry{Source: src, Backup: dst}, nil
}

func restoreOne(entry BackupEntry) error {
	if err := os.RemoveAll(entry.Source); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if entry.IsSymlink {
		return os.Symlink(entry.LinkTarget, entry.Source)
	}
	if entry.IsDir {
		return copyDirRecursive(entry.Backup, entry.Source)
	}
	return copySingleFile(entry.Backup, entry.Source, strings.HasSuffix(entry.Source, ".exe") || filepath.Base(entry.Source) == nativeBinaryName)
}

func copyDirRecursive(src, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()
	return copyDirRoot(srcRoot, dstRoot)
}

func copyDirRoot(srcRoot, dstRoot *os.Root) error {
	entries, err := fs.ReadDir(srcRoot.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if copyErr := copyDirEntry(srcRoot, dstRoot, entry); copyErr != nil {
			return copyErr
		}
	}
	return nil
}

func copyDirEntry(srcRoot, dstRoot *os.Root, entry fs.DirEntry) error {
	name := entry.Name()
	if entry.IsDir() {
		if mkErr := dstRoot.Mkdir(name, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return mkErr
		}
		nextSrc, sErr := srcRoot.OpenRoot(name)
		if sErr != nil {
			return sErr
		}
		defer func() { _ = nextSrc.Close() }()
		nextDst, dErr := dstRoot.OpenRoot(name)
		if dErr != nil {
			return dErr
		}
		defer func() { _ = nextDst.Close() }()
		return copyDirRoot(nextSrc, nextDst)
	}
	if entry.Type()&os.ModeSymlink != 0 {
		link, lErr := srcRoot.Readlink(name)
		if lErr != nil {
			return lErr
		}
		return dstRoot.Symlink(link, name)
	}
	info, iErr := entry.Info()
	if iErr != nil {
		return iErr
	}
	return copyRootFile(srcRoot, dstRoot, name, info.Mode()&0o111 != 0)
}

func copyRootFile(srcRoot, dstRoot *os.Root, name string, exec bool) error {
	in, err := srcRoot.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	mode := os.FileMode(0o600)
	if exec {
		mode = 0o700
	}
	out, err := dstRoot.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil && exec {
		err = setExecMode(out)
	}
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

func copySingleFile(src, dst string, exec bool) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // G304: verified installation or backup source path.
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	mode := os.FileMode(0o600)
	if exec {
		mode = 0o700
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode) //nolint:gosec // G304: private transaction backup or verified restore destination.
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil && exec {
		err = setExecMode(out)
	}
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: verified native executable path.
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

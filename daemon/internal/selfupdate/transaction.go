package selfupdate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clientdist"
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

	// TransactionFile stores durable recovery state for one update attempt.
	TransactionFile = "transaction.json"
	// HealthReceiptFile records healthy startup confirmation after acquiring the daemon lock.
	HealthReceiptFile = "health-receipt.json"
	// ReadyFile signals that the detached updater owns the transaction.
	ReadyFile = "ready"

	stagedTempPrefix     = ".memoh."
	stagedTempNewSuffix  = ".new"
	stagedTempOldSuffix  = ".old"
	stagedTempPrevSuffix = ".prev"
	serviceBackupFile    = "service.bak"
	transactionTTL       = 24 * time.Hour
	txSchema             = 1
)

var (
	txIDPattern               = regexp.MustCompile(`^[a-z0-9]{16,64}$`)
	detachedInstanceIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	staleTempPattern          = regexp.MustCompile(`^\.memoh\.[a-z0-9]{16,64}\.(?:new|old|prev)$`)
)

// HealthReceipt is written by the newly started daemon after initializing its local store.
type HealthReceipt struct {
	TransactionID string `json:"transaction_id"`
	Version       string `json:"version"`
	ClientRelease string `json:"client_release"`
	LockAcquired  bool   `json:"lock_acquired"`
	RecordedAt    string `json:"recorded_at"`
}

// Transaction captures durable recovery metadata for one native self-update attempt.
type Transaction struct {
	Schema             int          `json:"schema"`
	ID                 string       `json:"id"`
	Phase              string       `json:"phase"`
	FromVersion        string       `json:"from_version"`
	TargetVersion      string       `json:"target_version"`
	TargetRelease      string       `json:"target_release"`
	RequiredRelease    string       `json:"required_release"`
	OldPID             int          `json:"old_pid"`
	DetachedInstanceID string       `json:"detached_instance_id,omitzero"`
	Installation       Installation `json:"installation"`
	OldNativeDigest    string       `json:"old_native_digest"`
	NewNativeDigest    string       `json:"new_native_digest,omitzero"`
	NewNativeSize      int64        `json:"new_native_size,omitzero"`
	StagedPath         string       `json:"staged_path,omitzero"`
	BackupPath         string       `json:"backup_path,omitzero"`
	ServiceDefPath     string       `json:"service_def_path,omitzero"`
	ServiceBackup      string       `json:"service_backup,omitzero"`
	CreatedAt          string       `json:"created_at"`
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

// StagedBinaryPath returns the same-directory temp path for the verified replacement binary.
func StagedBinaryPath(nativePath, txID string) string {
	return filepath.Join(filepath.Dir(nativePath), stagedTempPrefix+txID+stagedTempNewSuffix)
}

// BackupBinaryPath returns the same-directory backup path for the previous native binary.
func BackupBinaryPath(nativePath, txID string) string {
	return filepath.Join(filepath.Dir(nativePath), stagedTempPrefix+txID+stagedTempOldSuffix)
}

// CreateTransaction initializes a private transaction directory and persists transaction.json.
func CreateTransaction(serviceRoot *os.Root, inst Installation, fromVersion string, plan Plan, oldPID int, serviceDefPath string) (Transaction, string, error) {
	txID := NewTransactionID()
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
		ServiceDefPath:  serviceDefPath,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	}
	if _, _, err := validateTransactionTarget(&tx); err != nil {
		return Transaction{}, "", err
	}
	updateRoot, err := ensureSubdir(serviceRoot, UpdateDir)
	if err != nil {
		return Transaction{}, "", err
	}
	defer func() { _ = updateRoot.Close() }()
	if !verifySameVolume(filepath.Dir(inst.Native), filepath.Dir(StagedBinaryPath(inst.Native, txID))) {
		return Transaction{}, "", errors.New("staged binary must share a volume with the installed binary")
	}
	digest, err := fileSHA256(inst.Native)
	if err != nil {
		return Transaction{}, "", err
	}
	tx.OldNativeDigest = digest
	if mkErr := updateRoot.Mkdir(txID, 0o700); mkErr != nil {
		return Transaction{}, "", mkErr
	}
	txDir := TxDir(serviceRoot.Name(), txID)
	if saveErr := SaveTransaction(txDir, tx); saveErr != nil {
		return Transaction{}, "", saveErr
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
	if unmarshalErr := json.Unmarshal(raw, &tx, json.RejectUnknownMembers(true)); unmarshalErr != nil {
		return Transaction{}, unmarshalErr
	}
	if tx.Schema != txSchema || !ValidTransactionID(tx.ID) || filepath.Base(txDir) != tx.ID ||
		validateTransactionRecord(tx) != nil {
		return Transaction{}, errors.New("invalid transaction record")
	}
	return tx, nil
}

// SaveTransaction atomically writes transaction.json inside txDir.
func SaveTransaction(txDir string, tx Transaction) error {
	if err := validateTransactionRecord(tx); err != nil {
		return err
	}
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

// Stage downloads and verifies the target native binary into the installation directory
// before the running daemon exits.
func Stage(ctx context.Context, txDir string, tx *Transaction, rel clientdist.ResolvedRelease, download Downloader, verify Verifier) (string, error) {
	if download == nil || verify == nil || rel.Manifest.Version != tx.TargetVersion {
		return "", errors.New(ErrCodeStageFailed)
	}
	wantChannel, wantRel, err := validateTransactionTarget(tx)
	if err != nil {
		return "", errors.New(ErrCodeStageFailed)
	}
	if !matchesStageRelease(tx, rel, wantChannel, wantRel) {
		return "", errors.New(ErrCodeStageFailed)
	}
	stagedPath := StagedBinaryPath(tx.Installation.Native, tx.ID)
	_ = os.Remove(stagedPath)
	size, digest, dlErr := download(ctx, rel, tx.Installation.Platform, stagedPath)
	if dlErr != nil {
		_ = os.Remove(stagedPath)
		return "", errors.New(ErrCodeStageFailed)
	}
	if verifyErr := verifyStagedFile(ctx, stagedPath, digest, size, tx.TargetVersion, wantRel, verify); verifyErr != nil {
		_ = os.Remove(stagedPath)
		return "", errors.New(ErrCodeStageFailed)
	}
	tx.StagedPath = stagedPath
	tx.NewNativeDigest = digest
	tx.NewNativeSize = size
	if saveErr := SaveTransaction(txDir, *tx); saveErr != nil {
		_ = os.Remove(stagedPath)
		return "", errors.New(ErrCodeStageFailed)
	}
	return stagedPath, nil
}

func matchesStageRelease(tx *Transaction, rel clientdist.ResolvedRelease, wantChannel string, wantRel uint64) bool {
	if rel.Manifest.Schema != clientdist.SchemaVersion ||
		rel.Manifest.Product != clientdist.ProductName ||
		rel.Manifest.Channel != wantChannel ||
		rel.Manifest.ClientRelease != strconv.FormatUint(wantRel, 10) {
		return false
	}
	if rel.BaseURL != "" {
		wantBase, bErr := clientdist.NormalizeBaseURL(tx.Installation.BaseURL)
		gotBase, gErr := clientdist.NormalizeBaseURL(rel.BaseURL)
		if bErr != nil || gErr != nil || gotBase != wantBase {
			return false
		}
	}
	return true
}

// Backup copies the verified existing native executable to a sibling .old file
// and optionally snapshots the service definition file inside txDir.
func Backup(txDir string, tx *Transaction) error {
	if err := validateTransactionRecord(*tx); err != nil {
		return err
	}
	backupPath := BackupBinaryPath(tx.Installation.Native, tx.ID)
	if err := copySingleFile(tx.Installation.Native, backupPath, true); err != nil {
		return err
	}
	gotDigest, err := fileSHA256(backupPath)
	if err != nil || gotDigest != tx.OldNativeDigest {
		_ = os.Remove(backupPath)
		return ErrInstallationInvalid
	}
	tx.BackupPath = backupPath
	if tx.ServiceDefPath != "" {
		if _, statErr := os.Lstat(tx.ServiceDefPath); statErr == nil {
			svcBackup := filepath.Join(txDir, serviceBackupFile)
			if copyErr := copySingleFile(tx.ServiceDefPath, svcBackup, false); copyErr != nil {
				return copyErr
			}
			tx.ServiceBackup = svcBackup
		}
	}
	tx.Phase = PhaseBackedUp
	return SaveTransaction(txDir, *tx)
}

// VerifyStagedBeforeSwap re-verifies the staged sibling binary offline immediately prior to swap.
func VerifyStagedBeforeSwap(ctx context.Context, tx *Transaction, verify Verifier) error {
	if verify == nil || tx.StagedPath == "" || tx.StagedPath != StagedBinaryPath(tx.Installation.Native, tx.ID) {
		return errors.New(ErrCodeValidationFailed)
	}
	_, wantRel, err := validateTransactionTarget(tx)
	if err != nil || !clientdist.ValidateSHA256Hex(tx.NewNativeDigest) || tx.NewNativeSize <= 0 {
		return errors.New(ErrCodeValidationFailed)
	}
	return verifyStagedFile(ctx, tx.StagedPath, tx.NewNativeDigest, tx.NewNativeSize, tx.TargetVersion, wantRel, verify)
}

// CopyUpdaterBinary copies the current trusted native executable into txDir and checks its SHA-256.
func CopyUpdaterBinary(txDir, srcBinary string) (string, string, error) {
	_, binName, ok := PlatformID(runtime.GOOS, runtime.GOARCH)
	if !ok || !trustedpath.TrustedFile(srcBinary, true) {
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

// WriteHealthReceipt records that the restarted daemon initialized cleanly at version.
func WriteHealthReceipt(serviceDir, txID, version string) error {
	if !ValidTransactionID(txID) {
		return errors.New("invalid transaction id")
	}
	_, rel, err := clientdist.ValidateVersion(version)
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
	_, wantRel, err := clientdist.ValidateVersion(expectedVersion)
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
		tx, loadErr := LoadTransaction(filepath.Join(updatePath, entry.Name()))
		if loadErr == nil && tx.Phase == PhaseRestarting && tx.TargetVersion == runningVersion {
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
		tx, loadErr := LoadTransaction(txDir)
		if loadErr != nil {
			continue
		}
		if tx.Phase == PhaseHealthy || tx.Phase == PhaseRolledBack {
			_ = os.RemoveAll(txDir)
		}
	}
}

// HasActiveTransaction reports whether any update transaction directory under
// serviceDir is still in progress (or requires manual rollback), so startup
// cleanup does not delete backup binaries needed for rollback or recovery.
func HasActiveTransaction(serviceDir string) bool {
	updatePath := filepath.Join(serviceDir, UpdateDir)
	entries, err := os.ReadDir(updatePath)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	for _, entry := range entries {
		if !entry.IsDir() || !ValidTransactionID(entry.Name()) {
			continue
		}
		tx, loadErr := LoadTransaction(filepath.Join(updatePath, entry.Name()))
		if loadErr != nil {
			return true
		}
		if tx.Phase != PhaseHealthy && tx.Phase != PhaseRolledBack {
			return true
		}
	}
	return false
}

// CleanupStaleArtifacts best-effort deletes leftover .memoh.<txID>.{new,old,prev}
// files beside nativePath without touching any unrelated files.
func CleanupStaleArtifacts(nativePath string) {
	if nativePath == "" || !filepath.IsAbs(nativePath) {
		return
	}
	dir := filepath.Dir(nativePath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !staleTempPattern.MatchString(entry.Name()) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}

func validateTransactionTarget(tx *Transaction) (string, uint64, error) {
	if _, _, err := clientdist.ValidateVersion(tx.FromVersion); err != nil {
		return "", 0, err
	}
	channel, wantRel, err := clientdist.ValidateVersion(tx.TargetVersion)
	if err != nil {
		return "", 0, err
	}
	if tx.TargetRelease != strconv.FormatUint(wantRel, 10) {
		return "", 0, errors.New("target release does not match target version")
	}
	var reqRel uint64
	if tx.RequiredRelease != "" {
		reqRel, err = strconv.ParseUint(tx.RequiredRelease, 10, 64)
		if err != nil {
			return "", 0, err
		}
	}
	if reqRel > 0 && (wantRel == 0 || wantRel < reqRel) {
		return "", 0, errors.New("target release is below required minimum")
	}
	cmp, err := clientdist.CompareVersions(tx.TargetVersion, tx.FromVersion)
	if err != nil || cmp <= 0 {
		return "", 0, errors.New("target version must be greater than current version")
	}
	return channel, wantRel, nil
}

func validateTransactionRecord(tx Transaction) error {
	if tx.DetachedInstanceID == "" {
		return nil
	}
	if !detachedInstanceIDPattern.MatchString(tx.DetachedInstanceID) {
		return errors.New("invalid detached instance id")
	}
	if tx.ServiceDefPath != "" || tx.ServiceBackup != "" {
		return errors.New("detached transaction must not reference service definition files")
	}
	return nil
}

func verifyStagedFile(ctx context.Context, path, wantDigest string, wantSize int64, wantVersion string, wantRel uint64, verify Verifier) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != wantSize {
		return errors.New(ErrCodeValidationFailed)
	}
	gotDigest, err := fileSHA256(path)
	if err != nil || gotDigest != wantDigest {
		return errors.New(ErrCodeValidationFailed)
	}
	return verify(ctx, path, wantVersion, wantRel)
}

func ensureSubdir(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return parent.OpenRoot(name)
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
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode) //nolint:gosec // G304: private transaction backup or verified destination.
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
	f, err := os.Open(path) //nolint:gosec // G304: verified native executable or backup path.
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

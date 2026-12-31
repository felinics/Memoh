package selfupdate

import (
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
)

const (
	// StateIdle indicates no update is pending.
	StateIdle = "idle"
	// StateChecking indicates a release metadata check is running.
	StateChecking = "checking"
	// StateAvailable indicates a newer release is available.
	StateAvailable = "available"
	// StateWaitingForIdle indicates a periodic update is waiting for active work to finish.
	StateWaitingForIdle = "waiting_for_idle"
	// StateDraining indicates a mandatory update is draining active executions.
	StateDraining = "draining"
	// StateStaging indicates the target binary is being downloaded and verified.
	StateStaging = "staging"
	// StateHandingOff indicates control is moving to the one-shot updater task.
	StateHandingOff = "handing_off"
	// StateInstalling indicates the one-shot updater is replacing the native executable.
	StateInstalling = "installing"
	// StateValidating indicates the newly installed binary is being verified.
	StateValidating = "validating"
	// StateRestarting indicates the updated service is starting.
	StateRestarting = "restarting"
	// StateHealthy indicates the updated daemon confirmed a healthy startup receipt.
	StateHealthy = "healthy"
	// StateBackoff indicates updates are delayed after a failure or unpublished minimum.
	StateBackoff = "backoff"
	// StateManualUpdateRequired indicates auto-update is disabled while below the server minimum.
	StateManualUpdateRequired = "manual_update_required"
	// StateRollbackRequired indicates automatic rollback failed and manual repair is required.
	StateRollbackRequired = "rollback_required"
	// StateInstallationInvalid indicates persisted installation metadata is no longer valid.
	StateInstallationInvalid = "installation_invalid"

	// ErrCodeMinimumNotPublished and sibling constants are safe opaque error codes
	// reported in update-state.json and daemon status.
	ErrCodeMinimumNotPublished = "minimum_not_published"
	ErrCodeCheckFailed         = "check_failed"
	ErrCodeDownloadFailed      = "download_failed"
	ErrCodeBinaryBusy          = "binary_busy"
	ErrCodeStageFailed         = "stage_failed"
	ErrCodeHandoffFailed       = "handoff_failed"
	ErrCodeValidationFailed    = "validation_failed"
	ErrCodeRestartFailed       = "restart_failed"
	ErrCodeRollbackRequired    = "rollback_required"
	ErrCodeInstallationInvalid = "installation_invalid"

	stateSchema     = 1
	baseBackoff     = time.Minute
	maxBackoff      = 6 * time.Hour
	jitterFraction  = 0.2
	maxStateBytes   = 16 << 10
	defaultIdleJSON = StateIdle
)

// State holds persisted update status and retry history without sensitive details.
type State struct {
	Schema          int    `json:"schema"`
	State           string `json:"state"`
	CurrentVersion  string `json:"current_version,omitzero"`
	TargetVersion   string `json:"target_version,omitzero"`
	RejectedVersion string `json:"rejected_version,omitzero"`
	RequiredRelease string `json:"required_release,omitzero"`
	LastCheckAt     string `json:"last_check_at,omitzero"`
	LastAttemptAt   string `json:"last_attempt_at,omitzero"`
	NextAttemptAt   string `json:"next_attempt_at,omitzero"`
	FailureCount    int    `json:"failure_count"`
	ErrorCode       string `json:"error_code,omitzero"`
}

// BackoffDelay computes exponential backoff (1m, 2m, 4m, ... capped at 6h)
// adjusted by jitter in [-0.2, +0.2].
func BackoffDelay(failures int, jitter float64) time.Duration {
	if failures < 1 {
		failures = 1
	}
	delay := baseBackoff
	for range failures - 1 {
		delay *= 2
		if delay >= maxBackoff {
			delay = maxBackoff
			break
		}
	}
	if jitter < -jitterFraction {
		jitter = -jitterFraction
	}
	if jitter > jitterFraction {
		jitter = jitterFraction
	}
	return time.Duration(float64(delay) * (1.0 + jitter))
}

// LoadState reads update-state.json from root, returning an idle default when absent.
func LoadState(root *os.Root) (State, error) {
	info, err := root.Lstat(StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return State{Schema: stateSchema, State: defaultIdleJSON}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxStateBytes ||
		!statelock.PrivateToUser(filepath.Join(root.Name(), StateFile), info) {
		return State{}, errors.New("unsafe update state file")
	}
	raw, err := root.ReadFile(StateFile)
	if err != nil {
		return State{}, err
	}
	var st State
	if err := json.Unmarshal(raw, &st, json.RejectUnknownMembers(true)); err != nil || st.Schema != stateSchema || st.State == "" {
		return State{}, errors.New("invalid update state file")
	}
	return st, nil
}

// SaveState atomically persists update-state.json in the private service directory.
func SaveState(root *os.Root, st State) error {
	st.Schema = stateSchema
	if st.State == "" {
		st.State = defaultIdleJSON
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return store.WriteAtomicPrivate(root, StateFile, data)
}

// FormatStatusSummary formats non-sensitive update state lines for daemon status output.
func FormatStatusSummary(st State) string {
	state := st.State
	if state == "" {
		state = StateIdle
	}
	line := "Update state: " + state
	if st.TargetVersion != "" {
		line += fmt.Sprintf(" (target %s)", st.TargetVersion)
	}
	if st.ErrorCode != "" {
		line += fmt.Sprintf(" [%s]", st.ErrorCode)
	}
	if st.NextAttemptAt != "" && st.State == StateBackoff {
		line += ", next attempt " + st.NextAttemptAt
	}
	return line
}

func randomJitter() float64 {
	// Draw uniformly from [-2000, +2000] / 10000 => [-0.2, +0.2].
	n, err := rand.Int(rand.Reader, big.NewInt(4001))
	if err != nil {
		return 0
	}
	return float64(n.Int64()-2000) / 10000.0
}

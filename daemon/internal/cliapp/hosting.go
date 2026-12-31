package cliapp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	hostingModeSystemd    hostingMode = "systemd"
	hostingModeDetached   hostingMode = "detached"
	hostingModeForeground hostingMode = "foreground"
	hostingModeUnmanaged  hostingMode = "unmanaged"
	hostingModeUnknown    hostingMode = "unknown"

	updatePolicyAuto   updatePolicy = "auto"
	updatePolicyManual updatePolicy = "manual"

	userManagerAvailable   userManagerStatus = "available"
	userManagerUnavailable userManagerStatus = "unavailable"
	userManagerError       userManagerStatus = "error"
	userManagerUnknown     userManagerStatus = "unknown"

	unitAbsent  unitOwnership = "absent"
	unitOwned   unitOwnership = "owned"
	unitForeign unitOwnership = "foreign"
	unitUnknown unitOwnership = "unknown"

	runtimeDirName        = "runtime"
	hostingFileName       = "hosting.json"
	processFileName       = "process.json"
	runtimeRecordSchema   = 1
	maxRuntimeRecordBytes = 16 << 10

	hostingPhaseStarting = "starting"
	hostingPhaseReady    = "ready"
	hostingPhaseStopping = "stopping"
	hostingPhaseStopped  = "stopped"

	detachedRunCommand = "__detached-run"

	exitReasonStopped              = "stopped"
	exitReasonManualUpdateRequired = "manual_update_required"
	exitReasonRevoked              = "revoked"
	exitReasonError                = "error"
)

var detachedEnvAllowlist = []string{
	"HOME",
	"PATH",
	"XDG_CONFIG_HOME",
	"XDG_STATE_HOME",
	"XDG_RUNTIME_DIR",
	"LANG",
	"LC_ALL",
	"TZ",
}

type hostingMode string

type updatePolicy string

type userManagerStatus string

type unitOwnership string

type userManagerProbeResult struct {
	status        userManagerStatus
	reason        string
	unitOwnership unitOwnership
	activeState   string
	mainPID       string
}

type hostingRecord struct {
	Schema     int         `json:"schema"`
	Mode       hostingMode `json:"mode"`
	Workspace  string      `json:"workspace"`
	Connector  string      `json:"connector"`
	Workdir    string      `json:"workdir"`
	Launcher   string      `json:"launcher"`
	Phase      string      `json:"phase"`
	InstanceID string      `json:"instance_id,omitzero"`
}

type processRecord struct {
	Schema     int         `json:"schema"`
	InstanceID string      `json:"instance_id"`
	Mode       hostingMode `json:"mode"`
	UID        int         `json:"uid"`
	PID        int         `json:"pid"`
	BootID     string      `json:"boot_id"`
	StartTicks int64       `json:"start_ticks"`
	ExeDev     uint64      `json:"exe_dev"`
	ExeIno     uint64      `json:"exe_ino"`
	StateDir   string      `json:"state_dir"`
	LockDev    uint64      `json:"lock_dev"`
	LockIno    uint64      `json:"lock_ino"`
	ExitReason string      `json:"exit_reason,omitzero"`
}

type daemonStatusJSON struct {
	Service      string           `json:"service"`
	Mode         string           `json:"mode"`
	AutoStart    bool             `json:"auto_start"`
	UpdatePolicy string           `json:"update_policy"`
	Update       selfupdate.State `json:"update"`
}

type runPolicy struct {
	mode   hostingMode
	update updatePolicy
}

type hostingOps struct {
	nonSystemd       bool
	currentUID       func() int
	bootID           func() (string, error)
	probe            func(context.Context, string) userManagerProbeResult
	inspectProc      func(int) (liveProcessInfo, error)
	probeLock        func(string) (lockProbeState, uint64, uint64, error)
	dialControl      func(context.Context, string) (net.Conn, error)
	peerCred         func(net.Conn) (peerCredentials, error)
	startDetached    func(context.Context, *installation, registration, string, string) error
	runForeground    func(context.Context, *installation, registration, config, string, io.Writer, func(string) (string, bool)) error
	stopWaitTimeout  time.Duration
	stopPollInterval time.Duration
}

type resolvedHosting struct {
	mode     hostingMode
	host     hostingRecord
	hasHost  bool
	proc     processRecord
	hasProc  bool
	probe    userManagerProbeResult
	conflict error
	stateDir string
	foreign  bool
}

func newInstanceID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func validInstanceID(id string) bool {
	if len(id) < 16 || len(id) > 64 {
		return false
	}
	for i := range len(id) {
		c := id[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'z'
		if !isDigit && !isLower {
			return false
		}
	}
	return true
}

func containsSecretMaterial(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "mc_enr_") ||
		strings.Contains(lower, "mc_wk_") ||
		strings.Contains(lower, "wt_") ||
		strings.Contains(lower, "authorization:") ||
		strings.Contains(lower, "bearer ")
}

func safeRuntimeText(s string, maxLen int) bool {
	if len(s) > maxLen || containsSecretMaterial(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r > 0x7e }) < 0
}

func detachedChildEnv(lookup func(string) (string, bool)) []string {
	if lookup == nil {
		return nil
	}
	env := make([]string, 0, len(detachedEnvAllowlist))
	for _, key := range detachedEnvAllowlist {
		val, ok := lookup(key)
		if !ok || val == "" || strings.ContainsRune(val, 0) || containsSecretMaterial(val) {
			continue
		}
		env = append(env, key+"="+val)
	}
	return env
}

func openRuntimeRoot(serviceRoot *os.Root, create bool) (*os.Root, bool, error) {
	if serviceRoot == nil {
		return nil, false, clikit.Configf("service directory is unavailable")
	}
	rtPath := filepath.Join(serviceRoot.Name(), runtimeDirName)
	info, err := serviceRoot.Lstat(runtimeDirName)
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, false, nil
		}
		if mkErr := serviceRoot.Mkdir(runtimeDirName, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, false, clikit.Configf("cannot create runtime state directory")
		}
		info, err = serviceRoot.Lstat(runtimeDirName)
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !verifyExclusivePrivateDir(rtPath) {
		return nil, false, clikit.Configf("unsafe runtime state directory")
	}
	rtRoot, err := serviceRoot.OpenRoot(runtimeDirName)
	if err != nil {
		return nil, false, clikit.Configf("cannot open runtime state directory")
	}
	opened, statErr := rtRoot.Stat(".")
	if statErr != nil || !os.SameFile(info, opened) {
		_ = rtRoot.Close()
		return nil, false, clikit.Configf("runtime state directory changed during open")
	}
	return rtRoot, true, nil
}

func validHostingRecord(rec hostingRecord) bool {
	if rec.Schema != runtimeRecordSchema || !validHostingMode(rec.Mode) || !validHostingPhase(rec.Phase) {
		return false
	}
	if prefix, _, err := typeid.ParseAny(rec.Workspace); err != nil || prefix != "wks" {
		return false
	}
	if origin, err := pairingOrigin(rec.Connector); err != nil || origin != rec.Connector {
		return false
	}
	if !validRuntimePath(rec.Workdir) || !validRuntimePath(rec.Launcher) {
		return false
	}
	if rec.Mode != hostingModeSystemd {
		return validInstanceID(rec.InstanceID)
	}
	return rec.InstanceID == "" || validInstanceID(rec.InstanceID)
}

func validHostingMode(mode hostingMode) bool {
	switch mode {
	case hostingModeSystemd, hostingModeDetached, hostingModeForeground:
		return true
	default:
		return false
	}
}

func validHostingPhase(phase string) bool {
	switch phase {
	case hostingPhaseStarting, hostingPhaseReady, hostingPhaseStopping, hostingPhaseStopped:
		return true
	default:
		return false
	}
}

func validProcessRecord(rec processRecord) bool {
	if rec.Schema != runtimeRecordSchema || !validInstanceID(rec.InstanceID) {
		return false
	}
	if rec.Mode != hostingModeDetached && rec.Mode != hostingModeForeground {
		return false
	}
	if rec.UID <= 0 || rec.PID <= 0 || rec.StartTicks <= 0 {
		return false
	}
	if rec.BootID == "" || !safeRuntimeText(rec.BootID, 128) || strings.ContainsAny(rec.BootID, " \t") {
		return false
	}
	if !validRuntimePath(rec.StateDir) {
		return false
	}
	if rec.ExitReason != "" && !safeRuntimeText(rec.ExitReason, 64) {
		return false
	}
	return true
}

func validRuntimePath(p string) bool {
	if p == "" || len(p) > 4096 || !filepath.IsAbs(p) || filepath.Clean(p) != p || containsSecretMaterial(p) {
		return false
	}
	return strings.IndexFunc(p, unicode.IsControl) < 0
}

func readHostingRecord(serviceRoot *os.Root) (hostingRecord, bool, error) {
	rtRoot, exists, err := openRuntimeRoot(serviceRoot, false)
	if err != nil || !exists {
		return hostingRecord{}, false, err
	}
	defer func() { _ = rtRoot.Close() }()
	return readHostingFromRuntimeRoot(rtRoot)
}

func readHostingFromRuntimeRoot(rtRoot *os.Root) (hostingRecord, bool, error) {
	raw, exists, err := readPrivateRuntimeJSON(rtRoot, hostingFileName)
	if err != nil || !exists {
		return hostingRecord{}, exists, err
	}
	var rec hostingRecord
	if err = json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); err != nil || !validHostingRecord(rec) {
		return hostingRecord{}, false, clikit.Configf("invalid runtime hosting record")
	}
	return rec, true, nil
}

func writeHostingRecord(serviceRoot *os.Root, rec hostingRecord) error {
	rec.Schema = runtimeRecordSchema
	if !validHostingRecord(rec) {
		return clikit.Configf("invalid runtime hosting record")
	}
	rtRoot, _, err := openRuntimeRoot(serviceRoot, true)
	if err != nil {
		return err
	}
	defer func() { _ = rtRoot.Close() }()
	data, err := json.Marshal(rec)
	if err != nil || store.WriteAtomicPrivate(rtRoot, hostingFileName, data) != nil {
		return clikit.Configf("cannot write runtime hosting record")
	}
	got, ok, err := readHostingFromRuntimeRoot(rtRoot)
	if err != nil || !ok || got != rec {
		return clikit.Configf("cannot verify runtime hosting record")
	}
	return nil
}

func removeHostingRecord(serviceRoot *os.Root) error {
	rtRoot, exists, err := openRuntimeRoot(serviceRoot, false)
	if err != nil || !exists {
		return err
	}
	defer func() { _ = rtRoot.Close() }()
	if rmErr := rtRoot.Remove(hostingFileName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return clikit.Configf("cannot remove runtime hosting record")
	}
	return nil
}

func readProcessRecord(serviceRoot *os.Root) (processRecord, bool, error) {
	rtRoot, exists, err := openRuntimeRoot(serviceRoot, false)
	if err != nil || !exists {
		return processRecord{}, false, err
	}
	defer func() { _ = rtRoot.Close() }()
	return readProcessFromRuntimeRoot(rtRoot)
}

func readProcessFromRuntimeRoot(rtRoot *os.Root) (processRecord, bool, error) {
	raw, exists, err := readPrivateRuntimeJSON(rtRoot, processFileName)
	if err != nil || !exists {
		return processRecord{}, exists, err
	}
	var rec processRecord
	if err = json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); err != nil || !validProcessRecord(rec) {
		return processRecord{}, false, clikit.Configf("invalid runtime process record")
	}
	return rec, true, nil
}

func writeProcessRecord(serviceRoot *os.Root, rec processRecord) error {
	rec.Schema = runtimeRecordSchema
	if !validProcessRecord(rec) {
		return clikit.Configf("invalid runtime process record")
	}
	rtRoot, _, err := openRuntimeRoot(serviceRoot, true)
	if err != nil {
		return err
	}
	defer func() { _ = rtRoot.Close() }()
	data, err := json.Marshal(rec)
	if err != nil || store.WriteAtomicPrivate(rtRoot, processFileName, data) != nil {
		return clikit.Configf("cannot write runtime process record")
	}
	got, ok, err := readProcessFromRuntimeRoot(rtRoot)
	if err != nil || !ok || got != rec {
		return clikit.Configf("cannot verify runtime process record")
	}
	return nil
}

func removeProcessRecord(serviceRoot *os.Root) error {
	rtRoot, exists, err := openRuntimeRoot(serviceRoot, false)
	if err != nil || !exists {
		return err
	}
	defer func() { _ = rtRoot.Close() }()
	if rmErr := rtRoot.Remove(processFileName); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return clikit.Configf("cannot remove runtime process record")
	}
	return nil
}

func removeProcessRecordIfMatch(serviceRoot *os.Root, instanceID string) error {
	rec, exists, err := readProcessRecord(serviceRoot)
	if err != nil || !exists || rec.InstanceID != instanceID {
		return err
	}
	return removeProcessRecord(serviceRoot)
}

func readPrivateRuntimeJSON(rtRoot *os.Root, name string) ([]byte, bool, error) {
	info, err := rtRoot.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	fullPath := filepath.Join(rtRoot.Name(), name)
	if err != nil || info.Size() == 0 || info.Size() > maxRuntimeRecordBytes || !privateRuntimeFile(fullPath, info) {
		return nil, false, clikit.Configf("unsafe runtime record %s", name)
	}
	raw, err := rtRoot.ReadFile(name)
	if err != nil {
		return nil, false, clikit.Configf("cannot read runtime record %s", name)
	}
	return raw, true, nil
}

func openVerifiedServiceRootReadOnly(serviceDir string) (*os.Root, error) {
	exists, err := isExclusiveRegistrationDir(serviceDir)
	if err != nil || !exists {
		return nil, clikit.Configf("service directory is unavailable or unsafe")
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		return nil, clikit.Configf("cannot open service directory")
	}
	opened, statErr := root.Stat(".")
	current, lstatErr := os.Lstat(serviceDir)
	if statErr != nil || lstatErr != nil || !os.SameFile(opened, current) || !verifyExclusivePrivateDir(serviceDir) {
		_ = root.Close()
		return nil, clikit.Configf("unsafe service directory")
	}
	return root, nil
}

func checkNoActiveUpdate(serviceRoot *os.Root) error {
	if serviceRoot == nil {
		return clikit.Configf("service directory is unavailable")
	}
	st, err := selfupdate.LoadState(serviceRoot)
	if err != nil {
		return clikit.Configf("cannot verify client update state; resolve pending update issues before continuing")
	}
	if isBlockingUpdateState(st.State) {
		return clikit.Configf("client update state is %s; resolve the pending update before continuing", st.State)
	}
	return checkNoActiveUpdateTransactions(serviceRoot)
}

func isBlockingUpdateState(state string) bool {
	switch state {
	case selfupdate.StateRollbackRequired,
		selfupdate.StateDraining,
		selfupdate.StateStaging,
		selfupdate.StateHandingOff,
		selfupdate.StateInstalling,
		selfupdate.StateValidating,
		selfupdate.StateRestarting:
		return true
	default:
		return false
	}
}

func checkNoActiveUpdateTransactions(serviceRoot *os.Root) error {
	info, err := serviceRoot.Lstat(selfupdate.UpdateDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return clikit.Configf("cannot verify client update transactions")
	}
	updRoot, err := serviceRoot.OpenRoot(selfupdate.UpdateDir)
	if err != nil {
		return clikit.Configf("cannot inspect client update transactions")
	}
	defer func() { _ = updRoot.Close() }()
	dir, err := updRoot.Open(".")
	if err != nil {
		return clikit.Configf("cannot list client update transactions")
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return clikit.Configf("cannot read client update transactions")
	}
	for _, entry := range entries {
		if !entry.IsDir() || !selfupdate.ValidTransactionID(entry.Name()) {
			continue
		}
		tx, loadErr := selfupdate.LoadTransaction(filepath.Join(serviceRoot.Name(), selfupdate.UpdateDir, entry.Name()))
		if loadErr != nil {
			return clikit.Configf("unverified client update transaction %s is present", entry.Name())
		}
		if tx.Phase != selfupdate.PhaseHealthy && tx.Phase != selfupdate.PhaseRolledBack {
			return clikit.Configf("active client update transaction %s (%s) is present", tx.ID, tx.Phase)
		}
	}
	return nil
}

func recordManualUpdateRequiredIfOwned(serviceDir, instanceID string, mode hostingMode, minimum uint64, lockStillHeld func() bool) {
	if lockStillHeld != nil && !lockStillHeld() {
		return
	}
	serviceRoot, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return
	}
	defer func() { _ = serviceRoot.Close() }()
	if instanceID != "" {
		host, exists, hostErr := readHostingRecord(serviceRoot)
		if hostErr != nil || !exists || host.InstanceID != instanceID || host.Mode != mode {
			return
		}
	}
	if checkNoActiveUpdate(serviceRoot) != nil {
		return
	}
	st, err := selfupdate.LoadState(serviceRoot)
	if err != nil {
		return
	}
	sched := selfupdate.NewScheduler(st, nil, nil)
	next := sched.RecordManualRequired(clientversion.SemVer(), minimum)
	_ = selfupdate.SaveState(serviceRoot, next)
}

func checkLinuxUpdaterEligibility(
	ctx context.Context,
	serviceDir string,
	tx selfupdate.Transaction,
	probe func(context.Context, string) userManagerProbeResult,
	checkActive func(context.Context, string, int) error,
) error {
	serviceRoot, err := openVerifiedServiceRootReadOnly(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = serviceRoot.Close() }()
	host, hasHost, hostErr := readHostingRecord(serviceRoot)
	if hostErr != nil {
		return clikit.Configf("cannot verify hosting mode for self-update")
	}
	if hasHost && host.Mode != hostingModeSystemd {
		return clikit.Configf("automatic self-update is disabled for %s hosting mode", host.Mode)
	}
	if _, hasProc, procErr := readProcessRecord(serviceRoot); procErr != nil || hasProc {
		return clikit.Configf("automatic self-update refused while non-systemd runtime state is present")
	}
	if probe == nil {
		return clikit.Configf("systemd user manager probe is unavailable")
	}
	res := probe(ctx, tx.Installation.Native)
	if res.status != userManagerAvailable || res.unitOwnership != unitOwned {
		return clikit.Configf("automatic self-update requires a verified systemd user service")
	}
	if checkActive != nil && tx.OldPID > 0 && res.activeState == "active" {
		if activeErr := checkActive(ctx, tx.Installation.Native, tx.OldPID); activeErr != nil {
			return clikit.Configf("systemd service ownership check failed for self-update")
		}
	}
	return nil
}

func effectiveSystemUpdatePolicy(root *os.Root, lookupEnv func(string) (string, bool)) updatePolicy {
	if lookupEnv != nil {
		if val, ok := lookupEnv(selfupdate.NoAutoUpdateEnv); ok && val == "1" {
			return updatePolicyManual
		}
	}
	if root != nil {
		inst, ok, err := selfupdate.Load(root)
		if err == nil && ok && !inst.AutoUpdate {
			return updatePolicyManual
		}
	}
	return updatePolicyAuto
}

func canonicalWorkspaceStateDir(serviceDir, workspaceID string) (string, error) {
	if _, err := service.CanonicalStateDir(workspaceID); err != nil {
		return "", clikit.Configf("invalid workspace ID")
	}
	if !filepath.IsAbs(serviceDir) {
		return "", clikit.Configf("invalid service directory")
	}
	return filepath.Join(filepath.Clean(serviceDir), workspaceID), nil
}

func (ops hostingOps) uid() int {
	if ops.currentUID != nil {
		return ops.currentUID()
	}
	return os.Geteuid()
}

func (ops hostingOps) stopTimeout() time.Duration {
	if ops.stopWaitTimeout > 0 {
		return ops.stopWaitTimeout
	}
	return stopWaitTimeout
}

func (ops hostingOps) stopInterval() time.Duration {
	if ops.stopPollInterval > 0 {
		return ops.stopPollInterval
	}
	return stopPollInterval
}

func (ops hostingOps) checkLock(stateDir string) (lockProbeState, uint64, uint64, error) {
	if ops.probeLock != nil {
		return ops.probeLock(stateDir)
	}
	return probeWorkspaceLock(stateDir)
}

func (ops hostingOps) verifyProcessIdentity(
	ctx context.Context,
	host hostingRecord,
	procRec processRecord,
	stateDir string,
) (instanceCheckState, error) {
	if procRec.InstanceID != host.InstanceID || procRec.Mode != host.Mode ||
		procRec.UID != ops.uid() || procRec.StateDir != stateDir {
		return instanceStateUnknown, errIdentityMismatch
	}
	lockState, lockDev, lockIno, lockErr := ops.checkLock(stateDir)
	if lockErr != nil || lockState == lockProbeError {
		return instanceStateUnknown, clikit.Configf("cannot inspect workspace lock state")
	}
	if ops.bootID == nil || ops.inspectProc == nil {
		return instanceStateUnknown, clikit.Configf("process identity inspection is unavailable")
	}
	curBoot, err := ops.bootID()
	if err != nil || curBoot == "" {
		return instanceStateUnknown, clikit.Configf("cannot read current boot identity")
	}
	if curBoot != procRec.BootID {
		return staleOrUnknown(lockState)
	}
	return ops.verifyLiveProcess(ctx, host, procRec, lockState, lockDev, lockIno)
}

func (ops hostingOps) verifyLiveProcess(
	ctx context.Context,
	host hostingRecord,
	procRec processRecord,
	lockState lockProbeState,
	lockDev, lockIno uint64,
) (instanceCheckState, error) {
	live, err := ops.inspectProc(procRec.PID)
	if err != nil {
		return instanceStateUnknown, clikit.Configf("cannot inspect recorded daemon process")
	}
	if !live.alive {
		return staleOrUnknown(lockState)
	}
	if !liveMatchesRecord(live, procRec) {
		if lockState == lockProbeFree && (host.Phase == hostingPhaseStopped || procRec.ExitReason != "") {
			return instanceStateStopped, nil
		}
		return instanceStateUnknown, errIdentityMismatch
	}
	return ops.verifyLockedProcess(ctx, host, procRec, lockState, lockDev, lockIno)
}

func liveMatchesRecord(live liveProcessInfo, procRec processRecord) bool {
	return live.pid == procRec.PID &&
		live.uid == procRec.UID &&
		live.startTicks == procRec.StartTicks &&
		live.exeDev == procRec.ExeDev &&
		live.exeIno == procRec.ExeIno
}

func (ops hostingOps) verifyLockedProcess(
	ctx context.Context,
	host hostingRecord,
	procRec processRecord,
	lockState lockProbeState,
	lockDev, lockIno uint64,
) (instanceCheckState, error) {
	if lockState != lockProbeHeld {
		return unlockedLiveState(host.Phase)
	}
	if procRec.LockDev != 0 && (lockDev != procRec.LockDev || lockIno != procRec.LockIno) {
		return instanceStateUnknown, errIdentityMismatch
	}
	return ops.verifyControlInspect(ctx, host, procRec)
}

func unlockedLiveState(phase string) (instanceCheckState, error) {
	switch phase {
	case hostingPhaseStarting:
		return instanceStateStarting, nil
	case hostingPhaseStopping:
		return instanceStateStopping, nil
	default:
		return instanceStateUnknown, clikit.Configf("recorded daemon process does not hold the workspace lock")
	}
}

func staleOrUnknown(lockState lockProbeState) (instanceCheckState, error) {
	if lockState == lockProbeFree {
		return instanceStateStopped, nil
	}
	return instanceStateUnknown, clikit.Configf("workspace lock is held without a matching verified daemon instance")
}

func (ops hostingOps) verifyControlInspect(ctx context.Context, host hostingRecord, procRec processRecord) (instanceCheckState, error) {
	if ops.dialControl == nil || ops.peerCred == nil {
		return instanceStateUnknown, errControlUnreachable
	}
	conn, err := ops.dialControl(ctx, procRec.InstanceID)
	if err != nil {
		return instanceStateUnknown, errControlUnreachable
	}
	resp, err := callControlConn(conn, procRec.UID, procRec.PID, ops.peerCred, controlRequest{
		Command:    controlCmdInspect,
		InstanceID: procRec.InstanceID,
	})
	if err != nil {
		return instanceStateUnknown, err
	}
	if !resp.OK || resp.InstanceID != procRec.InstanceID || resp.Mode != procRec.Mode ||
		resp.PID != procRec.PID || resp.StateDir != procRec.StateDir {
		return instanceStateUnknown, errIdentityMismatch
	}
	if host.Phase == hostingPhaseStopping {
		return instanceStateStopping, nil
	}
	return instanceStateRunning, nil
}

func (ops hostingOps) stopVerifiedDetached(ctx context.Context, host hostingRecord, procRec processRecord, stateDir string) error {
	if host.Mode != hostingModeDetached || procRec.Mode != hostingModeDetached {
		return clikit.Configf("cooperative stop is only supported for detached mode")
	}
	if ops.dialControl == nil || ops.peerCred == nil {
		return errControlUnreachable
	}
	conn, err := ops.dialControl(ctx, procRec.InstanceID)
	if err != nil {
		return errControlUnreachable
	}
	resp, err := callControlConn(conn, procRec.UID, procRec.PID, ops.peerCred, controlRequest{
		Command:    controlCmdStop,
		InstanceID: procRec.InstanceID,
	})
	if err != nil {
		return err
	}
	if !resp.OK || resp.InstanceID != procRec.InstanceID || resp.PID != procRec.PID {
		return errIdentityMismatch
	}
	return ops.waitDetachedExitAndUnlock(ctx, procRec, stateDir)
}

func (ops hostingOps) waitDetachedExitAndUnlock(ctx context.Context, procRec processRecord, stateDir string) error {
	waitCtx, cancel := context.WithTimeout(ctx, ops.stopTimeout())
	defer cancel()
	ticker := time.NewTicker(ops.stopInterval())
	defer ticker.Stop()
	for {
		if ops.isDetachedExitedAndFree(procRec, stateDir) {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return errStopTimeout
		case <-ticker.C:
		}
	}
}

func (ops hostingOps) isDetachedExitedAndFree(procRec processRecord, stateDir string) bool {
	lockState, _, _, lockErr := ops.checkLock(stateDir)
	if lockErr != nil || lockState != lockProbeFree {
		return false
	}
	if ops.inspectProc == nil {
		return false
	}
	live, err := ops.inspectProc(procRec.PID)
	if err != nil {
		return false
	}
	if !live.alive {
		return true
	}
	return live.uid != procRec.UID || live.startTicks != procRec.StartTicks ||
		live.exeDev != procRec.ExeDev || live.exeIno != procRec.ExeIno
}

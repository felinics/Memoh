package cliapp

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

const (
	updateCommand = "__self-update"
	jsonFlag      = "--json"
)

var discoverInstallationFunc = selfupdate.Discover

type daemonUpdater struct {
	serviceDir  string
	serviceRoot *os.Root
	native      string
	inst        selfupdate.Installation
	sched       *selfupdate.Scheduler
	lookupEnv   func(string) (string, bool)
	driver      selfupdate.HandoffDriver
	fetcher     selfupdate.Fetcher
	downloader  selfupdate.Downloader
	verifier    selfupdate.Verifier
	enabled     bool

	mu          sync.Mutex
	drainSignal chan struct{}
	drainClosed bool
	planReady   chan selfupdate.Plan
}

func defaultServiceDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(dir) {
		return "", clikit.Configf("cannot locate user configuration directory")
	}
	return filepath.Join(dir, appName, "service"), nil
}

func runUpdateCommand(args []string, stderr io.Writer) int {
	if !clientcmd.CleanEnvironment() || !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: updater requires a clean unelevated user account")
		return clikit.ExitConfig
	}
	if err := ensureMachineHome(); err != nil {
		return daemonFailure(stderr, err)
	}
	fs := flag.NewFlagSet(updateCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	txID := fs.String("transaction", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !selfupdate.ValidTransactionID(*txID) {
		_, _ = fmt.Fprintln(stderr, "memoh: invalid update transaction invocation")
		return clikit.ExitUsage
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return daemonFailure(stderr, err)
	}
	ctx, stop := daemonContext()
	defer stop()
	driver := service.UpdateDriver("")
	if driver == nil {
		_, _ = fmt.Fprintln(stderr, "memoh: user service updater is unavailable on this platform")
		return clikit.ExitUnavailable
	}
	err = selfupdate.RunUpdaterTransactionWithGate(ctx, serviceDir, *txID, driver, selfupdate.DefaultVerifier, resolveUpdateGate(serviceDir))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "memoh: update failed (%s)\n", err)
		return clikit.ExitUnavailable
	}
	return clikit.ExitOK
}

func (i *installation) writeInstallation(inst selfupdate.Installation) error {
	return selfupdate.Save(i.root, inst)
}

func (i *installation) describeUpdateState(out io.Writer) {
	st, err := selfupdate.LoadState(i.root)
	if err != nil {
		_, _ = fmt.Fprintln(out, "Update state: unavailable")
		return
	}
	_, _ = fmt.Fprintln(out, selfupdate.FormatStatusSummary(st))
}

func (i *installation) statusJSON(ctx context.Context, native string, stdout, stderr io.Writer) int {
	if i.hosting.nonSystemd {
		report, _, _ := i.linuxStatusReport(ctx, os.LookupEnv)
		data, marshalErr := json.Marshal(report)
		if marshalErr != nil {
			return daemonFailure(stderr, marshalErr)
		}
		_, _ = fmt.Fprintln(stdout, string(data))
		if report.Service != string(instanceStateRunning) {
			return clikit.ExitUnavailable
		}
		return clikit.ExitOK
	}
	cmd, err := service.Parse("status", nil)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	serviceState := "running"
	runErr := i.manage(cmd, ctx, native, io.Discard)
	if runErr != nil {
		serviceState = "stopped"
	}
	payload := daemonStatusJSON{
		Service:      serviceState,
		Mode:         platformDefaultHostingMode(),
		AutoStart:    true,
		UpdatePolicy: string(effectiveSystemUpdatePolicy(i.root, os.LookupEnv)),
		Update:       loadStatusUpdateState(i.root),
	}
	data, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		return daemonFailure(stderr, marshalErr)
	}
	_, _ = fmt.Fprintln(stdout, string(data))
	if runErr != nil {
		return clikit.ExitUnavailable
	}
	return clikit.ExitOK
}

func loadStatusUpdateState(root *os.Root) selfupdate.State {
	st, err := selfupdate.LoadState(root)
	if err != nil {
		return selfupdate.State{Schema: 1, State: selfupdate.StateInstallationInvalid, ErrorCode: selfupdate.ErrCodeInstallationInvalid}
	}
	return st
}

func openDaemonUpdater(native string, policy updatePolicy, lookupEnv func(string) (string, bool)) *daemonUpdater {
	if policy != updatePolicyAuto || native == "" || clientversion.ValidateBuildVersion(clientversion.Build) != nil {
		return nil
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return nil
	}
	root, err := os.OpenRoot(serviceDir)
	if err != nil {
		return nil
	}
	inst, ok, err := selfupdate.Load(root)
	if err == nil && !ok {
		_ = root.Close()
		return nil
	}
	if err != nil || inst.Validate(native) != nil {
		markInstallationInvalid(root)
		_ = root.Close()
		return nil
	}
	return newDaemonUpdater(serviceDir, root, native, inst, lookupEnv)
}

func newDaemonUpdater(serviceDir string, root *os.Root, native string, inst selfupdate.Installation, lookupEnv func(string) (string, bool)) *daemonUpdater {
	st, err := selfupdate.LoadState(root)
	if err != nil {
		st = selfupdate.State{Schema: 1, State: selfupdate.StateIdle}
	}
	return &daemonUpdater{
		serviceDir:  serviceDir,
		serviceRoot: root,
		native:      native,
		inst:        inst,
		sched:       selfupdate.NewScheduler(st, nil, nil),
		lookupEnv:   lookupEnv,
		driver:      service.UpdateDriver(native),
		fetcher:     selfupdate.DefaultFetcher(nil),
		downloader:  selfupdate.DefaultDownloader(nil),
		verifier:    selfupdate.DefaultVerifier,
		drainSignal: make(chan struct{}),
		planReady:   make(chan selfupdate.Plan, 1),
		enabled:     selfupdate.AutoUpdateEnabled(inst, lookupEnv),
	}
}

func markInstallationInvalid(root *os.Root) {
	st, _ := selfupdate.LoadState(root)
	st.State = selfupdate.StateInstallationInvalid
	st.ErrorCode = selfupdate.ErrCodeInstallationInvalid
	_ = selfupdate.SaveState(root, st)
}

func (u *daemonUpdater) close() {
	if u != nil && u.serviceRoot != nil {
		_ = u.serviceRoot.Close()
	}
}

func (u *daemonUpdater) drainChan() <-chan struct{} {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.drainSignal
}

func (u *daemonUpdater) signalPlan(plan selfupdate.Plan) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.drainClosed {
		return
	}
	select {
	case u.planReady <- plan:
		close(u.drainSignal)
		u.drainClosed = true
	default:
	}
}

func (u *daemonUpdater) takePlan() (selfupdate.Plan, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	select {
	case plan := <-u.planReady:
		return plan, true
	default:
		return selfupdate.Plan{}, false
	}
}

func (u *daemonUpdater) resetDrain() {
	u.mu.Lock()
	defer u.mu.Unlock()
	select {
	case <-u.planReady:
	default:
	}
	u.drainSignal = make(chan struct{})
	u.drainClosed = false
}

func (u *daemonUpdater) recordStartupReceipt() {
	if u == nil {
		return
	}
	version := clientversion.SemVer()
	if txID := selfupdate.FindPendingRestartTransaction(u.serviceDir, version); txID != "" {
		_ = selfupdate.WriteHealthReceipt(u.serviceDir, txID, version)
	}
	selfupdate.CleanupCompleted(u.serviceDir)
	selfupdate.CleanupStaleArtifacts(u.native)
}

func (u *daemonUpdater) startPeriodic(ctx context.Context) {
	if u == nil || !u.enabled || u.fetcher == nil {
		return
	}
	go func() {
		delay := selfupdate.FirstCheckDelay()
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			u.runCheck(ctx)
			delay = u.sched.NextCheckDelay()
		}
	}()
}

func (u *daemonUpdater) runCheck(ctx context.Context) {
	if u.fetcher == nil {
		return
	}
	dec, ran := u.sched.Check(ctx, u.inst, clientversion.SemVer(), clientversion.Number(), u.fetcher)
	if !ran {
		return
	}
	_ = selfupdate.SaveState(u.serviceRoot, dec.State)
	if dec.Plan != nil {
		u.signalPlan(*dec.Plan)
	}
}

func (u *daemonUpdater) handleMandatory(ctx context.Context, minimum uint64, stderr io.Writer) int {
	if u == nil || !u.enabled || u.driver == nil || u.fetcher == nil {
		if u != nil {
			st := u.sched.RecordManualRequired(clientversion.SemVer(), minimum)
			_ = selfupdate.SaveState(u.serviceRoot, st)
		}
		_, _ = fmt.Fprintln(stderr, "memoh: server requires a newer client; download and run the official installer for your platform")
		<-ctx.Done()
		return clikit.ExitOK
	}
	u.sched.RecordRequired(minimum)
	for ctx.Err() == nil {
		dec, ran := u.sched.Check(ctx, u.inst, clientversion.SemVer(), clientversion.Number(), u.fetcher)
		if ran {
			_ = selfupdate.SaveState(u.serviceRoot, dec.State)
			if dec.Plan != nil {
				if err := u.handoff(ctx, *dec.Plan); err == nil {
					return clikit.ExitOK
				}
			}
		}
		waitTimer := time.NewTimer(time.Minute)
		select {
		case <-ctx.Done():
			waitTimer.Stop()
			return clikit.ExitOK
		case <-waitTimer.C:
		}
	}
	return clikit.ExitOK
}

func (u *daemonUpdater) handoff(ctx context.Context, plan selfupdate.Plan) error {
	if u == nil || u.driver == nil {
		return errors.New(selfupdate.ErrCodeHandoffFailed)
	}
	tx, txDir, updaterExe, err := u.prepareTransaction(ctx, plan)
	if err != nil {
		return err
	}
	tx.Phase = selfupdate.PhaseHandingOff
	if err = selfupdate.SaveTransaction(txDir, tx); err != nil {
		return err
	}
	st := u.sched.State()
	st.State = selfupdate.StateHandingOff
	st.TargetVersion = plan.TargetVersion
	_ = selfupdate.SaveState(u.serviceRoot, st)
	if err = u.driver.StartUpdater(ctx, tx, updaterExe); err != nil {
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeHandoffFailed)
		return err
	}
	if err = selfupdate.WaitReady(ctx, txDir, tx.ID, 30*time.Second); err != nil {
		_ = u.driver.CleanupUpdater(context.WithoutCancel(ctx), tx.ID)
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeHandoffFailed)
		return err
	}
	return nil
}

func (u *daemonUpdater) prepareTransaction(ctx context.Context, plan selfupdate.Plan) (selfupdate.Transaction, string, string, error) {
	tx, txDir, err := selfupdate.CreateTransaction(u.serviceRoot, u.inst, clientversion.SemVer(), plan, os.Getpid(), service.ServiceDefPath())
	if err != nil {
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return selfupdate.Transaction{}, "", "", err
	}
	st := u.sched.State()
	st.State = selfupdate.StateStaging
	st.TargetVersion = plan.TargetVersion
	_ = selfupdate.SaveState(u.serviceRoot, st)
	if _, stageErr := selfupdate.Stage(ctx, txDir, &tx, plan.Release, u.downloader, u.verifier); stageErr != nil {
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return selfupdate.Transaction{}, "", "", stageErr
	}
	if backupErr := selfupdate.Backup(txDir, &tx); backupErr != nil {
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeStageFailed)
		return selfupdate.Transaction{}, "", "", backupErr
	}
	updaterExe, _, copyErr := selfupdate.CopyUpdaterBinary(txDir, u.inst.Native)
	if copyErr != nil {
		u.recordHandoffFailure(plan.TargetVersion, selfupdate.ErrCodeHandoffFailed)
		return selfupdate.Transaction{}, "", "", copyErr
	}
	return tx, txDir, updaterExe, nil
}

func (u *daemonUpdater) recordHandoffFailure(targetVersion, code string) {
	st := u.sched.RecordFailure(targetVersion, code)
	_ = selfupdate.SaveState(u.serviceRoot, st)
}

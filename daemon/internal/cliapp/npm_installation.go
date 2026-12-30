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
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/npmupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

const (
	updateCommand = "__npm-update"
	jsonFlag      = "--json"
)

var discoverNpmFunc = npmupdate.Discover

type daemonUpdater struct {
	serviceDir  string
	serviceRoot *os.Root
	inst        npmupdate.Installation
	sched       *npmupdate.Scheduler
	lookupEnv   func(string) (string, bool)
	driver      npmupdate.HandoffDriver
	drainSignal chan struct{}
	planReady   chan npmupdate.Plan
	enabled     bool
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
	fs := flag.NewFlagSet(updateCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	txID := fs.String("transaction", "", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !npmupdate.ValidTransactionID(*txID) {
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
	err = npmupdate.RunUpdaterTransaction(ctx, serviceDir, *txID, driver, npmupdate.DefaultRunner(os.LookupEnv), npmupdate.DefaultVerifier)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "memoh: update failed (%s)\n", err)
		return clikit.ExitUnavailable
	}
	return clikit.ExitOK
}

func (i *installation) writeNpm(inst npmupdate.Installation) error {
	return npmupdate.Save(i.root, inst)
}

func (i *installation) describeUpdateState(out io.Writer) {
	st, err := npmupdate.LoadState(i.root)
	if err != nil {
		_, _ = fmt.Fprintln(out, "Update state: unavailable")
		return
	}
	_, _ = fmt.Fprintln(out, npmupdate.FormatStatusSummary(st))
}

func (i *installation) statusJSON(ctx context.Context, native string, stdout, stderr io.Writer) int {
	cmd, err := service.Parse("status", nil)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	serviceState := "running"
	runErr := i.manage(cmd, ctx, native, io.Discard)
	if runErr != nil {
		serviceState = "stopped"
	}
	updateState, stErr := npmupdate.LoadState(i.root)
	if stErr != nil {
		updateState = npmupdate.State{Schema: 1, State: npmupdate.StateInstallationInvalid, ErrorCode: npmupdate.ErrCodeInstallationInvalid}
	}
	payload := struct {
		Service string          `json:"service"`
		Update  npmupdate.State `json:"update"`
	}{
		Service: serviceState,
		Update:  updateState,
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

func openDaemonUpdater(native string, fromPipe bool, lookupEnv func(string) (string, bool)) *daemonUpdater {
	if fromPipe || native == "" || clientversion.Number() == 0 {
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
	inst, ok, err := npmupdate.Load(root)
	if err != nil || !ok || inst.Validate(native) != nil {
		st, _ := npmupdate.LoadState(root)
		st.State = npmupdate.StateInstallationInvalid
		st.ErrorCode = npmupdate.ErrCodeInstallationInvalid
		_ = npmupdate.SaveState(root, st)
		_ = root.Close()
		return nil
	}
	st, err := npmupdate.LoadState(root)
	if err != nil {
		st = npmupdate.State{Schema: 1, State: npmupdate.StateIdle}
	}
	return &daemonUpdater{
		serviceDir:  serviceDir,
		serviceRoot: root,
		inst:        inst,
		sched:       npmupdate.NewScheduler(st, nil, nil),
		lookupEnv:   lookupEnv,
		driver:      service.UpdateDriver(native),
		drainSignal: make(chan struct{}),
		planReady:   make(chan npmupdate.Plan, 1),
		enabled:     npmupdate.AutoUpdateEnabled(inst, lookupEnv),
	}
}

func (u *daemonUpdater) close() {
	if u != nil && u.serviceRoot != nil {
		_ = u.serviceRoot.Close()
	}
}

func (u *daemonUpdater) recordStartupReceipt() {
	if u == nil {
		return
	}
	version := clientversion.SemVer()
	if txID := npmupdate.FindPendingRestartTransaction(u.serviceDir, version); txID != "" {
		_ = npmupdate.WriteHealthReceipt(u.serviceDir, txID, version)
	}
	npmupdate.CleanupCompleted(u.serviceDir)
}

func (u *daemonUpdater) startPeriodic(ctx context.Context) {
	if u == nil || !u.enabled {
		return
	}
	go func() {
		delay := npmupdate.FirstCheckDelay()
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
	workDir := filepath.Join(u.serviceDir, npmupdate.UpdateDir)
	_ = os.MkdirAll(workDir, 0o700)
	dec, ran := u.sched.Check(ctx, u.inst, workDir, clientversion.SemVer(), clientversion.Number(), npmupdate.DefaultRunner(u.lookupEnv))
	if !ran {
		return
	}
	_ = npmupdate.SaveState(u.serviceRoot, dec.State)
	if dec.Plan != nil {
		select {
		case u.planReady <- *dec.Plan:
			close(u.drainSignal)
		default:
		}
	}
}

func (u *daemonUpdater) handleMandatory(ctx context.Context, minimum uint64, stderr io.Writer) int {
	if u == nil || !u.enabled || u.driver == nil {
		if u != nil {
			st := u.sched.RecordManualRequired(clientversion.SemVer(), minimum)
			_ = npmupdate.SaveState(u.serviceRoot, st)
		}
		_, _ = fmt.Fprintln(stderr, "memoh: server requires a newer client; run npm install -g --include=optional --ignore-scripts @felinics/memoh@latest")
		<-ctx.Done()
		return clikit.ExitOK
	}
	u.sched.RecordRequired(minimum)
	for ctx.Err() == nil {
		workDir := filepath.Join(u.serviceDir, npmupdate.UpdateDir)
		_ = os.MkdirAll(workDir, 0o700)
		dec, ran := u.sched.Check(ctx, u.inst, workDir, clientversion.SemVer(), clientversion.Number(), npmupdate.DefaultRunner(u.lookupEnv))
		if ran {
			_ = npmupdate.SaveState(u.serviceRoot, dec.State)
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

func (u *daemonUpdater) handoff(ctx context.Context, plan npmupdate.Plan) error {
	if u == nil || u.driver == nil {
		return errors.New(npmupdate.ErrCodeHandoffFailed)
	}
	tx, txDir, updaterExe, err := u.prepareTransaction(ctx, plan)
	if err != nil {
		return err
	}
	tx.Phase = npmupdate.PhaseHandingOff
	if err = npmupdate.SaveTransaction(txDir, tx); err != nil {
		return err
	}
	st := u.sched.State()
	st.State = npmupdate.StateHandingOff
	st.TargetVersion = plan.TargetVersion
	_ = npmupdate.SaveState(u.serviceRoot, st)
	if err = u.driver.StartUpdater(ctx, tx, updaterExe); err != nil {
		u.recordHandoffFailure(plan.TargetVersion, npmupdate.ErrCodeHandoffFailed)
		return err
	}
	if err = npmupdate.WaitReady(ctx, txDir, tx.ID, 30*time.Second); err != nil {
		_ = u.driver.CleanupUpdater(context.WithoutCancel(ctx), tx.ID)
		u.recordHandoffFailure(plan.TargetVersion, npmupdate.ErrCodeHandoffFailed)
		return err
	}
	return nil
}

func (u *daemonUpdater) prepareTransaction(ctx context.Context, plan npmupdate.Plan) (npmupdate.Transaction, string, string, error) {
	tx, txDir, err := npmupdate.CreateTransaction(u.serviceRoot, u.inst, clientversion.SemVer(), plan, os.Getpid(), service.ServiceDefPath())
	if err != nil {
		u.recordHandoffFailure(plan.TargetVersion, npmupdate.ErrCodeStageFailed)
		return npmupdate.Transaction{}, "", "", err
	}
	st := u.sched.State()
	st.State = npmupdate.StateStaging
	st.TargetVersion = plan.TargetVersion
	_ = npmupdate.SaveState(u.serviceRoot, st)
	if _, stageErr := npmupdate.Stage(ctx, txDir, &tx, npmupdate.DefaultRunner(u.lookupEnv), npmupdate.DefaultVerifier); stageErr != nil {
		u.recordHandoffFailure(plan.TargetVersion, npmupdate.ErrCodeStageFailed)
		return npmupdate.Transaction{}, "", "", stageErr
	}
	if backupErr := npmupdate.Backup(txDir, &tx); backupErr != nil {
		u.recordHandoffFailure(plan.TargetVersion, npmupdate.ErrCodeStageFailed)
		return npmupdate.Transaction{}, "", "", backupErr
	}
	updaterExe, _, copyErr := npmupdate.CopyUpdaterBinary(txDir, u.inst.Native)
	if copyErr != nil {
		u.recordHandoffFailure(plan.TargetVersion, npmupdate.ErrCodeHandoffFailed)
		return npmupdate.Transaction{}, "", "", copyErr
	}
	return tx, txDir, updaterExe, nil
}

func (u *daemonUpdater) recordHandoffFailure(targetVersion, code string) {
	st := u.sched.RecordFailure(targetVersion, code)
	_ = npmupdate.SaveState(u.serviceRoot, st)
}

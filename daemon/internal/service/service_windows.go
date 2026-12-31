// Package service manages a per-user logon task through Task Scheduler 2.0.
package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	taskCreate       = 2 // TASK_CREATE, never TASK_CREATE_OR_UPDATE
	interactiveToken = 3
	fileNotFound     = 0x80070002
)

type scheduledTask struct {
	folder                        *ole.IDispatch
	name, sid, launcher, expected string
	prior                         snapshotMatch
}

// run uses the signed launcher, not the current versioned core, as the action.
func (cmd Command) run(ctx context.Context, launcher string, stdout io.Writer) error {
	task, err := cmd.logonTask(launcher)
	if err != nil {
		return err
	}
	return task.manage(ctx, cmd.action, stdout)
}

func inspectService(ctx context.Context, launcher string) (Snapshot, error) {
	if !validLauncher(launcher) {
		return Snapshot{State: SnapshotUnknown, Err: errInvalid}, errInvalid
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return Snapshot{State: SnapshotUnknown, Err: errTask}, errTask
	}
	sid := user.User.Sid.String()
	task := &scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: launcher}
	var snap Snapshot
	err = task.withFolder(ctx, func() error {
		var inspectErr error
		snap, inspectErr = task.inspectCurrent()
		return inspectErr
	})
	if err != nil {
		return Snapshot{State: SnapshotUnknown, Err: err}, err
	}
	return snap, nil
}

func (cmd Command) logonTask(launcher string) (*scheduledTask, error) {
	if !validLauncher(launcher) {
		return nil, errors.New("use the installed native executable as the signed-in user without elevation")
	}
	if cmd.prior.active && cmd.action != preflight && cmd.action != register && cmd.action != unregister {
		return nil, errInvalid
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, errTask
	}
	sid := user.User.Sid.String()
	task := &scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: launcher}
	switch cmd.action {
	case status, stop, absent:
		return task, nil
	case unregister:
		return cmd.configureUnregisterTask(task)
	case register, start, restart, preflight:
		if !cmd.prior.validReplace(launcher) {
			return nil, errForeign
		}
		task.prior = cmd.prior
		return cmd.configureTask(task)
	default:
		return nil, errTask
	}
}

func (cmd Command) configureUnregisterTask(task *scheduledTask) (*scheduledTask, error) {
	if !cmd.prior.active {
		return task, nil
	}
	if !cmd.prior.validOwned(task.launcher) {
		return nil, errForeign
	}
	task.expected = cmd.prior.definition
	return task, nil
}

func (cmd Command) configureTask(task *scheduledTask) (*scheduledTask, error) {
	launcher := task.launcher
	base, err := os.UserConfigDir()
	if err != nil {
		return nil, errTask
	}
	r, ok := cmd.validatedForAction(cmd.action)
	if ok {
		r, ok = r.forTask(filepath.Join(base, "memohd"))
	}
	if !ok || !separate(filepath.Dir(launcher), r.stateDir) || !trustedpath.ServicePathAllowed(launcher, r.workdir, r.fileRoot) {
		return nil, errors.New("expected a trusted server and a safe absolute local working directory")
	}
	if cmd.action == preflight && len(r.stateDir)+32 >= 260 {
		return nil, errInvalid
	}
	task.expected = taskArguments(r)
	return task, nil
}

// All COM references belong to this thread, including status polling.
func (t *scheduledTask) manage(ctx context.Context, action string, out io.Writer) error {
	return t.withFolder(ctx, func() error {
		return t.ensure(ctx, action, out)
	})
}

func (t *scheduledTask) withFolder(ctx context.Context, fn func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil && !hasCode(err, 1) {
		return errTask
	}
	defer ole.CoUninitialize()
	obj, err := oleutil.CreateObject("Schedule.Service")
	if err != nil {
		return errTask
	}
	defer obj.Release()
	scheduler, err := obj.QueryInterface(ole.IID_IDispatch)
	if err != nil {
		return errTask
	}
	defer scheduler.Release()
	if invoke(scheduler, "Connect") != nil {
		return errTask
	}
	root, err := oleutil.CallMethod(scheduler, "GetFolder", `\`)
	if err != nil {
		return errTask
	}
	defer clearVariant(root)
	t.folder = root.ToIDispatch()
	if t.folder == nil || ctx.Err() != nil {
		return errTask
	}
	return fn()
}

func (t *scheduledTask) ensure(ctx context.Context, action string, out io.Writer) error {
	current, err := t.open()
	switch {
	case err == nil:
		if done, existingErr := t.handleExisting(ctx, action, current); done {
			return existingErr
		}
	case !errors.Is(err, errMissing):
		return errTask
	case action == preflight || action == absent:
		return nil
	case action != register:
		return control(ctx, nil, action, out)
	default:
		if regErr := t.registerNew(ctx); regErr != nil {
			return regErr
		}
	}
	return control(ctx, t, action, out)
}

func (t *scheduledTask) handleExisting(ctx context.Context, action string, current *ole.VARIANT) (bool, error) {
	rawXML, hasXML := readTaskXML(current)
	clearVariant(current)
	if action == absent {
		return true, errExisting
	}
	if action == preflight {
		return true, t.preflightExisting(rawXML, hasXML)
	}
	if action == register && hasXML && !t.accepts(rawXML) && t.matchesPriorXML(rawXML) {
		if err := t.replacePrior(ctx); err != nil {
			return true, err
		}
		if err := t.registerNew(ctx); err != nil {
			return true, err
		}
	}
	return false, nil
}

func (t *scheduledTask) registerNew(ctx context.Context) error {
	data, encodeErr := taskXML(t.launcher, filepath.Dir(t.launcher), t.sid, t.expected)
	if encodeErr != nil || ctx.Err() != nil {
		return errTask
	}
	if invoke(t.folder, "RegisterTask", t.name, data, taskCreate, t.sid, nil, interactiveToken) != nil {
		return errTask
	}
	return nil
}

func (t *scheduledTask) replacePrior(ctx context.Context) error {
	old := &scheduledTask{
		folder:   t.folder,
		name:     t.name,
		sid:      t.sid,
		launcher: t.launcher,
		expected: t.prior.definition,
	}
	return control(ctx, old, unregister, io.Discard)
}

func (t *scheduledTask) inspectCurrent() (Snapshot, error) {
	v, err := t.open()
	if errors.Is(err, errMissing) {
		return Snapshot{State: SnapshotAbsent}, nil
	}
	if err != nil {
		return Snapshot{State: SnapshotUnknown, Err: errTask}, errTask
	}
	defer clearVariant(v)
	rawXML, hasXML := readTaskXML(v)
	if !hasXML {
		return Snapshot{State: SnapshotForeign, Err: errForeign}, nil
	}
	state, err := taskStateOf(v.ToIDispatch())
	if err != nil {
		return Snapshot{State: SnapshotUnknown, Err: errTask}, errTask
	}
	return t.snapshotFromXML(rawXML, state), nil
}

func readTaskXML(v *ole.VARIANT) (string, bool) {
	if v == nil || v.ToIDispatch() == nil {
		return "", false
	}
	desc, err := oleutil.GetProperty(v.ToIDispatch(), "Xml")
	defer clearVariant(desc)
	if err != nil || desc == nil {
		return "", false
	}
	return desc.ToString(), true
}

func clearVariant(v *ole.VARIANT) {
	if v != nil {
		_ = v.Clear()
	}
}

func invoke(obj *ole.IDispatch, method string, args ...any) error {
	result, err := oleutil.CallMethod(obj, method, args...)
	clearVariant(result)
	if err != nil {
		return errTask
	}
	return nil
}

func hasCode(err error, code uint32) bool {
	e, ok := errors.AsType[*ole.OleError](err)
	if !ok {
		return false
	}
	if e.Code() == uintptr(code) {
		return true
	}
	info, ok := errors.AsType[ole.EXCEPINFO](e.SubError())
	return ok && info.SCODE() == code
}

func (t *scheduledTask) open() (*ole.VARIANT, error) {
	v, err := oleutil.CallMethod(t.folder, "GetTask", t.name)
	if err != nil && hasCode(err, fileNotFound) {
		return nil, errMissing
	}
	if err != nil || v == nil || v.ToIDispatch() == nil {
		clearVariant(v)
		return nil, errTask
	}
	return v, nil
}

// Task Scheduler resolves names on each call. Re-read and verify the action
// before every mutation, even when we just waited for the task to stop.
func (t *scheduledTask) owned() (*ole.VARIANT, error) {
	v, err := t.open()
	if err != nil {
		return nil, err
	}
	description, err := oleutil.GetProperty(v.ToIDispatch(), "Xml")
	defer clearVariant(description)
	if err != nil || description == nil || !t.accepts(description.ToString()) {
		clearVariant(v)
		return nil, errForeign
	}
	return v, nil
}

func (t *scheduledTask) matches() bool {
	task, err := t.owned()
	clearVariant(task)
	return err == nil
}

func (t *scheduledTask) state() (string, error) {
	task, err := t.open()
	if err != nil {
		return "", err
	}
	defer clearVariant(task)
	return taskStateOf(task.ToIDispatch())
}

func taskStateOf(task *ole.IDispatch) (string, error) {
	st, err := oleutil.GetProperty(task, "State")
	if err != nil {
		return "", errTask
	}
	defer clearVariant(st)
	switch st.Val {
	case 1, 3:
		return stopped, nil // disabled or ready
	case 2:
		return starting, nil // queued
	case 4:
		return running, nil
	default:
		return "", errTask
	}
}

func (t *scheduledTask) start() error {
	task, err := t.owned()
	if err != nil {
		return err
	}
	defer clearVariant(task)
	return invoke(task.ToIDispatch(), "Run", nil)
}

func (t *scheduledTask) stop() error {
	task, err := t.owned()
	if err != nil {
		return err
	}
	defer clearVariant(task)
	return invoke(task.ToIDispatch(), "Stop", 0)
}

func (t *scheduledTask) remove() error {
	if !t.matches() {
		return errForeign
	}
	return invoke(t.folder, "DeleteTask", t.name, 0)
}

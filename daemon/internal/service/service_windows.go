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
}

// run uses the signed launcher, not the current versioned core, as the action.
func (cmd Command) run(ctx context.Context, launcher string, stdout io.Writer) error {
	task, err := cmd.logonTask(launcher)
	if err != nil {
		return err
	}
	return task.manage(ctx, cmd.action, stdout)
}

func (cmd Command) logonTask(launcher string) (*scheduledTask, error) {
	if !validPath(launcher) || filepath.Base(launcher) != "memoh.exe" || !trustedpath.TrustedFile(launcher, true) {
		return nil, errors.New("use the installed native executable as the signed-in user without elevation")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, errTask
	}
	sid := user.User.Sid.String()
	task := &scheduledTask{sid: sid, name: taskLabel + "-" + sid, launcher: launcher}
	switch cmd.action {
	case status, unregister, stop, absent:
		return task, nil
	case register, start, restart, preflight:
		return cmd.configureTask(task)
	default:
		return nil, errTask
	}
}

func (cmd Command) configureTask(task *scheduledTask) (*scheduledTask, error) {
	launcher := task.launcher
	base, err := os.UserConfigDir()
	if err != nil {
		return nil, errTask
	}
	r, ok := cmd.forTask(filepath.Join(base, "memohd"))
	if !ok || !separate(filepath.Dir(filepath.Dir(launcher)), r.stateDir) || !trustedpath.OutsideProject(launcher, r.workdir, r.fileRoot) {
		return nil, errors.New("expected a trusted server and an absolute local project separate from the installation and state")
	}
	if cmd.action == preflight && len(r.stateDir)+32 >= 260 {
		return nil, errInvalid
	}
	task.expected = taskArguments(r)
	return task, nil
}

// All COM references belong to this thread, including status polling.
func (t *scheduledTask) manage(ctx context.Context, action string, out io.Writer) error {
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
	return t.ensure(ctx, action, out)
}

func (t *scheduledTask) ensure(ctx context.Context, action string, out io.Writer) error {
	current, err := t.open()
	switch {
	case err == nil:
		clearVariant(current)
		if action == preflight || action == absent {
			return errExisting
		}
	case !errors.Is(err, errMissing):
		return errTask
	case action == preflight || action == absent:
		return nil
	case action != register:
		return control(ctx, nil, action, out)
	default:
		data, encodeErr := taskXML(t.launcher, filepath.Dir(t.launcher), t.sid, t.expected)
		if encodeErr != nil || ctx.Err() != nil {
			return errTask
		}
		if invoke(t.folder, "RegisterTask", t.name, data, taskCreate, t.sid, nil, interactiveToken) != nil {
			return errTask
		}
	}
	return control(ctx, t, action, out)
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
	st, err := oleutil.GetProperty(task.ToIDispatch(), "State")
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

//go:build windows

package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"

	"github.com/go-ole/go-ole"
	"github.com/go-ole/go-ole/oleutil"
	"golang.org/x/sys/windows"

	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	updateTaskPrefix   = "MemohUpdate-"
	updateTaskLimit    = "PT15M"
	taskCreateOrUpdate = 6 // TASK_CREATE_OR_UPDATE
)

type windowsUpdateDriver struct {
	sid string
}

// UpdateDriver returns the Task Scheduler 2.0 one-shot updater driver.
func UpdateDriver(_ string) selfupdate.HandoffDriver {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil
	}
	return windowsUpdateDriver{sid: user.User.Sid.String()}
}

// ServiceDefPath returns empty on Windows because Task Scheduler definitions live in COM.
func ServiceDefPath() string { return "" }

func (d windowsUpdateDriver) taskName(txID string) string {
	return updateTaskPrefix + d.sid + "-" + txID
}

func (d windowsUpdateDriver) StartUpdater(ctx context.Context, tx selfupdate.Transaction, updaterExe string) error {
	if !selfupdate.ValidTransactionID(tx.ID) || !validLauncher(updaterExe) {
		return errInvalid
	}
	args := "__self-update --transaction " + tx.ID
	data, err := oneShotTaskXML(updaterExe, filepath.Dir(updaterExe), d.sid, args)
	if err != nil {
		return err
	}
	return d.withFolder(ctx, func(folder *ole.IDispatch) error {
		name := d.taskName(tx.ID)
		if invoke(folder, "RegisterTask", name, data, taskCreate, d.sid, nil, interactiveToken) != nil {
			return errors.New(selfupdate.ErrCodeHandoffFailed)
		}
		v, err := oleutil.CallMethod(folder, "GetTask", name)
		if err != nil || v == nil || v.ToIDispatch() == nil {
			clearVariant(v)
			return errors.New(selfupdate.ErrCodeHandoffFailed)
		}
		defer clearVariant(v)
		return invoke(v.ToIDispatch(), "Run", nil)
	})
}

func (d windowsUpdateDriver) WaitOldExit(ctx context.Context, oldPID int) error {
	return selfupdate.DefaultWaitOldExit(ctx, oldPID)
}

func (d windowsUpdateDriver) ActivateService(ctx context.Context, _ selfupdate.Installation, oldNative, newNative string) error {
	if !validLauncher(oldNative) {
		return errInvalid
	}
	if newNative == oldNative {
		return d.withFolder(ctx, func(folder *ole.IDispatch) error {
			task := &scheduledTask{folder: folder, sid: d.sid, name: taskLabel + "-" + d.sid, launcher: oldNative}
			r, args, err := task.readActive()
			if err != nil {
				return err
			}
			if !separate(filepath.Dir(oldNative), r.stateDir) || !trustedpath.ServicePathAllowed(oldNative, r.workdir, r.fileRoot) {
				return errForeign
			}
			task.expected = args
			return control(ctx, task, start, io.Discard)
		})
	}
	return d.replaceTaskBinary(ctx, oldNative, newNative)
}

func (d windowsUpdateDriver) replaceTaskBinary(ctx context.Context, oldNative, newNative string) error {
	if !validLauncher(newNative) {
		return errInvalid
	}
	return d.withFolder(ctx, func(folder *ole.IDispatch) error {
		oldTask := &scheduledTask{folder: folder, sid: d.sid, name: taskLabel + "-" + d.sid, launcher: oldNative}
		r, args, err := oldTask.readActive()
		if err != nil {
			return err
		}
		if !separate(filepath.Dir(newNative), r.stateDir) || !trustedpath.ServicePathAllowed(newNative, r.workdir, r.fileRoot) {
			return errForeign
		}
		data, err := taskXML(newNative, filepath.Dir(newNative), d.sid, args)
		if err != nil {
			return errTask
		}
		if invoke(folder, "RegisterTask", oldTask.name, data, taskCreateOrUpdate, d.sid, nil, interactiveToken) != nil {
			return errTask
		}
		newTask := &scheduledTask{folder: folder, sid: d.sid, name: oldTask.name, launcher: newNative, expected: args}
		return control(ctx, newTask, start, io.Discard)
	})
}

func (t *scheduledTask) readActive() (registration, string, error) {
	v, err := t.open()
	if err != nil {
		return registration{}, "", err
	}
	desc, err := oleutil.GetProperty(v.ToIDispatch(), "Xml")
	clearVariant(v)
	defer clearVariant(desc)
	if err != nil || desc == nil {
		return registration{}, "", errForeign
	}
	r, args, ok := t.activeRegistration(desc.ToString())
	if !ok {
		return registration{}, "", errForeign
	}
	return r, args, nil
}

func (d windowsUpdateDriver) CleanupUpdater(ctx context.Context, txID string) error {
	if !selfupdate.ValidTransactionID(txID) {
		return nil
	}
	return d.withFolder(ctx, func(folder *ole.IDispatch) error {
		name := d.taskName(txID)
		v, err := oleutil.CallMethod(folder, "GetTask", name)
		if err != nil {
			clearVariant(v)
			return nil
		}
		_ = invoke(v.ToIDispatch(), "Stop", 0)
		clearVariant(v)
		_ = invoke(folder, "DeleteTask", name, 0)
		return nil
	})
}

func (d windowsUpdateDriver) withFolder(ctx context.Context, fn func(*ole.IDispatch) error) error {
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
	folder := root.ToIDispatch()
	if folder == nil || ctx.Err() != nil {
		return errTask
	}
	return fn(folder)
}

func oneShotTaskXML(updaterExe, dir, sid, args string) (string, error) {
	var task taskDefinition
	task.Version = "1.2"
	task.Source = fmt.Sprintf("ai.memoh.update:%s", filepath.Base(dir))
	task.Principals = []taskPrincipal{{ID: taskPrincipalID, UserID: sid, LogonType: taskLogon, RunLevel: taskRunLevel}}
	task.Settings = taskSettings{
		Instances:          "IgnoreNew",
		StartWhenAvailable: false,
		ExecutionTimeLimit: updateTaskLimit,
		DisallowBattery:    new(false),
		StopOnBattery:      new(false),
	}
	task.Actions.Context = taskPrincipalID
	task.Actions.All = []execAction{{XMLName: xml.Name{Local: "Exec"}, Command: updaterExe, Arguments: args, WorkingDirectory: dir}}
	data, err := xml.Marshal(task)
	return string(data), err
}

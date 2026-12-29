package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	taskLabel = "Memoh"

	stopped  = "stopped"
	starting = "starting"
	running  = "running"
)

var (
	errForeign = errors.New("refusing to manage a different or modified Memoh task; unregister the original task before changing its settings")
	errMissing = errors.New("no Memoh logon task is registered")
	errTask    = errors.New("cannot manage the current user's Memoh logon task; check Task Scheduler")
	errStart   = errors.New("the Memoh task did not start; check the installation and saved credential")
)

// Check task ownership again after every pending transition.
type managedTask interface {
	matches() bool
	state() (string, error)
	start() error
	stop() error
	remove() error
}

func control(ctx context.Context, s managedTask, action string, out io.Writer) error {
	if s == nil {
		if action == unregister {
			return nil
		}
		return errMissing
	}
	if ctx.Err() != nil {
		return errTask
	}
	if !s.matches() {
		return errForeign
	}
	if action == status {
		state, err := s.state()
		if err != nil {
			return errTask
		}
		_, _ = fmt.Fprintf(out, "%s: %s\n", taskLabel, state)
		if state != running {
			return errors.New("the Memoh task is not running")
		}
		return nil
	}
	return changeState(ctx, s, action)
}

func changeState(ctx context.Context, s managedTask, action string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	state, err := settled(ctx, s, "")
	if err != nil {
		return err
	}
	switch action {
	case register, start:
		return startTask(ctx, s, state)
	case unregister, stop, restart:
		if state == running {
			if s.stop() != nil {
				return errTask
			}
			state, err = settled(ctx, s, stopped)
		}
		if err != nil || state != stopped {
			return errTask
		}
		if action == restart {
			return startTask(ctx, s, state)
		}
		if action == unregister && s.remove() != nil {
			return errTask
		}
	default:
		return errTask
	}
	return nil
}

func startTask(ctx context.Context, s managedTask, state string) error {
	if state == running {
		return nil
	}
	if state != stopped || s.start() != nil {
		return errStart
	}
	if now, err := settled(ctx, s, running); err != nil || now != running {
		return errStart
	}
	return nil
}

// Run and Stop are asynchronous. Wait for the requested state, or for
// either stable state on the initial read. Never delete a running task.
func settled(ctx context.Context, s managedTask, want string) (string, error) {
	for {
		state, err := s.state()
		if err != nil || ctx.Err() != nil {
			return "", errTask
		}
		if state != starting && (want == "" || state == want) {
			if !s.matches() {
				return "", errForeign
			}
			return state, nil
		}
		select {
		case <-ctx.Done():
			return "", errTask
		case <-time.After(200 * time.Millisecond):
		}
	}
}

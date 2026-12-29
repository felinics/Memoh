// This build overlay never contacts the actual login service manager.
package service

import (
	"context"
	"io"
	"os"
	"path/filepath"
)

func (cmd Command) Run(_ context.Context, _ string, _ io.Writer) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	file := filepath.Join(dir, "test-service")
	switch cmd.action {
	case preflight, absent:
		if _, err = os.Stat(file); !os.IsNotExist(err) {
			return errExisting
		}
		return nil
	case register:
		if cmd.workdir == "" || cmd.fileRoot != cmd.workdir || cmd.workspace == "" {
			return errInvalid
		}
		return os.WriteFile(file, []byte(cmd.workspace), 0o600)
	case status:
		_, err = os.Stat(file)
		return err
	case unregister:
		return os.Remove(file)
	default:
		return errInvalid
	}
}

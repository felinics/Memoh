package cliapp

import (
	"os"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
)

const exeSuffix = ".exe"

func trustedEntry(path string, info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink == 0 && statelock.PrivateToUser(path, info)
}

func replaceDaemon(_ string, _ []string, _ *os.File) error {
	return os.ErrInvalid
}

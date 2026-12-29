//go:build unix

package main

import (
	"os"
	"syscall"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const suffix = ""

func start(core *os.File, argv []string) int {
	image, err := release.ExecutionPath(core)
	if err != nil {
		return failure("cannot bind the verified client to this filesystem")
	}
	if err := syscall.Exec(image, argv, os.Environ()); err != nil { //nolint:gosec // G204: only the signed core verified by release is executable here.
		return failure("cannot start the verified client")
	}
	return 0
}

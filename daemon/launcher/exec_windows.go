package main

import (
	"os"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const suffix = ".exe"

func start(core *os.File, argv []string) int {
	child, err := release.StartCore(core, argv)
	if err != nil {
		return failure("cannot start the verified client")
	}
	state, err := child.Wait()
	if err != nil {
		return failure("cannot wait for the verified client")
	}
	return state.ExitCode()
}

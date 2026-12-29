package main

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const suffix = ".exe"

func start(ctx context.Context, core *os.File, argv []string) int {
	if len(argv) < 3 || argv[1] != daemonCmd || argv[2] != runCmd {
		return runCore(core, argv, os.Stdin, nil)
	}
	root := filepath.Dir(filepath.Dir(argv[0]))
	stdin := os.Stdin
	for {
		current, err := strconv.ParseUint(filepath.Base(filepath.Dir(core.Name())), 10, 64)
		if err != nil {
			return failure("invalid release directory")
		}
		input, output, err := os.Pipe()
		if err != nil {
			return failure("cannot create restart pipe")
		}
		code := runCore(core, argv, stdin, output)
		if code != release.RestartExit {
			_ = input.Close()
			return code
		}
		var minimum uint64
		if binary.Read(input, binary.LittleEndian, &minimum) != nil || minimum <= current {
			_ = input.Close()
			return failure("invalid restart requirement")
		}
		core, err = (invocation{minimum: minimum}).openCore(ctx, root)
		if err != nil {
			_ = input.Close()
			return failure("no verified client meets the requirement; run memoh launcher update manually")
		}
		stdin = input
	}
}

func runCore(core *os.File, argv []string, stdin, restart *os.File) int {
	child, err := release.StartCore(core, argv, stdin, restart)
	if restart != nil {
		_ = restart.Close()
		_ = stdin.Close()
		_ = core.Close()
	}
	if err != nil {
		return failure("cannot start the verified client")
	}
	state, err := child.Wait()
	if err != nil {
		return failure("cannot wait for the verified client")
	}
	return state.ExitCode()
}

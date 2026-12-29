package policy

import (
	"fmt"
	"strings"
)

const (
	cliPath         = modulePath + "/cli/"
	managementCLI   = cliPath + "memohcli"
	managedCLI      = cliPath + "toolclient"
	managedCommands = cliPath + "agentcli"
	toolServer      = cliPath + "toolcli"
	daemonPath      = modulePath + "/daemon"
)

func forbiddenCLIImport(file, pkg string) bool {
	switch {
	case inAnyDir(file, []string{"cli/toolclient"}):
		return packageWithin(pkg, managementCLI) || packageWithin(pkg, toolServer) || packageWithin(pkg, daemonPath)
	case inAnyDir(file, []string{"cli/memohcli"}):
		return packageWithin(pkg, managedCommands) || packageWithin(pkg, managedCLI) ||
			packageWithin(pkg, toolServer) || packageWithin(pkg, daemonPath)
	case inAnyDir(file, []string{"daemon/launcher"}):
		return packageWithin(pkg, managementCLI) || packageWithin(pkg, managedCLI) ||
			packageWithin(pkg, managedCommands) || packageWithin(pkg, toolServer)
	}
	return false
}

// CheckCLISymbols checks the linked code, including indirect dependencies, in
// go tool nm output for a module-relative build target.
func CheckCLISymbols(pkg, symbols string) error {
	var required []string
	var forbidden []string
	switch pkg {
	case "./cli/memoh":
		// Unified memoh-core binary links customer CLI, managed toolclient, and daemon core,
		// and never links server-side tool execution.
		required = []string{managedCLI, managementCLI}
		forbidden = []string{toolServer + "."}
	case "./daemon/launcher":
		// The thin signed launcher verifies and executes memoh-core without linking business logic.
		forbidden = []string{managementCLI, managedCLI, managedCommands, toolServer + "."}
	default:
		return nil
	}
	for _, req := range required {
		if !strings.Contains(symbols, req+".") {
			return fmt.Errorf("%s must link %s", pkg, req)
		}
	}
	for _, pattern := range forbidden {
		if strings.Contains(symbols, pattern) {
			return fmt.Errorf("%s must not link %s", pkg, pattern)
		}
	}
	return nil
}

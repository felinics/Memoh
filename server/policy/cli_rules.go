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
	case inAnyDir(file, []string{"cli/memoh", "cli/toolclient"}):
		return packageWithin(pkg, managementCLI) || packageWithin(pkg, toolServer) || packageWithin(pkg, daemonPath)
	case inAnyDir(file, []string{"cli/memohctl", "cli/memohcli"}):
		return packageWithin(pkg, managedCommands) || packageWithin(pkg, managedCLI) ||
			packageWithin(pkg, toolServer) || packageWithin(pkg, daemonPath)
	}
	return false
}

// CheckCLISymbols checks the linked code, including indirect dependencies, in
// go tool nm output for a module-relative build target.
func CheckCLISymbols(pkg, symbols string) error {
	const kit = cliPath + "clikit."
	var required string
	var forbidden []string
	switch pkg {
	case "./cli/memoh":
		required = managedCLI
		forbidden = []string{
			managementCLI, "/cli/memohctl/", daemonPath + "/", toolServer + ".",
			kit + "NewStore", kit + "(*Store).", kit + "ReadPrivate",
			kit + "ProfileEnv.", kit + "NewProfileCommand", kit + "ResolveLoginProfileName", kit + "PollDeviceToken",
		}
	case "./cli/memohctl":
		required = managementCLI
		forbidden = []string{managedCLI, managedCommands, cliPath + "clikit/toolipc", daemonPath + "/", toolServer + "."}
	case "./daemon/memohd":
		// The signed core uses its own machine configuration and dispatches tools.
		forbidden = []string{managementCLI}
	case "./daemon/launcher":
		forbidden = []string{managementCLI, managedCLI, managedCommands}
	default:
		return nil
	}
	if required != "" && !strings.Contains(symbols, required+".") {
		return fmt.Errorf("%s must link %s", pkg, required)
	}
	for _, pattern := range forbidden {
		if strings.Contains(symbols, pattern) {
			return fmt.Errorf("%s must not link %s", pkg, pattern)
		}
	}
	return nil
}

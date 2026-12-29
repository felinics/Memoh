// Package clientcmd defines the local commands reserved by the machine client.
package clientcmd

import (
	"os"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

// InTerminal rejects partial as well as empty markers for local management.
// These markers can restrict the CLI but never grant tool access.
func InTerminal(lookup func(string) (string, bool)) bool {
	_, socket := lookup(toolipc.SocketEnv)
	_, execution := lookup(toolipc.ExecutionIDEnv)
	return socket || execution
}

// CleanEnvironment is required for pairing and service management.
func CleanEnvironment() bool {
	for _, name := range []string{"MEMOHD_TOKEN", "MEMOH_SETUP_TOKEN", "MEMOHD_SETUP_TOKEN"} {
		if _, ok := os.LookupEnv(name); ok {
			return false
		}
	}
	return !InTerminal(os.LookupEnv) && os.Getenv("MEMOH_NO_PROFILE") != "1"
}

// ServiceAction is the shared boundary between launcher routing and the core's
// user-service commands. Only the core parses service options.
func ServiceAction(name string) bool {
	switch name {
	case "register", "unregister", "status", "start", "stop", "restart":
		return true
	default:
		return false
	}
}

package auth

import (
	"os"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func resolveLoginServerOverride(inv *clikit.Invocation) (string, error) {
	if !inv.FlagSet(flagBackendURL) {
		return "", nil
	}
	raw := strings.TrimSpace(inv.String(flagBackendURL))
	if raw == "" {
		return "", clikit.Usagef("--%s must not be empty", flagBackendURL)
	}
	if inv.FlagSet(runtime.FlagServer) {
		if srv := strings.TrimSpace(inv.String(runtime.FlagServer)); srv != "" && srv != raw {
			return "", clikit.Usagef("--%s and --%s must not conflict", flagBackendURL, runtime.FlagServer)
		}
	}
	return raw, nil
}

func resolveLoginStaticToken(inv *clikit.Invocation) (string, bool, error) {
	hasToken := inv.FlagSet(runtime.FlagToken)
	hasFile := inv.FlagSet(flagFile)
	if hasToken && hasFile {
		return "", false, clikit.Usagef("pass either --%s or --%s, not both", runtime.FlagToken, flagFile)
	}
	if hasToken {
		tok := strings.TrimSpace(inv.String(runtime.FlagToken))
		if tok == "" {
			return "", false, clikit.Usagef("--%s must not be empty", runtime.FlagToken)
		}
		return tok, true, nil
	}
	if hasFile {
		path := strings.TrimSpace(inv.String(flagFile))
		if path == "" {
			return "", false, clikit.Usagef("--%s must not be empty", flagFile)
		}
		data, err := os.ReadFile(path) //nolint:gosec // G304: user-supplied CLI token file path.
		if err != nil {
			return "", false, clikit.Usagef("read token file: %v", err)
		}
		tok := strings.TrimSpace(string(data))
		if tok == "" || len(tok) > maxStdinTokenBytes {
			return "", false, clikit.Usagef("token file is empty or exceeds maximum length")
		}
		return tok, true, nil
	}
	return "", false, nil
}

func effectiveServer(rt *runtime.Runtime, inv *clikit.Invocation, cfg *clikit.Config, override string) string {
	if override != "" {
		return override
	}
	return rt.ServerURL(inv, cfg)
}

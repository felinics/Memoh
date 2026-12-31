//go:build linux

package cliapp

import "context"

func configureExternalHelperLinuxHosting() {
	defaultProbeUserManager = func(context.Context, string) userManagerProbeResult {
		return userManagerProbeResult{
			status:        userManagerAvailable,
			unitOwnership: unitAbsent,
		}
	}
}

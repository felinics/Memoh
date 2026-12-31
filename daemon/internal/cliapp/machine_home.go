package cliapp

import (
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/felinics/memoh/v2/cli/clikit"
)

var checkMachineHome = ensureMachineHome

type machineHomeEnv struct {
	goos      string
	uid       int
	euid      int
	accountFn func() (*user.User, error)
	lookupEnv func(string) (string, bool)
	setenv    func(string, string) error
}

// ensureMachineHome validates and stabilizes HOME against the current
// unprivileged account record on Darwin before any account directory lookup.
func ensureMachineHome() error {
	return ensureMachineHomeWith(machineHomeEnv{
		goos:      runtime.GOOS,
		uid:       os.Getuid(),
		euid:      os.Geteuid(),
		accountFn: user.Current,
		lookupEnv: os.LookupEnv,
		setenv:    os.Setenv,
	})
}

func ensureMachineHomeWith(env machineHomeEnv) error {
	if env.goos != darwinOS {
		return nil
	}
	if env.uid == 0 || env.euid == 0 || env.uid != env.euid {
		return clikit.Configf("run machine management from your unelevated user account")
	}
	account, err := env.accountFn()
	if err != nil || account == nil || account.Uid != strconv.Itoa(env.uid) {
		return clikit.Configf("cannot verify the current user account")
	}
	canonicalHome, canonicalInfo, err := validateAccountHome(account.HomeDir)
	if err != nil {
		return err
	}
	return verifyEnvHome(env, canonicalHome, canonicalInfo)
}

func verifyEnvHome(env machineHomeEnv, canonicalHome string, canonicalInfo os.FileInfo) error {
	envHome, hasHome := env.lookupEnv("HOME")
	if !hasHome || envHome == "" {
		if setErr := env.setenv("HOME", canonicalHome); setErr != nil {
			return clikit.Configf("cannot initialize HOME for the current user account")
		}
		return nil
	}
	if !filepath.IsAbs(envHome) || isSystemRootPath(envHome) {
		return clikit.Configf("HOME must point to the current user account directory")
	}
	envInfo, statErr := os.Stat(envHome)
	if statErr != nil || !envInfo.IsDir() {
		return clikit.Configf("HOME must be an accessible directory matching the current user account")
	}
	if !os.SameFile(canonicalInfo, envInfo) {
		return clikit.Configf("HOME does not match the current user account directory")
	}
	if envHome != canonicalHome {
		if setErr := env.setenv("HOME", canonicalHome); setErr != nil {
			return clikit.Configf("cannot normalize HOME for the current user account")
		}
	}
	return nil
}

func validateAccountHome(home string) (string, os.FileInfo, error) {
	if home == "" || !filepath.IsAbs(home) || filepath.Clean(home) != home || isSystemRootPath(home) {
		return "", nil, clikit.Configf("the current user account home directory is invalid")
	}
	info, err := os.Stat(home)
	if err != nil || !info.IsDir() {
		return "", nil, clikit.Configf("the current user account home directory is unavailable")
	}
	canonical, err := filepath.EvalSymlinks(home)
	if err != nil || !filepath.IsAbs(canonical) || filepath.Clean(canonical) != canonical || isSystemRootPath(canonical) {
		return "", nil, clikit.Configf("the current user account home directory is invalid")
	}
	canonicalInfo, err := os.Stat(canonical)
	if err != nil || !canonicalInfo.IsDir() || !os.SameFile(info, canonicalInfo) {
		return "", nil, clikit.Configf("the current user account home directory is unavailable")
	}
	return canonical, canonicalInfo, nil
}

func isSystemRootPath(path string) bool {
	clean := filepath.Clean(path)
	return clean == filepath.Dir(clean)
}

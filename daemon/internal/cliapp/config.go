package cliapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

const (
	appName      = "memohd"
	noProfileEnv = "MEMOH_NO_PROFILE"

	serverEnv    = "MEMOHD_SERVER"
	workspaceEnv = "MEMOHD_WORKSPACE"
	stateDirEnv  = "MEMOHD_STATE_DIR"
	profileEnv   = "MEMOHD_PROFILE"

	// Reject this variable even when empty. Clearing it cannot hide the
	// process's initial environment.
	tokenEnv = "MEMOHD_TOKEN"

	maxCredentialBytes = 256
	startupHint        = "use memoh setup to register the background service"

	// workspaceKey and stateDirKey are the keys in the extra settings of a
	// profile.
	workspaceKey = "workspace"
	stateDirKey  = "state_dir"
)

// config is the validated configuration of one run.
type config struct {
	fileRoot, workdir, profilePath string
	server                         string
	workspaceID                    string
	token                          string
	stateDir                       string
}

// A pipe is an explicit one-shot handoff, including after a verified upgrade.
// No failure while reading it may fall back to a different saved credential.
func startupConfig(launcher string, args []string, stdin *os.File, stderr io.Writer, lookupEnv func(string) (string, bool)) (config, bool, error) {
	info, err := stdin.Stat()
	if launcher == "" || (err == nil && info.Mode()&os.ModeNamedPipe != 0) {
		cfg, loadErr := loadConfig(args, stdin, stderr, lookupEnv)
		return cfg, true, loadErr
	}
	if !clientcmd.PersonalAccount() {
		return config{}, false, clikit.Configf("run the paired machine from your unelevated user account")
	}
	if homeErr := ensureMachineHome(); homeErr != nil {
		return config{}, false, homeErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	cfg, err := savedConfig(ctx, args, stderr)
	return cfg, false, err
}

// Only non-secret settings come from flags, the environment or a profile.
func loadConfig(args []string, stdin *os.File, stderr io.Writer, lookupEnv func(string) (string, bool)) (config, error) {
	cfg, err := daemonSettings(args, stderr, lookupEnv)
	if err != nil {
		return config{}, err
	}
	if cfg.token, err = readCredential(stdin); err != nil {
		return config{}, err
	}
	return cfg, nil
}

func daemonSettings(args []string, stderr io.Writer, lookupEnv func(string) (string, bool)) (config, error) {
	opts, profileName, err := daemonFlags(args, stderr)
	if err != nil {
		return config{}, err
	}

	if _, present := lookupEnv(tokenEnv); present {
		return config{}, clikit.ConfigWithHint(tokenEnv+" must not be set", startupHint)
	}
	getenv := func(name string) string {
		value, _ := lookupEnv(name)
		return value
	}
	file, err := clikit.NewStore(appName, getenv)
	if err != nil {
		return config{}, err
	}
	profile, err := loadProfile(clikit.ResolveSetting(profileName, getenv(profileEnv), "", ""), file)
	if err != nil {
		return config{}, err
	}
	cfg := config{
		fileRoot:    opts.fileRoot,
		workdir:     opts.workdir,
		profilePath: file.Path,
		workspaceID: clikit.ResolveSetting(opts.workspaceID, getenv(workspaceEnv), profile.Extra[workspaceKey], ""),
		stateDir:    clikit.ResolveSetting(opts.stateDir, getenv(stateDirEnv), profile.Extra[stateDirKey], ""),
	}
	// Workspace commands can edit the profile. Only the launcher may choose
	// where the daemon sends the credential on its next start.
	if cfg.server, err = checkServer(clikit.ResolveSetting(opts.server, getenv(serverEnv), "", "")); err != nil {
		return config{}, err
	}
	if cfg.workspaceID == "" {
		return config{}, clikit.ConfigWithHint("no Workspace configured", "set --workspace or "+workspaceEnv)
	}
	if cfg.stateDir == "" {
		configDir, dirErr := os.UserConfigDir()
		if dirErr != nil {
			return config{}, clikit.Configf("locate the config directory: %v", dirErr)
		}
		cfg.stateDir = filepath.Join(configDir, appName)
	}
	return cfg, nil
}

// A saved credential is never selected by profile contents. Explicit service
// arguments also avoid depending on the startup environment of a user service.
func savedConfig(ctx context.Context, args []string, stderr io.Writer) (config, error) {
	cfg, profile, err := daemonFlags(args, stderr)
	if err != nil {
		return config{}, err
	}
	if !clientcmd.CleanEnvironment() || profile != "" {
		return config{}, clikit.Configf("saved credentials require explicit flags outside a tool session")
	}
	if cfg.server, err = pairingOrigin(cfg.server); err != nil {
		return config{}, err
	}
	if cfg.stateDir == "" {
		base, e := os.UserConfigDir()
		if e != nil {
			return config{}, clikit.Configf("cannot locate the daemon state directory")
		}
		cfg.stateDir = filepath.Join(base, appName)
	}
	cfg.token, err = loadSavedCredential(ctx, cfg.server, cfg.workspaceID, cfg.fileRoot)
	if err != nil {
		return config{}, err
	}
	return cfg, nil
}

func loadSavedCredential(ctx context.Context, origin, workspaceID, fileRoot string) (string, error) {
	target, err := vault.NewTarget(origin, workspaceID)
	if err != nil {
		return "", clikit.Configf("set --workspace to the paired workspace ID")
	}
	if err = filesystem.CheckCredentialBoundary(fileRoot); err != nil {
		return "", clikit.Configf("cannot safely exclude machine credentials from file access")
	}
	token, err := target.Load(ctx)
	if err != nil {
		var fallback error
		if errors.Is(err, vault.ErrNotFound) {
			fallback = clikit.ConfigWithHint("machine is not paired with this workspace and connector", startupHint)
		} else {
			fallback = clikit.ConfigWithHint("cannot load the saved machine credential", startupHint)
		}
		return "", credentialLoadError(err, "", nil, fallback)
	}
	return token, nil
}

func readCredential(stdin *os.File) (string, error) {
	token, err := readTokenPipe(stdin, startupHint)
	if err != nil {
		return "", err
	}
	if !vault.Valid(token) {
		return "", clikit.ConfigWithHint("invalid machine credential", startupHint)
	}
	return token, nil
}

// Require EOF before serving commands. Never prompt on a terminal or accept
// a redirected file that a command running as the same user could reopen.
func readTokenPipe(stdin *os.File, hint string) (string, error) {
	info, err := stdin.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return "", clikit.ConfigWithHint("standard input must be a pipe", hint)
	}
	// Allow one optional LF or CRLF and read one more byte to detect overflow.
	raw, err := io.ReadAll(io.LimitReader(stdin, maxCredentialBytes+3))
	closeErr := stdin.Close()
	if err != nil || closeErr != nil {
		return "", clikit.ConfigWithHint("cannot read the credential", hint)
	}
	token := string(raw)
	if line, ok := strings.CutSuffix(token, "\n"); ok {
		token = strings.TrimSuffix(line, "\r")
	}
	if len(token) > maxCredentialBytes {
		return "", clikit.ConfigWithHint("credential is too long", hint)
	}
	return token, nil
}

func daemonFlags(args []string, stderr io.Writer) (config, string, error) {
	var opts config
	fs := flag.NewFlagSet(appName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.workdir, "workdir", "", "initial working directory for commands and files (does not enable file access)")
	fs.StringVar(&opts.fileRoot, "file-root", "", "enable file access within this directory (also the default workdir, does not sandbox commands)")
	fs.StringVar(&opts.server, "server", "", "server URL (required unless "+serverEnv+" is set); use https unless the server is on this machine")
	fs.StringVar(&opts.workspaceID, "workspace", "", "ID of the Workspace this machine serves ("+workspaceEnv+")")
	fs.StringVar(&opts.stateDir, "state-dir", "", "directory of the local daemon lock and identity binding ("+stateDirEnv+"; default: the user config directory)")
	profileName := fs.String("profile", "", "profile in the configuration file ("+profileEnv+")")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintf(stderr, "Usage of %s:\n", appName)
		fs.SetOutput(stderr)
		fs.PrintDefaults()
		_, _ = fmt.Fprintf(stderr, "At startup, %s.\n", startupHint)
		return config{}, "", err
	} else if err != nil {
		// The flag parser can quote the rejected value in its error.
		if strings.Contains(err.Error(), "mc_wk_") || strings.Contains(err.Error(), "mc_enr_") {
			return config{}, "", clikit.Usagef("invalid daemon option; see memoh daemon run --help")
		}
		return config{}, "", clikit.Usagef("%v", err)
	}
	if fs.NArg() > 0 {
		return config{}, "", clikit.Usagef("unexpected positional argument")
	}
	return opts, *profileName, nil
}

// loadProfile returns the selected profile, or an empty one if none was
// selected and the default one does not exist.
func loadProfile(name string, file *clikit.Store) (*clikit.Profile, error) {
	stored, err := file.Load()
	if err != nil {
		return nil, clikit.Configf("cannot load the daemon configuration from %s", file.Path)
	}
	// A command can read every profile in this file, even with mode 0600.
	for _, p := range stored.Profiles {
		if p != nil && p.Token != "" {
			return nil, clikit.ConfigWithHint("remove stored credentials from all daemon profiles", startupHint)
		}
	}
	profile, ok := stored.LookupProfile(name)
	if !ok {
		if name != "" {
			return nil, clikit.Configf("selected profile is not in %s", file.Path)
		}
		return &clikit.Profile{}, nil
	}
	return profile, nil
}

// checkServer validates and normalizes an http:// or https:// server origin.
func checkServer(raw string) (string, error) {
	if raw == "" {
		return "", clikit.ConfigWithHint("no server configured", "set --server or "+serverEnv)
	}
	// The URL is left out of the errors: it may contain a password.
	origin, err := clikit.ParseWorkspaceOrigin(raw)
	if err != nil {
		return "", clikit.Configf("the server must be a valid http:// or https:// origin without credentials, path, query, or fragment")
	}
	return origin, nil
}

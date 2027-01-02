package cliapp

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/service"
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
	fileRootHint       = "set --file-root to the project directory"
	reregisterHint     = "run memoh daemon register to update the background service"

	// workspaceKey and stateDirKey are the keys in the extra settings of a
	// profile.
	workspaceKey = "workspace"
	stateDirKey  = "state_dir"
)

var (
	tokenPipeReadTimeout = 5 * time.Second
	errTokenPipeTimeout  = errors.New("timed out waiting for enrollment code on stdin")
)

// config is the validated configuration of one run.
type config struct {
	fileRoot, workdir, profilePath, serviceDir string
	server                                     string
	apiServer                                  string
	workspaceID                                string
	tenantID                                   string
	ownerScope                                 string
	stateDir                                   string
	savedRegistration                          bool
}

// startupConfig loads non-secret daemon configuration from either explicit
// local flags or the verified saved registration. Static machine credentials
// via MEMOHD_TOKEN or stdin pipes are strictly rejected.
func startupConfig(launcher string, args []string, stdin *os.File, stderr io.Writer, lookupEnv func(string) (string, bool)) (config, bool, error) {
	if _, present := lookupEnv(tokenEnv); present {
		return config{}, false, clikit.ConfigWithHint(tokenEnv+" must not be set", startupHint)
	}
	if isPipeStdin(stdin) {
		return config{}, false, clikit.ConfigWithHint("static machine credentials on stdin are no longer supported", startupHint)
	}
	if launcher == "" {
		cfg, loadErr := daemonSettings(args, stderr, lookupEnv)
		return cfg, false, loadErr
	}
	if !clientcmd.PersonalAccount() {
		return config{}, false, clikit.Configf("run the paired machine from your unelevated user account")
	}
	if homeErr := checkMachineHome(); homeErr != nil {
		return config{}, false, homeErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	cfg, err := savedConfigForLauncher(ctx, launcher, args, stderr)
	return cfg, false, err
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
	if err = requireFileRoot(cfg.fileRoot); err != nil {
		return config{}, err
	}
	if cfg.stateDir == "" {
		configDir, dirErr := os.UserConfigDir()
		if dirErr != nil {
			return config{}, clikit.Configf("locate the config directory: %v", dirErr)
		}
		cfg.stateDir = filepath.Join(configDir, appName)
	}
	fillDaemonSettingDefaults(&cfg)
	return cfg, nil
}

func fillDaemonSettingDefaults(cfg *config) {
	if cfg.serviceDir == "" {
		if serviceDir, dirErr := defaultServiceDir(); dirErr == nil {
			cfg.serviceDir = serviceDir
		} else {
			cfg.serviceDir = filepath.Dir(cfg.stateDir)
		}
	}
	if cfg.apiServer == "" {
		cfg.apiServer = cfg.server
	}
}

// A saved credential is never selected by profile contents. Explicit service
// arguments also avoid depending on the startup environment of a user service.
func savedConfig(ctx context.Context, args []string, stderr io.Writer) (config, error) {
	return savedConfigForLauncher(ctx, "", args, stderr)
}

func savedConfigForLauncher(ctx context.Context, launcher string, args []string, stderr io.Writer) (config, error) {
	if len(args) == 0 {
		return savedRegisteredConfig(ctx, launcher)
	}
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
	serviceDir, r, err := loadVerifiedSavedRegistrationWithDir(launcher)
	if err != nil {
		return config{}, err
	}
	if err = validateSavedFileRoot(cfg.fileRoot); err != nil {
		return config{}, err
	}
	if err = matchSavedRegistration(cfg, r); err != nil {
		return config{}, err
	}
	if cfg.stateDir == "" {
		stateDir, e := service.CanonicalStateDir(r.Workspace)
		if e != nil {
			return config{}, clikit.Configf("cannot locate the daemon state directory")
		}
		cfg.stateDir = stateDir
	}
	_ = ctx
	cfg.apiServer = r.Server
	cfg.tenantID = r.TenantID
	cfg.ownerScope = r.OwnerScope
	cfg.serviceDir = serviceDir
	cfg.savedRegistration = true
	return cfg, nil
}

func savedRegisteredConfig(ctx context.Context, launcher string) (config, error) {
	if !clientcmd.CleanEnvironment() {
		return config{}, clikit.Configf("saved credentials require a clean environment outside a tool session")
	}
	r, err := loadVerifiedSavedRegistration(launcher)
	if err != nil {
		return config{}, err
	}
	return buildRegisteredConfig(ctx, launcher, r)
}

func buildRegisteredConfig(ctx context.Context, launcher string, r registration) (config, error) {
	origin, err := pairingOrigin(r.Connector)
	if err != nil {
		return config{}, err
	}
	if err = validateSavedFileRoot(r.Workdir); err != nil {
		return config{}, err
	}
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return config{}, err
	}
	if !projectAllowedWithPrivateDirs(r.Workdir, serviceDir, launcherPrivateDir(launcher)) {
		return config{}, clikit.Configf("the working directory cannot be the installation or private state directory")
	}
	if filesystem.CheckPrivateDirBoundary(r.Workdir, managedPrivateFileDirs(launcher, serviceDir, "", "", os.LookupEnv)...) != nil {
		return config{}, clikit.Configf("cannot safely exclude client configuration or service directories from file access")
	}
	stateDir, err := service.CanonicalStateDir(r.Workspace)
	if err != nil {
		return config{}, clikit.Configf("cannot locate the daemon state directory")
	}
	_ = ctx
	return config{
		server:            origin,
		apiServer:         r.Server,
		workspaceID:       r.Workspace,
		tenantID:          r.TenantID,
		ownerScope:        r.OwnerScope,
		workdir:           r.Workdir,
		fileRoot:          r.Workdir,
		stateDir:          stateDir,
		serviceDir:        serviceDir,
		savedRegistration: true,
	}, nil
}

func requireFileRoot(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return clikit.ConfigWithHint("no file root configured", fileRootHint)
	}
	if _, err := filesystem.WorkingDirectory(raw); err != nil {
		return clikit.ConfigWithHint("file root must be an accessible non-root directory", fileRootHint)
	}
	return nil
}

func validateSavedFileRoot(raw string) error {
	if err := requireFileRoot(raw); err != nil {
		return err
	}
	if !filepath.IsAbs(raw) {
		return clikit.ConfigWithHint("file root must be an absolute directory path", fileRootHint)
	}
	if err := filesystem.CheckCredentialBoundary(raw); err != nil {
		return clikit.Configf("cannot safely exclude machine credentials from file access")
	}
	return nil
}

func loadVerifiedSavedRegistration(launcher string) (registration, error) {
	_, r, err := loadVerifiedSavedRegistrationWithDir(launcher)
	return r, err
}

func loadVerifiedSavedRegistrationWithDir(launcher string) (string, registration, error) {
	serviceDir, err := defaultServiceDir()
	if err != nil {
		return "", registration{}, err
	}
	r, ok, err := readSavedRegistration(serviceDir)
	if err != nil {
		return "", registration{}, err
	}
	if ok && r.legacyNoFilesDisabled {
		return "", registration{}, legacyNoFilesError(launcher, r)
	}
	if !ok || r.Workspace == "" {
		return "", registration{}, clikit.ConfigWithHint("no confirmed local registration", startupHint)
	}
	return serviceDir, r, nil
}

func matchSavedRegistration(cfg config, r registration) error {
	if r.Connector != cfg.server || r.Workspace != cfg.workspaceID {
		return clikit.ConfigWithHint("daemon startup target does not match the local registration", reregisterHint)
	}
	if !sameDirectory(cfg.fileRoot, r.Workdir) {
		return clikit.ConfigWithHint("file root does not match the local registration", reregisterHint)
	}
	if cfg.workdir != "" && (!filepath.IsAbs(cfg.workdir) || !sameDirectory(cfg.workdir, r.Workdir)) {
		return clikit.ConfigWithHint("working directory does not match the local registration", reregisterHint)
	}
	return nil
}

func sameDirectory(a, b string) bool {
	resolvedA, err := filesystem.WorkingDirectory(a)
	if err != nil {
		return false
	}
	resolvedB, err := filesystem.WorkingDirectory(b)
	if err != nil {
		return false
	}
	if resolvedA != resolvedB {
		return false
	}
	infoA, errA := os.Stat(resolvedA)
	infoB, errB := os.Stat(resolvedB)
	return errA == nil && errB == nil && infoA.IsDir() && infoB.IsDir() && os.SameFile(infoA, infoB)
}

// readTokenPipe reads a single bounded one-time enrollment code (mc_enr_*) from
// a pipe without blocking forever on EOF when a third-party process holds the
// write end open. Never prompt on a terminal or accept a redirected file that a
// command running as the same user could reopen.
func readTokenPipe(stdin *os.File) (string, error) {
	return readTokenPipeContext(context.Background(), stdin)
}

func readTokenPipeContext(ctx context.Context, stdin *os.File) (string, error) {
	if stdin == nil {
		return "", clikit.ConfigWithHint("standard input must be a pipe; the code was not used", setupHint)
	}
	info, err := stdin.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		_ = stdin.Close()
		return "", clikit.ConfigWithHint("standard input must be a pipe; the code was not used", setupHint)
	}
	// Allow one optional LF or CRLF and read one more byte to detect overflow.
	raw, readErr := readBoundedTokenPipe(ctx, stdin, maxCredentialBytes+3, tokenPipeReadTimeout)
	defer clear(raw)
	if err := classifyTokenPipeError(ctx, readErr); err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", clikit.ConfigWithHint("enrollment code on stdin is empty; the code was not used", setupHint)
	}
	if nl := bytes.IndexByte(raw, '\n'); nl >= 0 && nl < len(raw)-1 {
		return "", clikit.ConfigWithHint("enrollment code on stdin must be a single line; the code was not used", setupHint)
	}
	token := string(raw)
	if line, ok := strings.CutSuffix(token, "\n"); ok {
		token = strings.TrimSuffix(line, "\r")
	}
	if len(token) > maxCredentialBytes {
		return "", clikit.ConfigWithHint("credential is too long; the code was not used", setupHint)
	}
	return token, nil
}

func classifyTokenPipeError(ctx context.Context, readErr error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			return context.Canceled
		}
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return clikit.ConfigWithHint("timed out waiting for the enrollment code on stdin; the code was not used", setupHint)
		}
	}
	if readErr == nil {
		return nil
	}
	if errors.Is(readErr, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(readErr, errTokenPipeTimeout) || errors.Is(readErr, context.DeadlineExceeded) {
		return clikit.ConfigWithHint("timed out waiting for the enrollment code on stdin; the code was not used", setupHint)
	}
	return clikit.ConfigWithHint("cannot read the credential; the code was not used", setupHint)
}

func daemonFlags(args []string, stderr io.Writer) (config, string, error) {
	var opts config
	fs := flag.NewFlagSet(appName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.workdir, "workdir", "", "initial working directory for commands and files within --file-root (defaults to --file-root)")
	fs.StringVar(&opts.fileRoot, "file-root", "", "required root directory for file access (also the default workdir; does not sandbox commands)")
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
		if containsConfirmationSecret(err.Error()) {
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

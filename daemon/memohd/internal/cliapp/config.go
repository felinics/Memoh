package cliapp

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

const (
	appName = "memohd"

	serverEnv    = "MEMOHD_SERVER"
	workspaceEnv = "MEMOHD_WORKSPACE"
	stateDirEnv  = "MEMOHD_STATE_DIR"
	profileEnv   = "MEMOHD_PROFILE"

	// Reject this variable even when empty. Clearing it cannot hide the
	// process's initial environment.
	tokenEnv = "MEMOHD_TOKEN"

	maxCredentialBytes = 256
	credentialHint     = "pipe one machine credential to standard input and close the pipe"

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

// Only non-secret settings come from flags, the environment or a profile.
func loadConfig(args []string, stdin *os.File, stderr io.Writer, lookupEnv func(string) (string, bool)) (config, error) {
	opts, profileName, err := daemonFlags(args, stderr)
	if err != nil {
		return config{}, err
	}

	if _, present := lookupEnv(tokenEnv); present {
		return config{}, clikit.ConfigWithHint(tokenEnv+" must not be set", credentialHint)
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
	if cfg.token, err = readCredential(stdin); err != nil {
		return config{}, err
	}
	return cfg, nil
}

// Require EOF before serving commands. Never prompt on a terminal or accept
// a redirected file that a command running as the same user could reopen.
func readCredential(stdin *os.File) (string, error) {
	info, err := stdin.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return "", clikit.ConfigWithHint("standard input must be a pipe", credentialHint)
	}
	// Allow one optional LF or CRLF and read one more byte to detect overflow.
	raw, err := io.ReadAll(io.LimitReader(stdin, maxCredentialBytes+3))
	closeErr := stdin.Close()
	if err != nil || closeErr != nil {
		return "", clikit.ConfigWithHint("cannot read the machine credential", credentialHint)
	}
	token := string(raw)
	if line, ok := strings.CutSuffix(token, "\n"); ok {
		token = strings.TrimSuffix(line, "\r")
	}
	prefix, ok := crypto.VerifyStructuredTokenCRC32(token)
	if !ok || !strings.HasPrefix(prefix, "mc_wk_") || len(token) > maxCredentialBytes {
		return "", clikit.ConfigWithHint("invalid machine credential", credentialHint)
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
		_, _ = fmt.Fprintf(stderr, "At startup, %s.\n", credentialHint)
		return config{}, "", err
	} else if err != nil {
		// The flag parser can quote the rejected value in its error.
		if strings.Contains(err.Error(), "mc_wk_") {
			return config{}, "", clikit.Usagef("invalid daemon option; see memohd --help")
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
			return nil, clikit.ConfigWithHint("remove stored credentials from all daemon profiles", credentialHint)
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

// checkServer returns the origin of the server. The credential is sent with
// every request, so only a server on this machine may be reached without TLS.
func checkServer(raw string) (string, error) {
	if raw == "" {
		return "", clikit.ConfigWithHint("no server configured", "set --server or "+serverEnv)
	}
	// The URL is left out of the errors: it may contain a password.
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", clikit.Configf("the server must be a full https:// URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" {
		return "", clikit.Configf("the server URL must have only a scheme, a host, and a port")
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return "", clikit.Configf("the server %s is not on this machine and requires https", u.Hostname())
	}
	host := strings.ToLower(u.Host)
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	return u.Scheme + "://" + host, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
	appName = "memohd"

	serverEnv    = "MEMOHD_SERVER"
	workspaceEnv = "MEMOHD_WORKSPACE"
	stateDirEnv  = "MEMOHD_STATE_DIR"
	profileEnv   = "MEMOHD_PROFILE"
	// tokenEnv is the only way besides the configuration file to supply the
	// credential: command-line arguments are visible to other local users.
	tokenEnv = "MEMOHD_TOKEN" // #nosec G101 -- environment variable name, not secret material.

	// workspaceKey and stateDirKey are the keys in the extra settings of a
	// profile.
	workspaceKey = "workspace"
	stateDirKey  = "state_dir"
)

// config is the validated configuration of one run.
type config struct {
	fileRoot, workdir, profilePath       string
	server                               string
	workspaceID                          string
	token                                string
	stateDir                             string
	maxOutputBytes, maxStoredOutputBytes int64
	outputRetention                      time.Duration
}

// loadConfig resolves every setting from its flag, then its environment
// variable, then the profile in the configuration file.
func loadConfig(args []string, stderr io.Writer, getenv func(string) string) (config, error) {
	opts, profileName, err := daemonFlags(args, stderr)
	if err != nil {
		return config{}, err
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
		fileRoot: opts.fileRoot, workdir: opts.workdir, profilePath: file.Path,
		maxOutputBytes: opts.maxOutputBytes, maxStoredOutputBytes: opts.maxStoredOutputBytes, outputRetention: opts.outputRetention,
		workspaceID: clikit.ResolveSetting(opts.workspaceID, getenv(workspaceEnv), profile.Extra[workspaceKey], ""),
		token:       strings.TrimSpace(getenv(tokenEnv)),
		stateDir:    clikit.ResolveSetting(opts.stateDir, getenv(stateDirEnv), profile.Extra[stateDirKey], ""),
	}
	if cfg.server, err = checkServer(clikit.ResolveSetting(opts.server, getenv(serverEnv), profile.Server, "")); err != nil {
		return config{}, err
	}
	if cfg.workspaceID == "" {
		return config{}, clikit.ConfigWithHint("no Workspace configured", "set --workspace or "+workspaceEnv)
	}
	if cfg.token == "" && strings.TrimSpace(profile.Token) != "" {
		// GetIdentity already sends the token, so check its destination here.
		origin, err := checkServer(strings.TrimSpace(profile.Server))
		if err != nil || origin != cfg.server {
			return config{}, clikit.ConfigWithHint("the profile credential does not belong to this server", "select a matching profile or set "+tokenEnv)
		}
		cfg.token = strings.TrimSpace(profile.Token)
	}
	if cfg.token == "" {
		return config{}, clikit.ConfigWithHint("no credential configured", "set "+tokenEnv+" or the profile's token")
	}
	if cfg.stateDir == "" {
		configDir, err := os.UserConfigDir()
		if err != nil {
			return config{}, clikit.Configf("locate the config directory: %v", err)
		}
		cfg.stateDir = filepath.Join(configDir, appName)
	}
	return cfg, nil
}

func daemonFlags(args []string, stderr io.Writer) (config, string, error) {
	var opts config
	fs := flag.NewFlagSet(appName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.workdir, "workdir", "", "initial working directory for commands and files (does not enable file access)")
	fs.StringVar(&opts.fileRoot, "file-root", "", "enable file access within this directory (also the default workdir, does not sandbox commands)")
	fs.Int64Var(&opts.maxOutputBytes, "max-output-bytes", 0, "limit combined stdout and stderr per command, draining excess bytes (zero disables)")
	fs.Int64Var(&opts.maxStoredOutputBytes, "max-stored-output-bytes", 0, "limit all retained stdout and stderr in this state directory (zero disables)")
	fs.DurationVar(&opts.outputRetention, "output-retention", 0, "expire local stdout and stderr after result acknowledgement, e.g. 168h (zero keeps files)")
	fs.StringVar(&opts.server, "server", "", "server URL, https unless the server is on this machine ("+serverEnv+")")
	fs.StringVar(&opts.workspaceID, "workspace", "", "ID of the Workspace this machine serves ("+workspaceEnv+")")
	fs.StringVar(&opts.stateDir, "state-dir", "", "directory of the local terminal records ("+stateDirEnv+"; default: the user config directory)")
	profileName := fs.String("profile", "", "profile in the configuration file ("+profileEnv+")")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintf(stderr, "Usage of %s:\n", appName)
		fs.SetOutput(stderr)
		fs.PrintDefaults()
		_, _ = fmt.Fprintf(stderr, "The credential is read from %s or from the profile's token.\nFor offline recovery of quarantined final events, run memohd quarantine --help.\n", tokenEnv)
		return config{}, "", err
	} else if err != nil {
		return config{}, "", clikit.Usagef("%v", err)
	}
	if opts.maxOutputBytes < 0 || opts.maxStoredOutputBytes < 0 || opts.outputRetention < 0 {
		return config{}, "", clikit.Usagef("output limits and retention cannot be negative")
	}
	if fs.NArg() > 0 {
		return config{}, "", clikit.Usagef("unexpected argument %q", fs.Arg(0))
	}
	return opts, *profileName, nil
}

// loadProfile returns the selected profile, or an empty one if none was
// selected and the default one does not exist.
func loadProfile(name string, file *clikit.Store) (*clikit.Profile, error) {
	stored, err := file.Load()
	if err != nil {
		return nil, err
	}
	profile, ok := stored.LookupProfile(name)
	if !ok {
		if name != "" {
			return nil, clikit.Configf("profile %q is not in %s", name, file)
		}
		return &clikit.Profile{}, nil
	}
	if profile.Token != "" {
		if err := checkPrivate(file.Path); err != nil {
			return nil, err
		}
	}
	return profile, nil
}

// checkPrivate refuses a file with a credential that other users can read.
// Windows has no permission bits to check.
func checkPrivate(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return clikit.Configf("check %s: %v", path, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return clikit.ConfigWithHint(path+" contains a credential and is accessible to other users", "run chmod 600 on it")
	}
	return nil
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

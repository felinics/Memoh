package cliapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"slices"
	"strings"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

const (
	setupCommand  = "setup"
	unpairCommand = "unpair"
	setupHint     = "paste one enrollment code at the hidden terminal prompt or pipe it on stdin"
	setupUsage    = "Usage: memoh setup --server <api-origin> [--scope user|tenant] [--name <name>] [--connector <connector-origin>] [--workdir <project>] [--no-files]\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	unpairUsage   = "Usage: memoh unpair --server <connector-origin> (--workspace <id> | --pending)\nRemoves the local registration and credential. Revoke it on the server separately."
)

type pairing struct {
	scope                                       workspacev1.WorkspaceOwnerScope
	server, connector, name, workspace, workdir string
	noFiles, pending                            bool
}

// Stored credentials require TLS, except for a local development server.
func pairingOrigin(raw string) (string, error) {
	origin, err := checkServer(raw)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(origin, "https://") && !service.LocalOrigin(origin) {
		return "", vault.ErrInvalid
	}
	return origin, nil
}

func containsSecretArg(args []string) bool {
	for _, arg := range args {
		if strings.Contains(arg, "mc_enr_") || strings.Contains(arg, "mc_wk_") {
			return true
		}
	}
	return false
}

// Neither a profile nor an exchange response can change the origin at which
// the saved credential may be used. Split installations specify both origins.
func parsePairing(action string, args []string) (pairing, error) {
	if containsSecretArg(args) {
		return pairing{}, vault.ErrInvalid
	}
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var p pairing
	var scope string
	option := func(name string, dst *string) {
		fs.Func(name, "", func(value string) error {
			if value == "" || *dst != "" {
				return vault.ErrInvalid
			}
			*dst = value
			return nil
		})
	}
	option("server", &p.server)
	if action == setupCommand {
		option("connector", &p.connector)
		option("name", &p.name)
		option("scope", &scope)
		option("workdir", &p.workdir)
		fs.BoolVar(&p.noFiles, "no-files", false, "")
	} else {
		option("workspace", &p.workspace)
		fs.BoolVar(&p.pending, "pending", false, "")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return pairing{}, vault.ErrInvalid
	}
	var err error
	p.server, err = pairingOrigin(p.server)
	if err != nil {
		return pairing{}, vault.ErrInvalid
	}
	if action == unpairCommand {
		if p.pending == (p.workspace != "") {
			return pairing{}, vault.ErrInvalid
		}
		p.connector = p.server
		return p, nil
	}
	return p.setupOptions(scope)
}

func (p pairing) setupOptions(scope string) (pairing, error) {
	switch scope {
	case "", "user":
		p.scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	case "tenant":
		p.scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	default:
		return pairing{}, vault.ErrInvalid
	}
	if p.connector == "" {
		p.connector = p.server
	}
	var err error
	p.connector, err = pairingOrigin(p.connector)
	if err != nil || strings.HasPrefix(p.server, "https://") && !strings.HasPrefix(p.connector, "https://") {
		return pairing{}, vault.ErrInvalid
	}
	p.name, err = machineName(p.name, os.Hostname)
	return p, err
}

func runPairing(action string, args []string, stdin *os.File, stdout, stderr io.Writer) int {
	usage := setupUsage
	if action == unpairCommand {
		usage = unpairUsage
	}
	if len(args) == 1 && (slices.Contains(args, "--help") || slices.Contains(args, "-h")) {
		_, _ = fmt.Fprintln(stderr, usage)
		return clikit.ExitOK
	}
	p, err := parsePairing(action, args)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, usage)
		return clikit.ExitUsage
	}
	if !clientcmd.CleanEnvironment() {
		_, _ = fmt.Fprintln(stderr, "memoh: unset tool and credential variables before pairing")
		return clikit.ExitConfig
	}
	if !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: pair machines from your unelevated user account")
		return clikit.ExitConfig
	}
	native := installedExecutable()
	if native == "" {
		return refuseInstallation(stderr)
	}
	ctx, stop := daemonContext()
	defer stop()
	var installMeta *selfupdate.Installation
	if action == setupCommand {
		autoUpdate := os.Getenv(selfupdate.NoAutoUpdateEnv) != "1"
		discovered, discErr := discoverInstallationFunc("", native, autoUpdate)
		if discErr != nil {
			return daemonFailure(stderr, discErr)
		}
		installMeta = &discovered
	}
	return p.run(ctx, action, native, installMeta, stdin, stdout, stderr)
}

func (p pairing) run(ctx context.Context, action, native string, installMeta *selfupdate.Installation, stdin *os.File, stdout, stderr io.Writer) int {
	i, err := localInstallation(native)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	defer i.close()
	i.installMeta = installMeta
	if action == unpairCommand {
		err = i.unpair(ctx, p)
	} else {
		err = i.setupWithReader(ctx, p, stdin, stdout, stderr)
	}
	if err != nil {
		if exitErr, ok := errors.AsType[*clikit.ExitError](err); ok {
			_, _ = fmt.Fprintln(stderr, "memoh:", exitErr.Error())
			return exitErr.Code
		}
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

func (i *installation) setupWithReader(ctx context.Context, p pairing, stdin *os.File, out, stderr io.Writer) error {
	previous, exists, err := i.read()
	if err != nil {
		return err
	}
	if exists {
		return i.reuse(ctx, previous, p, out)
	}
	dir, err := projectDir(p.workdir)
	if err != nil {
		return err
	}
	r := registration{Server: p.server, Connector: p.connector, Workdir: dir, NoFiles: p.noFiles}
	plan, err := i.prepare(r)
	if err != nil {
		return err
	}
	if err = i.manage(plan, ctx, i.launcher, out); err != nil {
		return clikit.ConfigWithHint(err.Error(), "check the login service manager; the token has not been used")
	}
	if err = i.check(ctx); err != nil {
		return clikit.Configf("credential store unavailable; the token has not been used")
	}
	account, err := user.Current()
	if err != nil {
		return clikit.Configf("cannot identify the current user")
	}
	if p.scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
		_, _ = fmt.Fprintln(out, "Team workspace: active team members can use this machine.")
	}
	_, _ = fmt.Fprintf(out, "OS account: %s\nDirectory: %s\nFile access: %t. Shell commands run as this user and are not sandboxed.\n", account.Username, dir, !r.NoFiles)

	raw, readErr := readEnrollmentInput(stdin, stderr)
	code, parseErr := parseEnrollmentCode(raw)
	if readErr != nil || parseErr != nil {
		return &clikit.ExitError{Code: clikit.ExitDataErr, Err: errors.New(setupHint)}
	}
	return i.enroll(ctx, plan, r, p, code, out)
}

func (i *installation) setup(ctx context.Context, p pairing, code enrollmentCode, out io.Writer) error {
	previous, exists, err := i.read()
	if err != nil {
		return err
	}
	if exists {
		return i.reuse(ctx, previous, p, out)
	}
	dir, err := projectDir(p.workdir)
	if err != nil {
		return err
	}
	r := registration{Server: p.server, Connector: p.connector, Workdir: dir, NoFiles: p.noFiles}
	plan, err := i.prepare(r)
	if err != nil {
		return err
	}
	account, err := user.Current()
	if err != nil {
		return clikit.Configf("cannot identify the current user")
	}
	if p.scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
		_, _ = fmt.Fprintln(out, "Team workspace: active team members can use this machine.")
	}
	_, _ = fmt.Fprintf(out, "OS account: %s\nDirectory: %s\nFile access: %t. Shell commands run as this user and are not sandboxed.\n", account.Username, dir, !r.NoFiles)
	if err = i.manage(plan, ctx, i.launcher, out); err != nil {
		return clikit.ConfigWithHint(err.Error(), "check the login service manager; the token has not been used")
	}
	if err = i.check(ctx); err != nil {
		return clikit.Configf("credential store unavailable; the token has not been used")
	}
	return i.enroll(ctx, plan, r, p, code, out)
}

func uncertainExchange() error {
	return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: errors.New("exchange not confirmed; check Workspaces and revoke any issued credential before clearing the local attempt with memoh unpair --server <connector> --pending")}
}

func (i *installation) enroll(ctx context.Context, plan service.Command, r registration, p pairing, code enrollmentCode, out io.Writer) error {
	// Reserve before sending, so even process death cannot cause a second exchange.
	if err := i.write(r); err != nil {
		return err
	}
	id, credential, err := code.redeem(ctx, newPairingClient(r.Server, newTransport), p.name, p.scope)
	if err != nil {
		if errors.Is(err, errEnrollmentRefused) && i.valid() && i.root.Remove(registrationFile) == nil {
			return err
		}
		return uncertainExchange()
	}
	r.Workspace = id
	_, _ = fmt.Fprintf(out, "Workspace registered: %s\n", id)
	if err = i.write(r); err != nil {
		return clikit.Configf("registration could not be saved; check and revoke the issued machine credential")
	}
	target, err := vault.NewTarget(r.Connector, id)
	if err != nil || i.save(target, ctx, credential) != nil {
		return clikit.Configf("credential storage not confirmed; check and revoke the issued credential before unpairing")
	}
	if i.installMeta != nil {
		if err = i.writeInstallation(*i.installMeta); err != nil {
			return clikit.Configf("cannot save installation metadata")
		}
	}
	_, _ = fmt.Fprintln(out, "Credentials saved.")
	return i.activate(ctx, r, plan, registerCommand, out)
}

func (i *installation) reuse(ctx context.Context, previous registration, p pairing, out io.Writer) error {
	if previous.Workspace == "" {
		return uncertainExchange()
	}
	_, _ = fmt.Fprintf(out, "Already registered: %s (%s)\nDirectory: %s\nNo enrollment token was used.\n", previous.Workspace, previous.Connector, previous.Workdir)
	if p.server != previous.Server || p.connector != previous.Connector {
		return clikit.Configf("another destination is registered; unregister and unpair it before changing the target")
	}
	if p.workdir != "" {
		dir, e := projectDir(p.workdir)
		if e != nil || dir != previous.Workdir {
			return clikit.Configf("use daemon register --workdir to explicitly change the project")
		}
	}
	if p.noFiles != previous.NoFiles {
		return clikit.Configf("file access differs from the existing registration; no settings changed")
	}
	return i.resume(ctx, registerCommand, "", out)
}

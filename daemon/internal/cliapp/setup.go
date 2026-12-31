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
	setupCommand    = "setup"
	unpairCommand   = "unpair"
	setupHint       = "paste one enrollment code at the hidden terminal prompt or pipe it on stdin"
	setupUsageBase  = "Usage: memoh setup --server <api-origin> [--scope user|tenant] [--name <name>] [--connector <connector-origin>] [--workdir <project>]"
	setupUsageLinux = setupUsageBase + " [--foreground]\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	setupUsage      = setupUsageBase + "\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	unpairUsage     = "Usage: memoh unpair --server <connector-origin> (--workspace <id> | --pending)\nRemoves the local registration and credential. Revoke it on the server separately."
)

type pairing struct {
	scope                                       workspacev1.WorkspaceOwnerScope
	server, connector, name, workspace, workdir string
	pending, foreground                         bool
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
		if supportsForegroundSetup() {
			fs.BoolVar(&p.foreground, "foreground", false, "")
		}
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
	usage := setupUsageText()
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
	native, code := checkPairingEnvironment(action, stderr)
	if code != clikit.ExitOK {
		return code
	}
	ctx, stop := daemonContext()
	defer stop()
	var installMeta *selfupdate.Installation
	if action == setupCommand {
		discovered, metaErr := discoverSetupInstallation(native)
		if metaErr != nil {
			return commandFailure(stderr, "memoh setup", metaErr)
		}
		installMeta = &discovered
	}
	return p.run(ctx, action, native, installMeta, stdin, stdout, stderr)
}

func setupUsageText() string {
	if supportsForegroundSetup() {
		return setupUsageLinux
	}
	return setupUsage
}

func checkPairingEnvironment(action string, stderr io.Writer) (string, int) {
	if !clientcmd.CleanEnvironment() {
		_, _ = fmt.Fprintln(stderr, "memoh: unset tool and credential variables before pairing")
		return "", clikit.ExitConfig
	}
	if !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: pair machines from your unelevated user account")
		return "", clikit.ExitConfig
	}
	if homeErr := ensureMachineHome(); homeErr != nil {
		return "", commandFailure(stderr, "memoh "+action, homeErr)
	}
	native := installedExecutable()
	if native == "" {
		return "", refuseInstallation(stderr)
	}
	return native, clikit.ExitOK
}

func discoverSetupInstallation(native string) (selfupdate.Installation, error) {
	autoUpdate := os.Getenv(selfupdate.NoAutoUpdateEnv) != "1"
	return discoverInstallationFunc("", native, autoUpdate)
}

func (p pairing) run(ctx context.Context, action, native string, installMeta *selfupdate.Installation, stdin *os.File, stdout, stderr io.Writer) int {
	i, err := localInstallation(native)
	if err != nil {
		return commandFailure(stderr, "memoh "+action, err)
	}
	defer i.close()
	i.installMeta = installMeta
	if action == unpairCommand {
		err = i.unpair(ctx, p)
	} else {
		err = i.setup(ctx, p, stdin, stdout, stderr)
	}
	if err != nil {
		return commandFailure(stderr, "memoh "+action, err)
	}
	return clikit.ExitOK
}

func (i *installation) setup(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) error {
	previous, exists, err := i.read()
	if err != nil {
		return err
	}
	if exists {
		return i.reuse(ctx, previous, p, out, diagnostics)
	}
	dir, err := projectDir(p.workdir)
	if err != nil {
		return err
	}
	r := registration{Server: p.server, Connector: p.connector, Workdir: dir}
	plan, err := i.prepare(r)
	if err != nil {
		return err
	}
	account, err := user.Current()
	if err != nil {
		return clikit.Configf("cannot identify the current user")
	}
	card := setupCard{dir: dir, account: account.Username, team: p.scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT}
	card.warn(diagnostics)
	mode := hostingModeSystemd
	if i.hosting.nonSystemd {
		mode, err = i.selectSetupHostingMode(ctx, plan, p.foreground)
		if err != nil {
			return err
		}
	} else {
		if err = checkNoActiveUpdate(i.root); err != nil {
			return clikit.ConfigWithHint(err.Error(), "your setup code was not used. Resolve the pending update before running setup.")
		}
		if err = i.manage(plan, ctx, i.launcher, io.Discard); err != nil {
			return clikit.ConfigWithHint(err.Error(), "your setup code was not used. Check the login service and try again.")
		}
	}
	if err = i.check(ctx); err != nil {
		return clikit.ConfigWithHint("credential store unavailable", credentialUnavailableHint())
	}
	raw, readErr := readEnrollmentInput(stdin, diagnostics)
	code, parseErr := parseEnrollmentCode(raw)
	if readErr != nil || parseErr != nil {
		return &clikit.ExitError{Code: clikit.ExitDataErr, Err: errors.New(setupHint)}
	}
	return i.enroll(ctx, mode, plan, r, p, code, card, out, diagnostics)
}

func (i *installation) uncertainExchange(r registration, cause error) error {
	msg := "registration was not confirmed. Do not repeat the setup command."
	code := clikit.ExitUnavailable
	if pe, ok := errors.AsType[*pairingExchangeError](cause); ok {
		if tag := pe.failure.tag(); tag != "" {
			msg = fmt.Sprintf("registration was not confirmed %s. Do not repeat the setup command.", tag)
		}
		if pe.code != 0 {
			code = pe.code
		}
	}
	return &clikit.ExitError{Code: code, Err: clikit.ConfigWithHint(
		msg,
		fmt.Sprintf("check Settings > Workspaces on %s and revoke any credential issued for this attempt.\n"+
			"Only then clear the pending registration:\n  %s unpair --server '%s' --pending", r.Server, i.launcherCommand(), r.Connector),
	)}
}

func (i *installation) enroll(ctx context.Context, mode hostingMode, plan service.Command, r registration, p pairing, code enrollmentCode, card setupCard, out, diagnostics io.Writer) error {
	// Reserve before sending, so even process death cannot cause a second exchange.
	if err := i.write(r); err != nil {
		return err
	}
	receipt, err := code.redeem(ctx, newPairingClient(r.Server, newTransport), p.name, p.scope)
	if err != nil {
		if errors.Is(err, errEnrollmentRefused) && i.valid() && i.root.Remove(registrationFile) == nil {
			return err
		}
		return i.uncertainExchange(r, err)
	}
	r.Workspace = receipt.GetWorkspaceId()
	if err = i.write(r); err != nil {
		return clikit.Configf("could not save the registration. In Settings > Workspaces, revoke the credential for %s before trying again.", r.Workspace)
	}
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil || i.save(target, ctx, receipt.GetCredentialToken()) != nil {
		return clikit.Configf("could not confirm that credentials were saved. In Settings > Workspaces, revoke the credential for %s before unpairing.", r.Workspace)
	}
	if i.installMeta != nil {
		if err = i.writeInstallation(*i.installMeta); err != nil {
			return clikit.ConfigWithHint("cannot save installation metadata", "your registration and credentials are saved. Fix the installation, then run memoh daemon register.")
		}
	}
	card.name = workspaceLabel(receipt.GetWorkspaceName(), r.Workspace)
	card.mode = mode
	if mode == hostingModeDetached {
		card.updatePolicy = effectiveDetachedUpdatePolicy(i.root, os.LookupEnv)
	}
	return i.activateEnrolled(ctx, mode, plan, r, target, card, out, diagnostics)
}

func (i *installation) activateEnrolled(ctx context.Context, mode hostingMode, plan service.Command, r registration, target vault.Target, card setupCard, out, diagnostics io.Writer) error {
	if i.hosting.nonSystemd && mode == hostingModeForeground {
		return i.activateSetupForeground(ctx, r, target, card, out, diagnostics)
	}
	var err error
	if i.hosting.nonSystemd && mode == hostingModeDetached {
		card.online, err = i.startAndConfirm(ctx, r, func() error {
			return i.launchDetached(ctx, r)
		})
		if err != nil {
			return err
		}
		card.print(out)
		return nil
	}
	card.online, err = i.startAndConfirm(ctx, r, func() error {
		if actErr := i.activate(ctx, r, plan, registerCommand); actErr != nil {
			return actErr
		}
		if i.hosting.nonSystemd {
			return i.writeSystemdHosting(r)
		}
		return nil
	})
	if err != nil {
		return err
	}
	card.print(out)
	return nil
}

func (i *installation) activateSetupForeground(ctx context.Context, r registration, target vault.Target, card setupCard, out, diagnostics io.Writer) error {
	token, err := i.load(target, ctx)
	if err != nil {
		return clikit.Configf("could not read back saved credentials for foreground startup")
	}
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), r.Workspace)
	if err != nil {
		return err
	}
	cfg := config{
		server:      r.Connector,
		workspaceID: r.Workspace,
		workdir:     r.Workdir,
		fileRoot:    r.Workdir,
		stateDir:    wsDir,
		token:       token,
	}
	card.printForegroundNotice(out)
	return i.startForegroundInstance(ctx, r, cfg, diagnostics, os.LookupEnv)
}

func (i *installation) reuse(ctx context.Context, previous registration, p pairing, out, diagnostics io.Writer) error {
	if previous.Workspace == "" {
		if previous.legacyNoFilesDisabled {
			return i.legacyNoFilesError(previous)
		}
		return i.uncertainExchange(previous, nil)
	}
	_, _ = fmt.Fprintln(out, "This device is already registered. Your new setup code was not used.")
	if previous.legacyNoFilesDisabled {
		previous.printDetails(out)
		return i.legacyNoFilesError(previous)
	}
	if err := i.checkExisting(previous, p); err != nil {
		previous.printDetails(out)
		return err
	}
	if i.hosting.nonSystemd && p.foreground {
		return i.reuseForeground(ctx, previous, out, diagnostics)
	}
	if i.hosting.nonSystemd {
		return i.linuxResumeFromReuse(ctx, previous, out)
	}
	return i.resume(ctx, registerCommand, "", out)
}

func (i *installation) reuseForeground(ctx context.Context, previous registration, out, diagnostics io.Writer) error {
	if _, err := i.prepare(previous); err != nil {
		return err
	}
	target, err := vault.NewTarget(previous.Connector, previous.Workspace)
	if err != nil {
		return clikit.Configf("missing workspace identity")
	}
	token, err := i.load(target, ctx)
	if err != nil {
		fallback := clikit.Configf("cannot load the saved credential; check the local store and server registration before pairing again")
		return credentialLoadError(err, i.launcherCommand(), &previous, fallback)
	}
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), previous.Workspace)
	if err != nil {
		return err
	}
	cfg := config{
		server:      previous.Connector,
		workspaceID: previous.Workspace,
		workdir:     previous.Workdir,
		fileRoot:    previous.Workdir,
		stateDir:    wsDir,
		token:       token,
	}
	previous.printDetails(out)
	_, _ = fmt.Fprintln(out, "Starting in foreground mode (auto-start disabled, manual updates).")
	return i.runForegroundWithSavedConfig(ctx, previous, cfg, diagnostics, os.LookupEnv)
}

func (i *installation) checkExisting(previous registration, p pairing) error {
	if p.server != previous.Server {
		return clikit.ConfigWithHint("cannot switch to "+p.server+" automatically. The current workspace was not changed.", i.switchHint(previous))
	}
	if p.connector != previous.Connector {
		return clikit.ConfigWithHint("cannot switch to connector "+p.connector+" automatically. The current workspace was not changed.", i.switchHint(previous))
	}
	if p.workdir != "" {
		dir, e := projectDir(p.workdir)
		if e != nil || dir != previous.Workdir {
			return clikit.ConfigWithHint("this setup command targets a different folder. The current workspace was not changed.",
				"to change folders, first run memoh daemon unregister, then memoh daemon register --workdir <folder>.")
		}
	}
	return nil
}

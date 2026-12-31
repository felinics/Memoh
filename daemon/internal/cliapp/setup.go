package cliapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	setupCommand    = "setup"
	unpairCommand   = "unpair"
	setupHint       = "paste one enrollment code at the hidden terminal prompt or pipe it on stdin"
	setupUsageBase  = "Usage: memoh setup --server <api-origin> [--scope user|tenant] [--name <name>] [--connector <connector-origin>] [--workdir <project>]"
	setupResumeLine = "       memoh setup --resume-replacement <workspace-id>"
	setupUsageLinux = setupUsageBase + " [--foreground]\n" + setupResumeLine + "\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	setupUsage      = setupUsageBase + "\n" + setupResumeLine + "\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	unpairUsage     = "Usage: memoh unpair --server <connector-origin> (--workspace <id> | --pending)\nRemoves the local registration and credential. Revoke it on the server separately."
)

type pairing struct {
	scope                                                          workspacev1.WorkspaceOwnerScope
	server, connector, name, workspace, workdir, resumeReplacement string
	pending, foreground                                            bool
}

// setupMachineOutcome captures the non-secret machine-phase setup result used
// to gate post-setup personal sign-in and workspace binding after lock G is released.
type setupMachineOutcome struct {
	server                string
	connector             string
	workspaceID           string
	tenantID              string
	ownerScope            workspacev1.WorkspaceOwnerScope
	machineOnline         bool
	wasReplacement        bool
	wasResumeReplacement  bool
	wasForeground         bool
	stagedCleanupComplete bool
	serviceDir            string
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
	p, scope, err := parsePairingFlags(action, args)
	if err != nil {
		return pairing{}, vault.ErrInvalid
	}
	if action == setupCommand && p.resumeReplacement != "" {
		return p.resumeReplacementOptions(scope)
	}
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

func parsePairingFlags(action string, args []string) (pairing, string, error) {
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
		option("resume-replacement", &p.resumeReplacement)
		if supportsForegroundSetup() {
			fs.BoolVar(&p.foreground, "foreground", false, "")
		}
	} else {
		option("workspace", &p.workspace)
		fs.BoolVar(&p.pending, "pending", false, "")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return pairing{}, "", vault.ErrInvalid
	}
	return p, scope, nil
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

func (p pairing) resumeReplacementOptions(scope string) (pairing, error) {
	if p.server != "" || p.connector != "" || p.name != "" || scope != "" || p.workdir != "" || p.foreground {
		return pairing{}, vault.ErrInvalid
	}
	wsID, err := wspub.ParseWorkspaceID(p.resumeReplacement)
	if err != nil || wsID.String() != p.resumeReplacement {
		return pairing{}, vault.ErrInvalid
	}
	return p, nil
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
	if homeErr := checkMachineHome(); homeErr != nil {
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
		if err = i.unpair(ctx, p); err != nil {
			return commandFailure(stderr, "memoh "+action, err)
		}
		return clikit.ExitOK
	}
	outcome, err := i.setupMachine(ctx, p, stdin, stdout, stderr)
	if err != nil {
		return commandFailure(stderr, "memoh "+action, err)
	}
	// Release registration lock G before entering personal owner guidance.
	i.close()
	return runPostSetupOwnerGuidance(ctx, outcome, stdout, stderr, defaultSetupOwnerGuidanceDeps())
}

func (i *installation) setup(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) error {
	_, err := i.setupMachine(ctx, p, stdin, out, diagnostics)
	return err
}

func (i *installation) setupMachine(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) (setupMachineOutcome, error) {
	return i.setupFlow(ctx, p, stdin, out, diagnostics)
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

func (i *installation) enroll(ctx context.Context, mode hostingMode, plan service.Command, r registration, p pairing, code enrollmentCode, card setupCard, out, diagnostics io.Writer) (setupMachineOutcome, error) {
	// Reserve before sending, so even process death cannot cause a second exchange.
	if err := i.write(r); err != nil {
		return setupMachineOutcome{}, err
	}
	receipt, err := code.redeem(ctx, newPairingClient(r.Server, newTransport), p.name, p.scope)
	if err != nil {
		if isConfirmedExchangeRefusal(err) && i.valid() && i.root.Remove(registrationFile) == nil {
			return setupMachineOutcome{}, err
		}
		return setupMachineOutcome{}, i.uncertainExchange(r, err)
	}
	if scope := receipt.GetOwnerScope(); scope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && scope != p.scope {
		return setupMachineOutcome{}, clikit.Configf("server returned an unexpected workspace scope for %s. In Settings > Workspaces, revoke that credential before trying again.", receipt.GetWorkspaceId())
	}
	r.Workspace = receipt.GetWorkspaceId()
	if err = i.write(r); err != nil {
		return setupMachineOutcome{}, clikit.Configf("could not save the registration. In Settings > Workspaces, revoke the credential for %s before trying again.", r.Workspace)
	}
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil || i.save(target, ctx, receipt.GetCredentialToken()) != nil {
		return setupMachineOutcome{}, clikit.Configf("could not confirm that credentials were saved. In Settings > Workspaces, revoke the credential for %s before unpairing.", r.Workspace)
	}
	if i.installMeta != nil {
		if err = i.writeInstallation(*i.installMeta); err != nil {
			return setupMachineOutcome{}, clikit.ConfigWithHint("cannot save installation metadata", "your registration and credentials are saved. Fix the installation, then run memoh daemon register.")
		}
	}
	card.name = workspaceLabel(receipt.GetWorkspaceName(), r.Workspace)
	card.mode = mode
	if mode == hostingModeDetached {
		card.updatePolicy = effectiveDetachedUpdatePolicy(i.root, os.LookupEnv)
	}
	online, wasForeground, err := i.activateEnrolled(ctx, mode, plan, r, target, card, out, diagnostics)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	return i.buildFreshMachineOutcome(r, receipt, online, wasForeground), nil
}

func (i *installation) buildFreshMachineOutcome(
	r registration,
	receipt *workspacev1.RedeemConnectTokenResponse,
	online, wasForeground bool,
) setupMachineOutcome {
	outcome := setupMachineOutcome{
		server:        r.Server,
		connector:     r.Connector,
		workspaceID:   r.Workspace,
		tenantID:      strings.TrimSpace(receipt.GetTenantId()),
		ownerScope:    receipt.GetOwnerScope(),
		machineOnline: online,
		wasForeground: wasForeground,
	}
	if !wasForeground && i.root != nil {
		outcome.stagedCleanupComplete = i.stagedCleanupComplete()
		outcome.serviceDir = i.root.Name()
	}
	return outcome
}

func (i *installation) activateEnrolled(ctx context.Context, mode hostingMode, plan service.Command, r registration, target vault.Target, card setupCard, out, diagnostics io.Writer) (bool, bool, error) {
	if i.hosting.nonSystemd && mode == hostingModeForeground {
		return false, true, i.activateSetupForeground(ctx, r, target, card, out, diagnostics)
	}
	var err error
	if i.hosting.nonSystemd && mode == hostingModeDetached {
		card.online, err = i.startAndConfirm(ctx, r, func() error {
			return i.launchDetached(ctx, r)
		})
		if err != nil {
			return false, false, err
		}
		card.print(out)
		return card.online, false, nil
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
		return false, false, err
	}
	card.print(out)
	return card.online, false, nil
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
		server:            r.Connector,
		apiServer:         r.Server,
		workspaceID:       r.Workspace,
		workdir:           r.Workdir,
		fileRoot:          r.Workdir,
		stateDir:          wsDir,
		serviceDir:        i.root.Name(),
		token:             token,
		savedRegistration: true,
	}
	card.printForegroundNotice(out)
	return i.startForegroundInstance(ctx, r, cfg, diagnostics, os.LookupEnv)
}

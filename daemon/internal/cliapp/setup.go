package cliapp

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	setupCommand          = "setup"
	unpairCommand         = "unpair"
	setupHint             = "paste one enrollment code at the hidden terminal prompt or pipe it on stdin"
	setupUsageBase        = "Usage: memoh setup --server <api-origin> [--scope user|tenant] [--name <name>] [--connector <connector-origin>] [--workdir <project>]"
	setupResumeLine       = "       memoh setup --resume-replacement <workspace-id>"
	setupResumeEnrollLine = "       memoh setup --resume-enrollment"
	setupUsageLinux       = setupUsageBase + " [--foreground]\n" + setupResumeLine + "\n" + setupResumeEnrollLine + "\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	setupUsage            = setupUsageBase + "\n" + setupResumeLine + "\n" + setupResumeEnrollLine + "\nUse this workspace name unless preset at issuance (default: system hostname).\n" + setupHint
	unpairUsage           = "Usage: memoh unpair --server <connector-origin> (--workspace <id> | --pending)\nRemoves the local registration and local workspace link binding. Your personal session and project files are kept."
)

type pairing struct {
	authorization                                                  *setupAuthorization
	explicitName                                                   string
	scope                                                          workspacev1.WorkspaceOwnerScope
	server, connector, name, workspace, workdir, resumeReplacement string
	pending, foreground, resumeEnrollment                          bool
}

// setupMachineOutcome captures the non-secret machine-phase setup result used
// to gate post-setup personal sign-in and workspace binding after lock G is released.
type setupMachineOutcome struct {
	expectedSessionID          string
	portal                     bool
	server                     string
	connector                  string
	workspaceID                string
	tenantID                   string
	ownerScope                 workspacev1.WorkspaceOwnerScope
	localReady                 bool
	wasReplacement             bool
	wasResumeReplacement       bool
	wasForeground              bool
	stagedCleanupComplete      bool
	serviceDir                 string
	replaceSessionWorkspaceID  string
	replaceSessionCredentialID string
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
	return slices.ContainsFunc(args, containsConfirmationSecret)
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
	if action == setupCommand && (p.resumeEnrollment || p.resumeReplacement != "") {
		return p.resumePairingOptions(scope)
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

func (p pairing) resumePairingOptions(scope string) (pairing, error) {
	if p.resumeEnrollment {
		if p.resumeReplacement != "" || p.server != "" || p.connector != "" || p.name != "" || scope != "" || p.workdir != "" || p.foreground {
			return pairing{}, vault.ErrInvalid
		}
		return p, nil
	}
	return p.resumeReplacementOptions(scope)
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
		fs.BoolVar(&p.resumeEnrollment, "resume-enrollment", false, "")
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
	case "", scopeUserValue:
		p.scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	case scopeTenantValue:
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
	p.explicitName = strings.TrimSpace(p.name)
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
	defer func() {
		if i != nil {
			i.close()
		}
	}()
	i.installMeta = installMeta
	if action == unpairCommand {
		if err = i.unpair(ctx, p); err != nil {
			return commandFailure(stderr, "memoh "+action, err)
		}
		return clikit.ExitOK
	}
	var outcome setupMachineOutcome
	i, outcome, err = i.setupMachineReopen(ctx, p, stdin, stdout, stderr)
	if err != nil {
		return commandFailure(stderr, "memoh "+action, err)
	}
	// The portal path owns the full handoff, including server confirmation.
	if outcome.portal || outcome.wasForeground {
		return clikit.ExitOK
	}
	if i != nil {
		i.close()
		i = nil
	}
	return runPostSetupOwnerGuidance(ctx, outcome, stdout, stderr, defaultSetupOwnerGuidanceDeps())
}

func (i *installation) setupMachineReopen(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) (*installation, setupMachineOutcome, error) {
	active, result, err := i.setupFlow(ctx, p, stdin, out, diagnostics)
	if active != nil && result.expectedSessionID == "" {
		result.expectedSessionID = active.confirmedSession
	}
	return active, result, err
}

func (i *installation) uncertainExchange(r registration, attemptID string, cause error) error {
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
	cmd := i.launcherCommand()
	hint := fmt.Sprintf(
		"Your non-secret enrollment attempt (%s) was saved locally without creating a duplicate registration.\n"+
			"Recover the receipt without a new code:\n  %s setup --resume-enrollment\n"+
			"Or clear the pending attempt after checking Settings > Workspaces on %s:\n  %s unpair --server '%s' --pending",
		displayValue(attemptID), cmd, r.Server, cmd, r.Connector,
	)
	return &clikit.ExitError{Code: code, Err: clikit.ConfigWithHint(
		msg,
		hint,
	)}
}

func (i *installation) enroll(ctx context.Context, mode hostingMode, plan service.Command, r registration, p pairing, code enrollmentCode, card setupCard, out, diagnostics io.Writer) (setupMachineOutcome, error) {
	attemptID := newAttemptID()
	if err := i.persistPendingEnrollmentAttempt(attemptID, mode, r, p.scope); err != nil {
		return setupMachineOutcome{}, err
	}
	receipt, err := code.redeem(ctx, newPairingClient(r.Server, newTransport), p.name, p.scope, attemptID, p.authorization.teamID)
	if err != nil {
		if isConfirmedExchangeRefusal(err) && i.valid() && i.removePendingEnrollment() == nil {
			return setupMachineOutcome{}, err
		}
		return setupMachineOutcome{}, i.uncertainExchange(r, attemptID, err)
	}
	if scope := receipt.GetOwnerScope(); scope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && scope != p.scope {
		return setupMachineOutcome{}, clikit.Configf("server returned an unexpected workspace scope for %s. Inspect Settings > Workspaces before trying again.", receipt.GetWorkspaceId())
	}
	gotScope := receipt.GetOwnerScope()
	if gotScope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED {
		gotScope = p.scope
	}
	r.Workspace = receipt.GetWorkspaceId()
	r.TenantID = strings.TrimSpace(receipt.GetTenantId())
	r.OwnerScope = scopeString(gotScope)
	return i.finalizeEnrolledRegistration(ctx, mode, plan, r, receipt.GetWorkspaceName(), gotScope, card, false, out, diagnostics)
}

func (i *installation) persistPendingEnrollmentAttempt(attemptID string, mode hostingMode, r registration, scope workspacev1.WorkspaceOwnerScope) error {
	hostingName := string(mode)
	if !i.hosting.nonSystemd {
		hostingName = platformDefaultHostingMode()
	}
	return i.writePendingEnrollment(pendingEnrollmentRecord{
		Schema:          pendingEnrollmentSchema,
		AttemptID:       attemptID,
		ServerOrigin:    r.Server,
		ConnectorOrigin: r.Connector,
		OwnerScope:      scopeString(scope),
		Workdir:         r.Workdir,
		Hosting:         hostingName,
	})
}

func (i *installation) finalizeEnrolledRegistration(
	ctx context.Context,
	mode hostingMode,
	plan service.Command,
	r registration,
	wsName string,
	gotScope workspacev1.WorkspaceOwnerScope,
	card setupCard,
	requireLocalReady bool,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	if err := i.write(r); err != nil {
		return setupMachineOutcome{}, clikit.Configf("could not save the registration for %s. Run '%s setup --resume-enrollment' after checking disk permissions.", r.Workspace, i.launcherCommand())
	}
	// If an owner-only daemon currently holds owner.lock, hand it off cleanly
	// before activating the formal workspace daemon so O lock takeover succeeds.
	if handoffErr := handoffOwnerOnlyDaemon(ctx, i.root.Name()); handoffErr != nil {
		return setupMachineOutcome{}, clikit.ConfigWithHint(
			handoffErr.Error(),
			fmt.Sprintf("Your registration for %s is saved. Stop the owner-only daemon and retry '%s setup --resume-enrollment' or '%s daemon register'.", r.Workspace, i.launcherCommand(), i.launcherCommand()),
		)
	}
	if i.installMeta != nil {
		if err := i.writeInstallation(*i.installMeta); err != nil {
			return setupMachineOutcome{}, clikit.ConfigWithHint("cannot save installation metadata", "your registration is saved. Fix the installation, then run memoh daemon register.")
		}
	}
	card.name = workspaceLabel(wsName, r.Workspace)
	card.workspaceID = r.Workspace
	card.tenantID = r.TenantID
	card.mode = mode
	if mode == hostingModeDetached {
		card.updatePolicy = effectiveDetachedUpdatePolicy(i.root, os.LookupEnv)
	}
	localReady, wasForeground, err := i.activateEnrolled(ctx, mode, plan, r, card, requireLocalReady, out, diagnostics)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	// For background/systemd/detached modes, remove pending_enrollment.json only
	// after registration is durably written and activation/takeover succeeded.
	// Foreground mode clears pending_enrollment.json inside its local-ready
	// callback before closing local.root and releasing G.
	if !wasForeground {
		if rmErr := i.removePendingEnrollment(); rmErr != nil {
			return setupMachineOutcome{}, rmErr
		}
	}
	return i.buildFreshMachineOutcome(r, gotScope, localReady, wasForeground), nil
}

func (i *installation) buildFreshMachineOutcome(
	r registration,
	scope workspacev1.WorkspaceOwnerScope,
	localReady, wasForeground bool,
) setupMachineOutcome {
	outcome := setupMachineOutcome{
		server:        r.Server,
		connector:     r.Connector,
		workspaceID:   r.Workspace,
		tenantID:      r.TenantID,
		ownerScope:    scope,
		localReady:    localReady,
		wasForeground: wasForeground,
	}
	if !wasForeground && i.root != nil {
		outcome.stagedCleanupComplete = i.stagedCleanupComplete()
		outcome.serviceDir = i.root.Name()
	}
	return outcome
}

func (i *installation) activateEnrolled(ctx context.Context, mode hostingMode, plan service.Command, r registration, card setupCard, requireLocalReady bool, out, diagnostics io.Writer) (bool, bool, error) {
	if i.hosting.nonSystemd && mode == hostingModeForeground {
		return false, true, i.activateSetupForeground(ctx, r, card, out, diagnostics)
	}
	var err error
	if i.hosting.nonSystemd && mode == hostingModeDetached {
		card.localReady, err = i.startAndConfirmWithRequirement(ctx, r, requireLocalReady, func() error {
			return i.launchDetached(ctx, r)
		})
		if err != nil {
			return false, false, err
		}
		card.print(out)
		return card.localReady, false, nil
	}
	card.localReady, err = i.startAndConfirmWithRequirement(ctx, r, requireLocalReady, func() error {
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
	return card.localReady, false, nil
}

func (i *installation) activateSetupForeground(ctx context.Context, r registration, card setupCard, out, diagnostics io.Writer) error {
	outcome := i.buildFreshMachineOutcome(r, parseScopeValue(r.OwnerScope), false, true)
	return i.activateForegroundWithOutcome(ctx, r, card, outcome, out, diagnostics)
}

func (i *installation) activateForegroundWithOutcome(ctx context.Context, r registration, card setupCard, outcome setupMachineOutcome, out, diagnostics io.Writer) error {
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), r.Workspace)
	if err != nil {
		return err
	}
	cfg := config{
		server:            r.Connector,
		apiServer:         r.Server,
		workspaceID:       r.Workspace,
		tenantID:          r.TenantID,
		ownerScope:        r.OwnerScope,
		workdir:           r.Workdir,
		fileRoot:          r.Workdir,
		stateDir:          wsDir,
		serviceDir:        i.root.Name(),
		savedRegistration: true,
	}
	card.printForegroundNotice(out)
	if i.confirmedSession != "" {
		// Only the returned result skips binding. The worker needs the target
		// now, including any confirmed replacement IDs, while IPC is live.
		outcome.wasForeground = false
		outcome.serviceDir = cfg.serviceDir
		outcome.expectedSessionID = i.confirmedSession
		return i.bindAndRunForeground(ctx, r, cfg, outcome, out, diagnostics)
	}
	return i.startForegroundInstance(ctx, r, cfg, diagnostics, os.LookupEnv)
}

// The legacy protocol binds through the daemon's owner IPC. A foreground
// process must start that endpoint and join its binding worker on shutdown.
func (i *installation) bindAndRunForeground(ctx context.Context, r registration, cfg config, outcome setupMachineOutcome, out, diag io.Writer) error {
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan int, 1)
	go func() {
		code := runPostSetupOwnerGuidance(run, outcome, out, diag, defaultSetupOwnerGuidanceDeps())
		if code != clikit.ExitOK {
			stop()
		}
		done <- code
	}()
	err := i.startForegroundInstance(run, r, cfg, diag, os.LookupEnv)
	stop()
	code := <-done
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	if code != clikit.ExitOK {
		return &clikit.ExitError{Code: code, Err: errors.New("foreground workspace binding not confirmed")}
	}
	return nil
}

// resumeEnrollmentSetup recovers an interrupted fresh or replacement enrollment
// attempt via authenticated GetWorkspaceEnrollmentReceipt without re-POSTing
// the one-time enrollment code.
func (i *installation) resumeEnrollmentSetup(
	ctx context.Context,
	stdin *os.File,
	out, diagnostics io.Writer,
) (*installation, setupMachineOutcome, error) {
	if isPipeStdin(stdin) {
		return i, setupMachineOutcome{}, clikit.Usagef("cannot pass an enrollment code on stdin with --resume-enrollment")
	}
	if !i.valid() {
		return i, setupMachineOutcome{}, clikit.Configf("unsafe registration lock")
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return i, setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), "Resolve the pending update before resuming enrollment.")
	}

	pending, hasPending, err := i.readPendingEnrollment()
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	staged, hasStaged, err := i.readReplacement()
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	if hasStaged && staged.AttemptID != "" && !staged.ReceiptConfirmed {
		return i.resumeReplacementEnrollmentAttempt(ctx, staged, stdin, out, diagnostics)
	}
	if !hasPending {
		return i, setupMachineOutcome{}, i.missingPendingEnrollmentError()
	}
	outcome, recErr := i.completeRecoveredEnrollment(ctx, pending, out, diagnostics)
	return i, outcome, recErr
}

func (i *installation) missingPendingEnrollmentError() error {
	if reg, hasReg, regErr := i.read(); regErr == nil && hasReg && reg.Workspace == "" {
		return clikit.ConfigWithHint(
			"cannot automatically recover legacy pending registration without an enrollment attempt ID",
			fmt.Sprintf("Inspect Settings > Workspaces and clear it with:\n  %s unpair --server '%s' --pending", i.launcherCommand(), reg.Connector),
		)
	}
	return clikit.Configf("no pending enrollment attempt found to resume")
}

func (i *installation) completeRecoveredEnrollment(
	ctx context.Context,
	pending pendingEnrollmentRecord,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	reqScope := parseScopeValue(pending.OwnerScope)
	r, wsName, err := i.resolveRecoveredEnrollmentRegistration(ctx, pending, reqScope)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	plan, err := i.prepare(r)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	reqMode, err := resolveResumeHostingMode(pending.Hosting, i.hosting.nonSystemd)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	card, err := newSetupCard(r.Workdir, reqScope)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	return i.finalizeEnrolledRegistration(ctx, reqMode, plan, r, wsName, reqScope, card, true, out, diagnostics)
}

// resolveRecoveredEnrollmentRegistration reuses an already-persisted matching
// registration.json (e.g. after a previous --resume-enrollment handed off the
// owner-only daemon and timed out waiting for formal workspace takeover) without
// requiring the owner-only daemon to run again, or otherwise fetches the receipt
// via the running owner daemon.
func (i *installation) resolveRecoveredEnrollmentRegistration(
	ctx context.Context,
	pending pendingEnrollmentRecord,
	reqScope workspacev1.WorkspaceOwnerScope,
) (registration, string, error) {
	existing, hasReg, readErr := i.read()
	if readErr != nil {
		return registration{}, "", readErr
	}
	if hasReg && existing.Workspace != "" {
		if !registrationMatchesPendingEnrollment(existing, pending) {
			return registration{}, "", clikit.Configf("existing local registration does not match the pending enrollment attempt")
		}
		return existing, existing.Workspace, nil
	}
	receipt, err := i.fetchEnrollmentReceiptViaOwner(ctx, pending.ServerOrigin, pending.AttemptID)
	if err != nil {
		return registration{}, "", err
	}
	if receipt.AttemptID != pending.AttemptID || receipt.AccessRevision != 0 {
		return registration{}, "", clikit.Configf("enrollment receipt is no longer eligible for automatic recovery")
	}
	if receipt.OwnerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && receipt.OwnerScope != reqScope {
		return registration{}, "", clikit.Configf("recovered enrollment scope does not match the pending attempt")
	}
	r := registration{
		Server:     pending.ServerOrigin,
		Connector:  pending.ConnectorOrigin,
		Workspace:  receipt.WorkspaceID,
		Workdir:    pending.Workdir,
		TenantID:   receipt.TenantID,
		OwnerScope: scopeString(reqScope),
	}
	return r, receipt.WorkspaceName, nil
}

func registrationMatchesPendingEnrollment(r registration, pending pendingEnrollmentRecord) bool {
	if r.legacyNoFilesDisabled || strings.TrimSpace(r.Workspace) == "" {
		return false
	}
	if !sameNormalizedOrigin(r.Server, pending.ServerOrigin) ||
		!sameNormalizedOrigin(r.Connector, pending.ConnectorOrigin) ||
		filepath.Clean(r.Workdir) != filepath.Clean(pending.Workdir) {
		return false
	}
	if r.OwnerScope != "" && pending.OwnerScope != "" && !strings.EqualFold(r.OwnerScope, pending.OwnerScope) {
		return false
	}
	return true
}

func (i *installation) fetchEnrollmentReceiptViaOwner(ctx context.Context, serverOrigin, attemptID string) (memohcli.EnrollmentReceiptResult, error) {
	serviceDir := i.root.Name()
	client := owneripc.NewClient(owneripc.ClientConfig{ServiceDir: serviceDir})
	receipt, err := memohcli.FetchEnrollmentReceipt(ctx, memohcli.EnrollmentReceiptOptions{
		Provider:   client,
		Server:     serverOrigin,
		AttemptID:  attemptID,
		HTTPClient: newSetupOwnerHTTPClient(serverOrigin),
		AppName:    cliAppName,
	})
	if err != nil {
		return memohcli.EnrollmentReceiptResult{}, clikit.ConfigWithHint(
			fmt.Sprintf("could not recover enrollment receipt for attempt %s: %v", displayValue(attemptID), err),
			fmt.Sprintf("Check the local daemon and session for %s, then retry:\n  %s setup --resume-enrollment", serverOrigin, i.launcherCommand()),
		)
	}
	return receipt, nil
}

func parseScopeValue(raw string) workspacev1.WorkspaceOwnerScope {
	if raw == scopeTenantValue {
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	}
	return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
}

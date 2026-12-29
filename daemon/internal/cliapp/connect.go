package cliapp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	noProfileEnv            = "MEMOH_NO_PROFILE"
	pairingProofBytes       = 32
	pairingUserCodeLen      = 12
	maxPairingResponseBytes = 64 << 10
	maxPairingWait          = 15 * time.Minute
	defaultPollInterval     = 2 * time.Second
	maxPollBackoff          = 10 * time.Second
	pairingCancelTimeout    = 5 * time.Second
	connectStateDirPrefix   = "connect-"
)

type (
	pairingPrefix struct{}

	connectOptions struct {
		scope    workspacev1.WorkspaceOwnerScope
		server   string
		token    string
		name     string
		workdir  string
		noFiles  bool
		tenantID string
	}

	connectDeps struct {
		ctx          func() (context.Context, context.CancelFunc)
		sleep        func(context.Context, time.Duration) error
		pollInterval time.Duration
		maxWait      time.Duration
		lookupEnv    func(string) (string, bool)
		toolAlias    func() bool
		launcher     func() string
		directEntry  func() bool
		pinLauncher  func(string) *service.Executable
		configDir    func() (string, error)
		getwd        func() (string, error)
		hostname     func() (string, error)
		currentUser  func() string
		isTTY        func(any) bool
		transport    func(string) http.RoundTripper
		handoff      func(launcher string, pinned *service.Executable, canonicalArgs []string, cfg config, stderr io.Writer) int
	}

	boundPairing struct {
		pairingID   string
		userCode    string
		workspaceID string
		token       string
		expiresAt   time.Time
		approved    bool
		proof       [pairingProofBytes]byte
		pollReq     *workspacev1.PollPairingRequest
	}
)

func (pairingPrefix) Prefix() string { return "wpr" }

func defaultConnectDeps(lookupEnv func(string) (string, bool)) connectDeps {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	return connectDeps{
		ctx:          daemonContext,
		sleep:        sleepWithContext,
		pollInterval: defaultPollInterval,
		maxWait:      maxPairingWait,
		lookupEnv:    lookupEnv,
		toolAlias:    func() bool { return false },
		launcher:     installedLauncher,
		directEntry:  directEntry,
		pinLauncher:  service.PinLauncher,
		configDir:    os.UserConfigDir,
		getwd:        os.Getwd,
		hostname:     os.Hostname,
		currentUser:  describeCurrentUser,
		isTTY:        clikit.IsTerminal,
		transport:    newTransport,
		handoff:      handoffPairedDaemon,
	}
}

func runConnect(args []string, stdin io.Reader, stdout, stderr io.Writer, lookupEnv func(string) (string, bool)) int {
	return runConnectWithDeps(args, stdin, stdout, stderr, defaultConnectDeps(lookupEnv))
}

func runConnectWithDeps(args []string, stdin io.Reader, stdout, stderr io.Writer, deps connectDeps) int {
	launcher, pinned, opts, profilePath, workdir, confirmed, err := prepareConnect(args, stdin, stdout, stderr, deps)
	if errors.Is(err, flag.ErrHelp) {
		return clikit.ExitOK
	}
	if err != nil {
		return daemonFailure(stderr, err)
	}
	if pinned != nil {
		defer pinned.Close()
	}
	if !confirmed {
		_, _ = fmt.Fprintln(stdout, "Pairing canceled.")
		return clikit.ExitOK
	}
	stateDir, err := createConnectStateDir(deps.configDir)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	keepStateDir := false
	defer func() {
		if !keepStateDir {
			_ = os.Remove(stateDir)
		}
	}()
	if !disjointFromDirs(stateDir, workdir, launcherInstallRoot(launcher)) {
		return daemonFailure(stderr, clikit.ConfigWithHint(
			"daemon state directory overlaps the working directory or memoh installation",
			"run from or pass --workdir for a project directory outside your config and installation directories",
		))
	}
	ctx, stop := deps.ctx()
	defer stop()

	workspaceID, workspaceName, token, err := executeConnectFlow(ctx, opts, stdout, deps)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	printConnectStarted(stdout, workspaceID, workspaceName)
	keepStateDir = true
	canonicalArgs, cfg := buildConnectDaemonConfig(opts, workspaceID, workdir, stateDir, profilePath, token)
	return deps.handoff(launcher, pinned, canonicalArgs, cfg, stderr)
}

func launcherInstallRoot(launcher string) string {
	if launcher == "" {
		return ""
	}
	return filepath.Dir(filepath.Dir(launcher))
}

func executeConnectFlow(ctx context.Context, opts connectOptions, stdout io.Writer, deps connectDeps) (string, string, string, error) {
	client := newPairingClient(opts.server, deps.transport)
	if opts.token != "" {
		return performTokenEnrollment(ctx, client, opts, deps)
	}
	wsID, token, err := performPairing(ctx, client, opts, stdout, deps)
	return wsID, "", token, err
}

func printConnectStarted(stdout io.Writer, workspaceID, workspaceName string) {
	if workspaceName != "" {
		_, _ = fmt.Fprintf(stdout, "Connected workspace %q (%s). Starting daemon...\n", workspaceName, workspaceID)
		return
	}
	_, _ = fmt.Fprintf(stdout, "Pairing approved for workspace %s. Starting daemon...\n", workspaceID)
}

func buildConnectDaemonConfig(opts connectOptions, workspaceID, workdir, stateDir, profilePath, token string) ([]string, config) {
	fileRoot := workdir
	if opts.noFiles {
		fileRoot = ""
	}
	canonicalArgs := []string{
		"--server", opts.server,
		"--workspace", workspaceID,
		"--state-dir", stateDir,
		"--workdir", workdir,
	}
	if fileRoot != "" {
		canonicalArgs = append(canonicalArgs, "--file-root", fileRoot)
	}
	return canonicalArgs, config{
		server:      opts.server,
		workspaceID: workspaceID,
		workdir:     workdir,
		fileRoot:    fileRoot,
		stateDir:    stateDir,
		profilePath: profilePath,
		token:       token,
	}
}

func prepareConnect(
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	deps connectDeps,
) (string, *service.Executable, connectOptions, string, string, bool, error) {
	if err := checkConnectEnvironment(deps); err != nil {
		return "", nil, connectOptions{}, "", "", false, err
	}
	opts, err := connectFlags(args, stderr)
	if err != nil {
		return "", nil, connectOptions{}, "", "", false, err
	}
	launcher, pinned, err := resolveConnectLauncher(deps, opts.token != "")
	if err != nil {
		return "", nil, connectOptions{}, "", "", false, err
	}
	cleanupPinned := true
	defer func() {
		if cleanupPinned && pinned != nil {
			pinned.Close()
		}
	}()
	profilePath, err := checkConnectProfiles(deps.lookupEnv)
	if err != nil {
		return "", nil, connectOptions{}, "", "", false, err
	}
	if opts.token != "" {
		workdir, wdErr := resolveConnectWorkdir(opts.workdir, launcher, deps)
		if wdErr != nil {
			return "", nil, connectOptions{}, "", "", false, wdErr
		}
		cleanupPinned = false
		return launcher, pinned, opts, profilePath, workdir, true, nil
	}
	if !deps.isTTY(stdin) || !deps.isTTY(stdout) {
		return "", nil, connectOptions{}, "", "", false, clikit.ConfigWithHint(
			"daemon connect requires an interactive terminal",
			"run this command directly in a private interactive terminal on the target device",
		)
	}
	workdir, confirmed, err := promptConnectConfirmation(stdin, stdout, launcher, opts, deps)
	if err != nil {
		return "", nil, connectOptions{}, "", "", false, err
	}
	if !confirmed {
		return launcher, nil, opts, profilePath, workdir, false, nil
	}
	cleanupPinned = false
	return launcher, pinned, opts, profilePath, workdir, true, nil
}

func checkConnectEnvironment(deps connectDeps) error {
	_, restricted := deps.lookupEnv(toolipc.SocketEnv)
	noProfile, _ := deps.lookupEnv(noProfileEnv)
	if restricted || noProfile == "1" {
		return clikit.ConfigWithHint(
			"daemon connect cannot run inside a managed terminal session",
			"run this command directly in a private interactive terminal on the target device",
		)
	}
	if deps.toolAlias() {
		return clikit.ConfigWithHint(
			"daemon connect cannot run through a managed tool alias",
			"invoke the installed memoh launcher directly",
		)
	}
	if _, present := deps.lookupEnv(tokenEnv); present {
		return clikit.ConfigWithHint(
			tokenEnv+" must not be set",
			"unset "+tokenEnv+" before starting device pairing",
		)
	}
	return nil
}

func resolveConnectLauncher(deps connectDeps, allowDirect bool) (string, *service.Executable, error) {
	launcher := deps.launcher()
	if launcher == "" {
		if allowDirect && deps.directEntry != nil && deps.directEntry() {
			return "", nil, nil
		}
		return "", nil, clikit.ConfigWithHint(
			"use the launcher in a trusted installation",
			"run memoh launcher update manually or reinstall from a trusted bundle",
		)
	}
	pinned := deps.pinLauncher(launcher)
	if requirePinnedLauncher && pinned == nil {
		return "", nil, clikit.ConfigWithHint(
			"cannot pin the installed launcher",
			"reinstall memoh in a private trusted directory and try again",
		)
	}
	return launcher, pinned, nil
}

func checkConnectProfiles(lookupEnv func(string) (string, bool)) (string, error) {
	getenv := func(name string) string {
		value, _ := lookupEnv(name)
		return value
	}
	file, err := clikit.NewStore(appName, getenv)
	if err != nil {
		return "", err
	}
	if _, err := loadProfile("", file); err != nil {
		return "", err
	}
	return file.Path, nil
}

func connectFlags(args []string, stderr io.Writer) (connectOptions, error) {
	var opts connectOptions
	var scope string
	var backendURL string
	var foreground bool
	fs := flag.NewFlagSet("memoh daemon connect", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&scope, "scope", "user", "Ownership: user (private) or tenant (team shared); must match enrollment token")
	fs.StringVar(&opts.server, "server", "", "server origin (http:// or https://, required)")
	fs.StringVar(&backendURL, "backend-url", "", "alias for --server")
	fs.StringVar(&opts.token, "token", "", "one-time enrollment token for direct connection")
	fs.StringVar(&opts.name, "name", "", "optional display name for this workspace")
	fs.StringVar(&opts.workdir, "workdir", "", "working directory for commands and file access (defaults to current directory)")
	fs.BoolVar(&opts.noFiles, "no-files", false, "disable file access (file access is enabled by default)")
	fs.BoolVar(&foreground, "foreground", true, "run the daemon in the foreground")
	fs.StringVar(&opts.tenantID, "team", "", "team tenant ID (tnt_...) for interactive pairing")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(stderr, "Usage of memoh daemon connect:")
		fs.SetOutput(stderr)
		fs.PrintDefaults()
		_, _ = fmt.Fprintln(stderr, "Connects this device to a team workspace with a one-time enrollment token (or interactive --team pairing) and starts the daemon.")
		return connectOptions{}, err
	} else if err != nil {
		return connectOptions{}, clikit.Usagef("invalid connect option; see memoh daemon connect --help")
	}
	if fs.NArg() > 0 {
		return connectOptions{}, clikit.Usagef("unexpected positional argument")
	}
	if opts.server == "" {
		opts.server = backendURL
	} else if backendURL != "" && opts.server != backendURL {
		return connectOptions{}, clikit.Usagef("--server and --backend-url must not conflict")
	}
	return scopedConnectOptions(opts, scope)
}

func scopedConnectOptions(opts connectOptions, scope string) (connectOptions, error) {
	switch scope {
	case "user":
		opts.scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	case "tenant":
		opts.scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	default:
		return connectOptions{}, clikit.Usagef("--scope must be user or tenant")
	}
	return validateConnectOptions(opts)
}

func validateConnectOptions(opts connectOptions) (connectOptions, error) {
	server, err := clikit.ParseWorkspaceOrigin(opts.server)
	if err != nil {
		return connectOptions{}, err
	}
	opts.server = server
	opts.token = strings.TrimSpace(opts.token)
	opts.name = strings.TrimSpace(opts.name)
	opts.workdir = strings.TrimSpace(opts.workdir)
	if opts.token != "" {
		if opts.tenantID != "" {
			return connectOptions{}, clikit.UsageWithHint(
				"cannot combine --token and --team",
				"pass either --token <enrollment-token> or --team <tnt_id>",
			)
		}
		if prefix, ok := crypto.VerifyStructuredTokenCRC32(opts.token); !ok || !strings.HasPrefix(prefix, "mc_enr_") {
			return connectOptions{}, clikit.UsageWithHint(
				"invalid --token value",
				"generate a new one-line connect command from /settings/workspaces or memoh environment connect",
			)
		}
		return opts, nil
	}
	tenantID, err := clikit.ParseWorkspaceTeam(opts.tenantID)
	if err != nil {
		return connectOptions{}, err
	}
	opts.tenantID = tenantID
	return opts, nil
}

func resolveConnectWorkdir(raw, launcher string, deps connectDeps) (string, error) {
	selected := raw
	if selected == "" {
		cwd, err := deps.getwd()
		if err != nil || !filepath.IsAbs(cwd) {
			return "", clikit.Configf("cannot determine the current working directory")
		}
		selected = cwd
	} else if !filepath.IsAbs(selected) {
		abs, err := filepath.Abs(selected)
		if err != nil {
			return "", clikit.UsageWithHint(
				"working directory must be a valid directory path",
				"pass an existing directory path via --workdir",
			)
		}
		selected = abs
	}
	return validateConnectWorkdir(selected, launcher)
}

func performTokenEnrollment(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	deps connectDeps,
) (string, string, string, error) {
	deviceName := opts.name
	if deviceName == "" && deps.hostname != nil {
		if host, err := deps.hostname(); err == nil {
			deviceName = strings.TrimSpace(host)
		}
	}
	redeemCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := client.RedeemConnectToken(redeemCtx, &workspacev1.RedeemConnectTokenRequest{
		Token: opts.token, OwnerScope: opts.scope,
		Name: deviceName,
	})
	if err != nil {
		return "", "", "", formatPairingRPCError("connect device", err)
	}
	if resp == nil {
		return "", "", "", errors.New("server returned an empty connect response")
	}
	wsID, err := wspub.ParseWorkspaceID(resp.GetWorkspaceId())
	if err != nil || wsID.String() != resp.GetWorkspaceId() {
		return "", "", "", errors.New("server returned an invalid workspace ID")
	}
	cred := resp.GetCredentialToken()
	if prefix, ok := crypto.VerifyStructuredTokenCRC32(cred); !ok || !strings.HasPrefix(prefix, "mc_wk_") || len(cred) > maxCredentialBytes {
		return "", "", "", errors.New("server returned an invalid machine credential")
	}
	return wsID.String(), resp.GetWorkspaceName(), cred, nil
}

func describeCurrentUser() string {
	uid := strconv.Itoa(os.Geteuid())
	if u, err := user.Current(); err == nil && u.Username != "" {
		return fmt.Sprintf("%s (uid=%s)", u.Username, uid)
	}
	return "uid=" + uid
}

func promptConnectConfirmation(
	stdin io.Reader,
	stdout io.Writer,
	launcher string,
	opts connectOptions,
	deps connectDeps,
) (string, bool, error) {
	defaultDir, err := deps.getwd()
	if err != nil || !filepath.IsAbs(defaultDir) {
		return "", false, clikit.Configf("cannot determine the current working directory")
	}
	account := deps.currentUser()
	fileAccessStatus := "enabled"
	if opts.noFiles {
		fileAccessStatus = "disabled"
	}
	printConnectOverview(stdout, opts, account, fileAccessStatus)

	input, err := clikit.Prompt(stdin, stdout, fmt.Sprintf("Working directory [%s]: ", defaultDir))
	if err != nil {
		return "", false, err
	}
	selected := defaultDir
	if input != "" {
		selected = input
	}
	workdir, err := validateConnectWorkdir(selected, launcher)
	if err != nil {
		return "", false, err
	}

	_, _ = fmt.Fprintf(stdout, "\nReview before pairing:\n")
	_, _ = fmt.Fprintf(stdout, "  Server:            %s\n", opts.server)
	_, _ = fmt.Fprintf(stdout, "  Team:              %s\n", opts.tenantID)
	_, _ = fmt.Fprintf(stdout, "  OS account:        %s\n", account)
	_, _ = fmt.Fprintf(stdout, "  Working directory: %s\n", workdir)
	_, _ = fmt.Fprintf(stdout, "  File access:       %s\n", fileAccessStatus)

	answer, err := clikit.Prompt(stdin, stdout, `Type "yes" to start pairing: `)
	if err != nil {
		return "", false, err
	}
	return workdir, strings.EqualFold(answer, "yes"), nil
}

func printConnectOverview(stdout io.Writer, opts connectOptions, account, fileAccessStatus string) {
	_, _ = fmt.Fprintf(stdout, "Connecting this device to a team workspace:\n")
	_, _ = fmt.Fprintf(stdout, "  Server:      %s\n", opts.server)
	_, _ = fmt.Fprintf(stdout, "  Team:        %s\n", opts.tenantID)
	_, _ = fmt.Fprintf(stdout, "  OS account:  %s\n", account)
	_, _ = fmt.Fprintf(stdout, "  File access: %s\n", fileAccessStatus)
	_, _ = fmt.Fprintln(stdout, "Warning: commands run directly as this OS account and are not sandboxed.")
	if opts.scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
		_, _ = fmt.Fprintln(stdout, "All active members of the team share access to the connected workspace.")
	} else {
		_, _ = fmt.Fprintln(stdout, "Private: only the approving user can access this workspace.")
	}
}

func validateConnectWorkdir(raw, launcher string) (string, error) {
	if raw == "" || len(raw) > 4096 || strings.ContainsRune(raw, 0) || !filepath.IsAbs(raw) {
		return "", clikit.UsageWithHint(
			"working directory must be an absolute path",
			"enter an existing absolute directory path outside the memoh installation",
		)
	}
	resolved, err := filesystem.WorkingDirectory(raw)
	if err != nil {
		return "", clikit.UsageWithHint(
			"working directory is not an accessible directory",
			"enter an existing absolute directory path",
		)
	}
	if launcher != "" && !service.OutsideProject(launcher, resolved, resolved) {
		return "", clikit.ConfigWithHint(
			"working directory must not contain the memoh installation",
			"choose a project directory outside the memoh installation directory",
		)
	}
	return resolved, nil
}

func createConnectStateDir(configDirFn func() (string, error)) (string, error) {
	configDir, err := configDirFn()
	if err != nil || !filepath.IsAbs(configDir) {
		return "", clikit.Configf("cannot locate the user config directory")
	}
	baseDir := filepath.Join(configDir, appName)
	if baseErr := ensurePrivateBaseDir(baseDir); baseErr != nil {
		return "", baseErr
	}
	stateDir, err := os.MkdirTemp(baseDir, connectStateDirPrefix+"*")
	if err != nil {
		return "", clikit.Configf("cannot create a private pairing state directory")
	}
	if !verifyExclusivePrivateDir(stateDir) {
		_ = os.Remove(stateDir)
		return "", clikit.Configf("pairing state directory is not private to the current user")
	}
	return stateDir, nil
}

// disjointFromDirs ensures stateDir is neither equal to, inside, nor an
// ancestor of any target directory by walking resolved OS file identities in
// both directions.
func disjointFromDirs(stateDir string, targets ...string) bool {
	resolvedState, stateInfo, ok := resolveDirIdentity(stateDir)
	if !ok {
		return false
	}
	for _, target := range targets {
		if target == "" {
			continue
		}
		resolvedTarget, targetInfo, targetOK := resolveDirIdentity(target)
		if !targetOK {
			return false
		}
		if hasAncestorSameFile(resolvedState, targetInfo) ||
			hasAncestorSameFile(resolvedTarget, stateInfo) {
			return false
		}
	}
	return true
}

func hasAncestorSameFile(path string, target os.FileInfo) bool {
	for cur := path; ; {
		info, err := os.Stat(cur)
		if err != nil {
			return true
		}
		if os.SameFile(info, target) {
			return true
		}
		next := filepath.Dir(cur)
		if next == cur {
			return false
		}
		cur = next
	}
}

func newPairingClient(server string, transportFn func(string) http.RoundTripper) workspacev1connect.WorkspacePairingServiceClient {
	hc := &http.Client{
		Timeout:   requestTimeout,
		Transport: transportFn(server),
		// Never follow redirects during pairing.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return workspacev1connect.NewWorkspacePairingServiceClient(
		connectrpc.NewClient(connecthttp.NewTransport(hc, server, connecthttp.WithReadMaxBytes(maxPairingResponseBytes))),
	)
}

func performPairing(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	stdout io.Writer,
	deps connectDeps,
) (string, string, error) {
	bound, err := startAndBindPairing(ctx, client, opts, stdout)
	if err != nil {
		return "", "", err
	}
	if bound.approved {
		return bound.workspaceID, bound.token, nil
	}
	displayPairingInstructions(stdout, opts.server, opts.tenantID, bound.pairingID, bound.userCode, bound.expiresAt)
	workspaceID, err := pollPairingUntilDone(ctx, client, opts, stdout, deps, bound)
	if err != nil {
		return "", "", err
	}
	return workspaceID, bound.token, nil
}

func startAndBindPairing(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	stdout io.Writer,
) (boundPairing, error) {
	var b boundPairing
	if _, err := rand.Read(b.proof[:]); err != nil {
		return boundPairing{}, errors.New("cannot generate pairing proof")
	}
	proofDigest := sha256.Sum256(b.proof[:])

	startCtx, cancelStart := context.WithTimeout(ctx, requestTimeout)
	startResp, err := client.StartPairing(startCtx, &workspacev1.StartPairingRequest{
		TenantId: opts.tenantID, OwnerScope: opts.scope,
		ProofSha256: proofDigest[:],
	})
	cancelStart()
	if err != nil {
		return boundPairing{}, formatPairingRPCError("start pairing", err)
	}
	pairingID, userCode, envName, expiresAt, err := validateStartResponse(startResp)
	if err != nil {
		return boundPairing{}, err
	}
	b.pairingID = pairingID
	b.userCode = userCode
	b.expiresAt = expiresAt
	return bindPairingCredential(ctx, client, opts, stdout, envName, b)
}

func bindPairingCredential(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	stdout io.Writer,
	envName string,
	b boundPairing,
) (boundPairing, error) {
	token, tokenPrefix, tokenDigest, err := crypto.GenerateStructuredToken("mc_wk_"+envName, 0)
	if err != nil || len(token) == 0 || len(token) > maxCredentialBytes {
		bestEffortCancel(ctx, client, opts.tenantID, b.pairingID, b.proof[:], stdout)
		return boundPairing{}, errors.New("cannot generate machine credential")
	}
	b.token = token
	b.pollReq = &workspacev1.PollPairingRequest{
		TenantId:    opts.tenantID,
		PairingId:   b.pairingID,
		Proof:       b.proof[:],
		TokenSha256: tokenDigest[:],
		TokenPrefix: tokenPrefix,
	}

	// The first poll binds the local credential digest on the server.
	// Never display the user code until that succeeds.
	firstCtx, cancelFirst := context.WithTimeout(ctx, requestTimeout)
	firstResp, err := client.PollPairing(firstCtx, b.pollReq)
	cancelFirst()
	if err != nil {
		bestEffortCancel(ctx, client, opts.tenantID, b.pairingID, b.proof[:], stdout)
		return boundPairing{}, formatPairingRPCError("register device credential", err)
	}
	status, workspaceID, serverExpires, err := validatePairingState(firstResp.GetPairing(), b.pairingID)
	if err != nil {
		bestEffortCancel(ctx, client, opts.tenantID, b.pairingID, b.proof[:], stdout)
		return boundPairing{}, err
	}
	if !serverExpires.IsZero() && serverExpires.Before(b.expiresAt) {
		b.expiresAt = serverExpires
	}
	wsID, done, err := interpretPairingStatus(status, workspaceID)
	if err != nil {
		return boundPairing{}, err
	}
	if done {
		b.workspaceID = wsID
		b.approved = true
	}
	return b, nil
}

func interpretPairingStatus(status workspacev1.PairingStatus, workspaceID string) (string, bool, error) {
	switch status {
	case workspacev1.PairingStatus_PAIRING_STATUS_PENDING:
		return "", false, nil
	case workspacev1.PairingStatus_PAIRING_STATUS_APPROVED:
		return workspaceID, true, nil
	case workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED,
		workspacev1.PairingStatus_PAIRING_STATUS_DENIED,
		workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED,
		workspacev1.PairingStatus_PAIRING_STATUS_EXPIRED:
		return "", false, terminalPairingError(status)
	default:
		return "", false, terminalPairingError(status)
	}
}

func pollOnce(
	waitCtx context.Context,
	parentCtx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	stdout io.Writer,
	b boundPairing,
) (*workspacev1.PollPairingResponse, string, bool, error) {
	pollCtx, cancelPoll := context.WithTimeout(waitCtx, requestTimeout)
	resp, err := client.PollPairing(pollCtx, b.pollReq)
	cancelPoll()
	if err == nil {
		return resp, "", false, nil
	}
	if parentCtx.Err() != nil {
		bestEffortCancel(parentCtx, client, opts.tenantID, b.pairingID, b.proof[:], stdout)
		return nil, "", false, errors.New("pairing canceled")
	}
	if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		wsID, cancelErr := reconcilePairingOnWaitLimit(parentCtx, client, opts.tenantID, b.pairingID, b.proof[:])
		return nil, wsID, false, cancelErr
	}
	if isTransientPairingError(err) {
		return nil, "", true, nil
	}
	return nil, "", false, formatPairingRPCError("poll pairing", err)
}

func pollPairingUntilDone(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	stdout io.Writer,
	deps connectDeps,
	b boundPairing,
) (string, error) {
	// Bound total wait strictly with a local monotonic relative duration.
	// Expiration is authoritative on the server, never compared against the local wall clock.
	maxWait := deps.maxWait
	if maxWait <= 0 {
		maxWait = maxPairingWait
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, maxWait)
	defer cancelWait()
	interval := deps.pollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	wait := interval
	for {
		if err := deps.sleep(waitCtx, wait); err != nil {
			return handleWaitInterruption(waitCtx, ctx, client, opts, stdout, b)
		}
		resp, reconciledWS, retry, err := pollOnce(waitCtx, ctx, client, opts, stdout, b)
		if err != nil || reconciledWS != "" {
			return reconciledWS, err
		}
		if retry {
			wait = min(wait*2, maxPollBackoff)
			continue
		}
		wait = interval
		status, workspaceID, _, err := validatePairingState(resp.GetPairing(), b.pairingID)
		if err != nil {
			return "", err
		}
		wsID, done, err := interpretPairingStatus(status, workspaceID)
		if err != nil || done {
			return wsID, err
		}
	}
}

func handleWaitInterruption(
	waitCtx context.Context,
	parentCtx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	opts connectOptions,
	stdout io.Writer,
	b boundPairing,
) (string, error) {
	if parentCtx.Err() == nil && errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		return reconcilePairingOnWaitLimit(parentCtx, client, opts.tenantID, b.pairingID, b.proof[:])
	}
	bestEffortCancel(parentCtx, client, opts.tenantID, b.pairingID, b.proof[:], stdout)
	return "", errors.New("pairing canceled")
}

func validateStartResponse(resp *workspacev1.StartPairingResponse) (string, string, string, time.Time, error) {
	if resp == nil {
		return "", "", "", time.Time{}, errors.New("invalid pairing response from server")
	}
	pairingID, err := parsePairingID(resp.GetPairingId())
	if err != nil {
		return "", "", "", time.Time{}, errors.New("server returned an invalid pairing ID")
	}
	userCode := resp.GetUserCode()
	if !isValidPairingUserCode(userCode) {
		return "", "", "", time.Time{}, errors.New("server returned an invalid pairing code")
	}
	envName := resp.GetEnvironment()
	if !iampub.ValidEnvironment(envName) {
		return "", "", "", time.Time{}, errors.New("server returned an invalid environment")
	}
	exp := resp.GetExpiresAt()
	if exp == nil || exp.CheckValid() != nil {
		return "", "", "", time.Time{}, errors.New("server returned an invalid pairing expiration")
	}
	return pairingID, userCode, envName, exp.AsTime(), nil
}

func validatePairingState(p *workspacev1.WorkspacePairing, wantID string) (workspacev1.PairingStatus, string, time.Time, error) {
	if p == nil {
		return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, "", time.Time{}, errors.New("server returned an empty pairing status")
	}
	if p.GetPairingId() != wantID {
		return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, "", time.Time{}, errors.New("server returned a mismatched pairing ID")
	}
	var expiresAt time.Time
	if exp := p.GetExpiresAt(); exp != nil {
		if exp.CheckValid() != nil {
			return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, "", time.Time{}, errors.New("server returned an invalid pairing expiration")
		}
		expiresAt = exp.AsTime()
	}
	status := p.GetStatus()
	wsID := p.GetWorkspaceId()
	switch status {
	case workspacev1.PairingStatus_PAIRING_STATUS_APPROVED:
		parsed, err := wspub.ParseWorkspaceID(wsID)
		if err != nil || parsed.String() != wsID {
			return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, "", time.Time{}, errors.New("server returned an invalid workspace ID")
		}
		return status, parsed.String(), expiresAt, nil
	case workspacev1.PairingStatus_PAIRING_STATUS_PENDING,
		workspacev1.PairingStatus_PAIRING_STATUS_DENIED,
		workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED,
		workspacev1.PairingStatus_PAIRING_STATUS_EXPIRED:
		if wsID != "" {
			return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, "", time.Time{}, errors.New("server returned unexpected workspace ID for non-approved pairing")
		}
		return status, "", expiresAt, nil
	default:
		return workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED, "", time.Time{}, errors.New("server returned an unsupported pairing status")
	}
}

func parsePairingID(raw string) (string, error) {
	id, err := typeid.ParseStrict[pairingPrefix](raw)
	if err != nil || id.String() != raw {
		return "", errors.New("invalid pairing ID")
	}
	return id.String(), nil
}

func isValidPairingUserCode(code string) bool {
	if len(code) != pairingUserCodeLen {
		return false
	}
	for i := range len(code) {
		c := code[i]
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

func formatUserCode(code string) string {
	if len(code) != pairingUserCodeLen {
		return code
	}
	return code[0:4] + "-" + code[4:8] + "-" + code[8:12]
}

func displayPairingInstructions(w io.Writer, server, tenantID, pairingID, userCode string, expiresAt time.Time) {
	_, _ = fmt.Fprintf(w, "\nPairing request registered.\n")
	_, _ = fmt.Fprintf(w, "  Server:     %s\n", server)
	_, _ = fmt.Fprintf(w, "  Team:       %s\n", tenantID)
	_, _ = fmt.Fprintf(w, "  Pairing ID: %s\n", pairingID)
	_, _ = fmt.Fprintf(w, "  Code:       %s\n", formatUserCode(userCode))
	_, _ = fmt.Fprintf(w, "  Expires at: %s\n", expiresAt.UTC().Format(time.RFC3339))
	_, _ = fmt.Fprintf(w, "\nOpen %s/settings/workspaces in a trusted browser.\n", server)
	_, _ = fmt.Fprintln(w, "Verify the server, team, and pairing ID, enter the code, and approve or deny this device.")
	_, _ = fmt.Fprintln(w, "Do not share this code with an agent. Press Ctrl+C to cancel.")
}

func bestEffortCancel(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	tenantID, pairingID string,
	proof []byte,
	stdout io.Writer,
) {
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pairingCancelTimeout)
	defer cancel()
	resp, err := client.CancelPairing(cancelCtx, &workspacev1.CancelPairingRequest{
		TenantId:  tenantID,
		PairingId: pairingID,
		Proof:     proof,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stdout, "Could not confirm cancellation (%v). Check /settings/workspaces before retrying.\n",
			formatPairingRPCError("cancel pairing", err))
		return
	}
	status, wsID, _, validErr := validatePairingState(resp.GetPairing(), pairingID)
	if validErr != nil {
		return
	}
	if status == workspacev1.PairingStatus_PAIRING_STATUS_APPROVED {
		_, _ = fmt.Fprintf(stdout, "Warning: pairing %s was already approved for workspace %s. Revoke it in /settings/workspaces before re-pairing if unintended.\n", pairingID, wsID)
	}
}

// reconcilePairingOnWaitLimit cancels with the original proof when the local
// monotonic wait cap elapses. If the pairing was already approved, preserve the
// held credential and return the workspace ID so startup continues.
func reconcilePairingOnWaitLimit(
	ctx context.Context,
	client workspacev1connect.WorkspacePairingServiceClient,
	tenantID, pairingID string,
	proof []byte,
) (string, error) {
	const unconfirmedHint = "check /settings/workspaces for a newly approved workspace and revoke its credential before re-pairing"
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pairingCancelTimeout)
	defer cancel()
	resp, err := client.CancelPairing(cancelCtx, &workspacev1.CancelPairingRequest{
		TenantId:  tenantID,
		PairingId: pairingID,
		Proof:     proof,
	})
	if err != nil {
		return "", clikit.ConfigWithHint("pairing wait limit reached and cancellation could not be confirmed", unconfirmedHint)
	}
	status, wsID, _, validErr := validatePairingState(resp.GetPairing(), pairingID)
	if validErr != nil {
		return "", clikit.ConfigWithHint("pairing wait limit reached and cancellation status was invalid", unconfirmedHint)
	}
	switch status {
	case workspacev1.PairingStatus_PAIRING_STATUS_APPROVED:
		return wsID, nil
	case workspacev1.PairingStatus_PAIRING_STATUS_DENIED,
		workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED,
		workspacev1.PairingStatus_PAIRING_STATUS_EXPIRED:
		return "", terminalPairingError(status)
	case workspacev1.PairingStatus_PAIRING_STATUS_UNSPECIFIED,
		workspacev1.PairingStatus_PAIRING_STATUS_PENDING:
		return "", clikit.ConfigWithHint("pairing wait limit reached and cancellation could not be confirmed", unconfirmedHint)
	default:
		return "", clikit.ConfigWithHint("pairing wait limit reached and cancellation could not be confirmed", unconfirmedHint)
	}
}

func terminalPairingError(status workspacev1.PairingStatus) error {
	switch status {
	case workspacev1.PairingStatus_PAIRING_STATUS_DENIED:
		return clikit.ConfigWithHint(
			"pairing request was denied",
			"start a new pairing request if this device should be connected",
		)
	case workspacev1.PairingStatus_PAIRING_STATUS_CANCELLED:
		return clikit.Configf("pairing request was canceled")
	case workspacev1.PairingStatus_PAIRING_STATUS_EXPIRED:
		return clikit.ConfigWithHint(
			"pairing request expired",
			"check /settings/workspaces before starting a new pairing request",
		)
	default:
		return errors.New("pairing request ended in an unexpected state")
	}
}

func isTransientPairingError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return true
	}
	if ce, ok := errors.AsType[*connectrpc.Error](err); ok {
		switch ce.Code() {
		case connectrpc.CodeUnavailable, connectrpc.CodeDeadlineExceeded,
			connectrpc.CodeResourceExhausted, connectrpc.CodeAborted:
			return true
		case connectrpc.CodeCanceled, connectrpc.CodeUnknown, connectrpc.CodeInvalidArgument,
			connectrpc.CodeNotFound, connectrpc.CodeAlreadyExists, connectrpc.CodePermissionDenied,
			connectrpc.CodeFailedPrecondition, connectrpc.CodeOutOfRange, connectrpc.CodeUnimplemented,
			connectrpc.CodeInternal, connectrpc.CodeDataLoss, connectrpc.CodeUnauthenticated:
			return false
		}
	}
	return false
}

func formatPairingRPCError(op string, err error) error {
	if ce, ok := errors.AsType[*connectrpc.Error](err); ok {
		return &clikit.ExitError{
			Code: clikit.ConnectExitCode(ce.Code()),
			Err:  fmt.Errorf("%s failed (%s)", op, ce.Code()),
		}
	}
	return &clikit.ExitError{
		Code: clikit.ExitCode(err),
		Err:  fmt.Errorf("%s failed", op),
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

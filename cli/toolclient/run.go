// Package toolclient executes managed commands directly against ToolService
// using a restricted credential fetched over the terminal's local IPC socket.
package toolclient

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/agentcli"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

const (
	exitUsage       = 64
	exitData        = 65
	exitUnavailable = 69
	exitNoPerm      = 77

	maxResponseBytes   = 256 << 10
	maxHelpTopicDepth  = 4
	maxHelpTokenLength = 32
	unavailableMsg     = "memoh tool is unavailable\n"
	unauthenticatedMsg = "Tool authentication failed.\n"
	deniedMsg          = "Tool access denied.\n"
	backendFailedMsg   = "Tool backend failed.\n"
	helpCommand        = "help"
	listCommand        = "list"
	askCommand         = "ask"
	helpFlag           = "--help"
	stdinFlag          = "--stdin"
	fileFlag           = "--file"
	mediaFlag          = "--media"
	messageIDFlag      = "--message-id"
	usageMsg           = "Usage: memoh tool <command>\n"
)

type bearerTransport struct {
	next       http.RoundTripper
	credential string
}

type invocation struct {
	args       []string
	path       string
	messageID  string
	unknown    string
	rejected   string
	filePath   string
	wait       bool
	mcpNetwork bool
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.credential)
	req.Header.Set(toolipc.AskCapabilityHeader, "1")
	req.Header.Set(toolipc.AgentCapabilityHeader, "1")
	return t.next.RoundTrip(req)
}

// RunRoot dispatches a complete managed command line, without the executable
// name. Only the credential and trusted target come from the terminal socket.
func RunRoot(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wire := managedArgs(args)
	if wire == nil || slices.Contains(wire, stdinFlag) && !readsStdin(wire) {
		return writeErr(stderr, usageMsg, exitUsage)
	}
	return run(ctx, wire, stdin, stdout, stderr, os.Getenv)
}

// Only discovery strips the top-level name.
func managedArgs(args []string) []string {
	if helpOnly(args) {
		return []string{helpFlag}
	}
	if len(args) < 2 || !toolipc.ValidArgs(args) {
		return nil
	}
	switch args[0] {
	case "tool":
		return discoveryArgs(args[1:])
	case askCommand:
		return askManagedArgs(args)
	case helpCommand, listCommand, helpFlag:
		return nil
	}
	path := args[:len(args)-1]
	if helpOnly(args[len(path):]) && validManagedHelpPath(path) {
		return append([]string{helpCommand}, path...)
	}
	return args
}

func askManagedArgs(args []string) []string {
	if helpOnly(args[1:]) {
		return []string{helpCommand, askCommand}
	}
	if len(args) == 3 && validHelpToken(args[1]) && helpOnly(args[2:]) {
		return []string{helpCommand, askCommand, args[1]}
	}
	switch args[1] {
	case "create", "get", listCommand:
		return args
	case "answer":
		if len(args) >= 4 {
			return args
		}
	case "wait":
		if len(args) == 3 {
			return args
		}
	}
	return nil
}

// Parse once before IPC. Bind loss handling to the selected operation, never
// to a flag-like string found in user data.
func parseInvocation(ctx context.Context, args []string) (invocation, error) {
	call := invocation{args: slices.Clone(args)}
	switch args[0] {
	case helpCommand, listCommand, helpFlag:
		return call, nil
	case askCommand:
		call.path = askCommand
		if len(args) > 1 {
			switch args[1] {
			case "create":
				call.unknown = toolipc.AskOutcomeUnknown
				call.filePath, call.wait = scanAskCreate(call.args[2:])
			case "answer":
				call.unknown = toolipc.AskOutcomeUnknown
				if len(call.args) > 3 {
					call.filePath, _ = scanAskCreate(call.args[3:])
				}
			case "wait":
				call.wait = true
			}
		}
		return call, nil
	}
	req, err := agentcli.Parse(ctx, args)
	if err != nil {
		return invocation{}, err
	}
	call.path, call.rejected = req.Path, rejection(req.Path)
	call.wait = agentcli.IsEventAwait(req.Path)
	call.mcpNetwork = agentcli.IsMCPNetworkPath(req.Path)
	if err = pinSpawnMessageID(&call, req.Path, req.MessageID); err != nil {
		return invocation{}, err
	}
	applyInvocationFileArg(&call, req.Path, req.File)
	if req.HasSideEffects() {
		call.unknown = toolipc.CommandOutcomeUnknown
	}
	return call, nil
}

func applyInvocationFileArg(call *invocation, reqPath, reqFile string) {
	if reqFile == "" {
		return
	}
	if agentcli.IsSubmit(reqPath) {
		// The server reads submit attachments relative to the terminal's working directory.
		rewriteFileArg(call.args, absolutizeLocalPath(reqFile))
		return
	}
	call.filePath = reqFile
	rewriteFileArg(call.args, "-")
}

func pinSpawnMessageID(call *invocation, reqPath, messageID string) error {
	if !isSpawnPath(reqPath) || messageID == "" {
		return nil
	}
	call.messageID = messageID
	if hasMessageIDFlag(call.args) {
		return nil
	}
	call.args = append(call.args, messageIDFlag, messageID)
	if !toolipc.ValidArgs(call.args) {
		return errors.New("managed command arguments exceed limit")
	}
	return nil
}

func isSpawnPath(path string) bool {
	return path == "agent spawn" || path == "session spawn"
}

func hasMessageIDFlag(args []string) bool {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return false
		}
		name, _, inline := strings.Cut(args[i], "=")
		if name == messageIDFlag {
			return true
		}
		if !inline && name != "--root" && strings.HasPrefix(name, "-") {
			i++
		}
	}
	return false
}

// rejection returns the specific refusal the server may report for path.
func rejection(path string) string {
	switch path {
	case agentcli.ProviderTest:
		return toolipc.ProviderModelRequired
	case agentcli.SessionArchive:
		return toolipc.SessionHasSchedules
	default:
		return ""
	}
}

// On validated managed commands accepting --file or --media, every flag takes
// a value. Skip separate values even when they look like another flag.
func rewriteFileArg(args []string, replacement string) {
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			return
		}
		name, _, inline := strings.Cut(args[i], "=")
		if name == fileFlag || name == mediaFlag {
			if inline {
				args[i] = name + "=" + replacement
			} else {
				args[i+1] = replacement
			}
			return
		}
		if !inline && strings.HasPrefix(name, "-") {
			i++
		}
	}
}

func absolutizeLocalPath(raw string) string {
	if raw == "" || strings.HasPrefix(raw, "~/") || filepath.IsAbs(raw) {
		return raw
	}
	if abs, err := filepath.Abs(raw); err == nil && abs != "" {
		return abs
	}
	return raw
}

func scanAskCreate(flags []string) (string, bool) {
	var filePath string
	var wait bool
	for i := 0; i < len(flags); i++ {
		name, value, hasEq := strings.Cut(flags[i], "=")
		switch name {
		case "--wait":
			if !hasEq {
				wait = true
			}
		case "--message-id", "--json":
			if !hasEq && i+1 < len(flags) {
				i++
			}
		case fileFlag:
			if hasEq {
				if filePath == "" {
					filePath = value
				}
				flags[i] = fileFlag + "=-"
			} else if i+1 < len(flags) {
				if filePath == "" {
					filePath = flags[i+1]
				}
				flags[i+1] = "-"
				i++
			}
		}
	}
	return filePath, wait
}

func discoveryArgs(args []string) []string {
	if helpOnly(args) {
		return []string{helpFlag}
	}
	if slices.Equal(args, []string{listCommand}) || slices.Equal(args, []string{listCommand, "--json"}) {
		return args
	}
	if subHelp, ok := toolSubcommandHelp(args); ok {
		return subHelp
	}
	if dynamic, ok := agentcli.TranslateDynamicToolArgs(args); ok {
		return dynamic
	}
	if args[0] != helpCommand {
		return nil
	}
	if len(args) == 1 || len(args) == 2 && args[1] == stdinFlag || validToolHelpTopic(args[1:]) {
		return args
	}
	return nil
}

func toolSubcommandHelp(args []string) ([]string, bool) {
	if len(args) != 2 || !helpOnly(args[1:]) {
		return nil, false
	}
	if args[0] == listCommand || args[0] == helpCommand {
		return []string{helpCommand, args[0]}, true
	}
	return nil, false
}

func validHelpToken(tok string) bool {
	if tok == "" || len(tok) > maxHelpTokenLength {
		return false
	}
	for i := range len(tok) {
		c := tok[i]
		if i == 0 && (c < 'a' || c > 'z') {
			return false
		}
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func isManagedCommandRoot(name string) bool {
	return name != "tool" && slices.Contains(toolipc.ManagedRoots(), name)
}

func validManagedHelpPath(path []string) bool {
	if len(path) == 0 || len(path) > maxHelpTopicDepth || !isManagedCommandRoot(path[0]) {
		return false
	}
	if path[0] == askCommand && len(path) > 2 {
		return false
	}
	for _, tok := range path[1:] {
		if !validHelpToken(tok) {
			return false
		}
	}
	return true
}

func validToolHelpTopic(topic []string) bool {
	if len(topic) == 1 {
		if topic[0] == helpCommand || topic[0] == listCommand {
			return true
		}
		return isManagedCommandRoot(topic[0]) || agentcli.IsMountableMCPServerName(topic[0])
	}
	return validManagedHelpPath(topic)
}

func helpOnly(args []string) bool {
	return len(args) == 1 && (args[0] == helpFlag || args[0] == "-h")
}

func readsStdin(args []string) bool {
	return slices.Equal(args, []string{helpCommand, stdinFlag})
}

func run(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	getenv func(string) string,
) int {
	if len(args) == 0 || !toolipc.ValidArgs(args) {
		return writeErr(stderr, "Usage: memoh tool <command> [arguments]\n", exitUsage)
	}
	if ctx.Err() != nil {
		return writeErr(stderr, unavailableMsg, exitUnavailable)
	}
	call, err := parseInvocation(ctx, args)
	if err != nil {
		return writeErr(stderr, usageMsg, exitUsage)
	}
	fileInput, code := readFileInputIfRequested(call.filePath, stderr)
	if code != 0 {
		return code
	}
	socket := getenv(toolipc.SocketEnv)
	if !toolipc.ValidSocketPath(socket) || ctx.Err() != nil {
		return writeErr(stderr, unavailableMsg, exitUnavailable)
	}
	fetchCtx, fetchCancel := context.WithTimeout(ctx, toolipc.Timeout)
	grant, err := toolipc.Fetch(fetchCtx, socket)
	fetchCancel()
	if err != nil {
		return mapFetchError(stderr, err)
	}
	input := fileInput
	if call.filePath == "" {
		input, code = readBoundedStdin(ctx, args, stdin, stderr)
		if code != 0 {
			return code
		}
	}
	return call.runRPC(ctx, grant, input, stdout, stderr)
}

func (call invocation) runRPC(ctx context.Context, grant toolipc.Grant, input []byte, stdout, stderr io.Writer) int {
	if agentcli.IsEventAwait(call.path) {
		return call.invokeTool(ctx, grant, 0, input, stdout, stderr)
	}
	rpcTimeout := toolipc.Timeout
	if call.wait {
		rpcTimeout = toolipc.AskWaitTimeout
	} else if call.mcpNetwork {
		rpcTimeout = toolipc.MCPTimeout
	}
	rpcCtx, rpcCancel := context.WithTimeout(ctx, rpcTimeout)
	defer rpcCancel()
	return call.invokeTool(rpcCtx, grant, rpcTimeout, input, stdout, stderr)
}

func readFileInputIfRequested(path string, stderr io.Writer) ([]byte, int) {
	if path == "" {
		return nil, 0
	}
	data, ok := readLocalFile(path)
	if !ok {
		return nil, writeErr(stderr, "memoh tool: invalid input\n", exitData)
	}
	return data, 0
}

func readBoundedStdin(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) ([]byte, int) {
	stdinCtx, cancel := context.WithTimeout(ctx, toolipc.Timeout)
	defer cancel()
	return readStdinIfRequested(stdinCtx, args, stdin, stderr)
}

func isRegularBoundedFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= toolipc.MaxStream
}

func readLocalFile(path string) ([]byte, bool) {
	if path == "" || strings.ContainsRune(path, 0) {
		return nil, false
	}
	fi, err := os.Stat(path)
	if err != nil || !isRegularBoundedFile(fi) {
		return nil, false
	}
	f, err := openLocalRegular(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !isRegularBoundedFile(info) {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, toolipc.MaxStream+1))
	if err != nil || len(data) == 0 || len(data) > toolipc.MaxStream {
		return nil, false
	}
	return data, utf8.Valid(data) && !bytes.ContainsRune(data, 0) && strings.TrimSpace(string(data)) != ""
}

func mapFetchError(stderr io.Writer, err error) int {
	if errors.Is(err, toolipc.ErrDenied) {
		return writeErr(stderr, deniedMsg, exitNoPerm)
	}
	return writeErr(stderr, unavailableMsg, exitUnavailable)
}

func readStdinIfRequested(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) ([]byte, int) {
	if !readsStdin(args) {
		return nil, 0
	}
	data, ok := toolipc.ReadInput(ctx, stdin)
	if ctx.Err() != nil {
		return nil, writeErr(stderr, unavailableMsg, exitUnavailable)
	}
	if !ok {
		return nil, writeErr(stderr, "memoh tool: invalid input\n", exitData)
	}
	return data, 0
}

func (call invocation) invokeTool(ctx context.Context, grant toolipc.Grant, timeout time.Duration, input []byte, stdout, stderr io.Writer) int {
	client := workspacev1connect.NewToolServiceClient(newConnectClient(grant, timeout))
	// A dial or TLS failure cannot have run a command. Once a request starts
	// going out, losing the response cannot establish whether it took effect.
	var sent atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	resp, err := client.Run(ctx, &workspacev1.RunRequest{
		ExecutionId: grant.ExecutionID,
		Args:        call.args,
		Stdin:       input,
		WorkspaceId: grant.WorkspaceID,
		TenantId:    grant.TenantID,
	})
	if err != nil || !validResponse(resp) {
		return call.rpcError(stderr, err, sent.Load())
	}
	return call.writeResponse(resp, stdout, stderr)
}

func (call invocation) writeResponse(resp *workspacev1.RunResponse, stdout, stderr io.Writer) int {
	code := int(resp.GetExitCode())
	// Negative probes and query diagnostics are receipts, not transport errors.
	if code != 0 && (code != 1 || call.path != agentcli.ProviderTest && call.path != agentcli.SessionSQL) {
		return call.writeFailure(resp, stderr)
	}
	if call.path != "" && (len(resp.GetStderr()) != 0 || !validReceipt(resp.GetStdout())) {
		return call.unconfirmed(stderr)
	}
	if !toolipc.WriteStream(stdout, resp.GetStdout()) {
		return exitUnavailable
	}
	return code
}

func (call invocation) writeFailure(resp *workspacev1.RunResponse, stderr io.Writer) int {
	code := int(resp.GetExitCode())
	switch code {
	case exitNoPerm:
		return writeErr(stderr, deniedMsg, exitNoPerm)
	case exitUsage:
		return writeErr(stderr, usageMsg, exitUsage)
	case exitData:
		if call.rejected != "" && len(resp.GetStdout()) == 0 && string(resp.GetStderr()) == call.rejected {
			return writeErr(stderr, call.rejected, exitData)
		}
		return writeErr(stderr, "memoh tool: invalid input\n", exitData)
	case exitUnavailable:
		// Accept only the exact server marker for this kind of operation.
		if call.unknown != "" && len(resp.GetStdout()) == 0 && string(resp.GetStderr()) == call.unknown {
			return call.unconfirmed(stderr)
		}
		return writeErr(stderr, backendFailedMsg, exitUnavailable)
	}
	return writeErr(stderr, backendFailedMsg, exitUnavailable)
}

func (call invocation) rpcError(stderr io.Writer, err error, sent bool) int {
	if e, ok := errors.AsType[*connectrpc.Error](err); ok {
		switch e.Code() {
		case connectrpc.CodeUnauthenticated:
			return writeErr(stderr, unauthenticatedMsg, exitNoPerm)
		case connectrpc.CodePermissionDenied:
			return writeErr(stderr, deniedMsg, exitNoPerm)
		case connectrpc.CodeInvalidArgument:
			return writeErr(stderr, usageMsg, exitUsage)
		case connectrpc.CodeResourceExhausted, connectrpc.CodeDeadlineExceeded, connectrpc.CodeCanceled:
			if sent && call.unknown != "" {
				return call.unconfirmed(stderr)
			}
			return writeErr(stderr, unavailableMsg, exitUnavailable)
		default:
		}
	}
	if sent {
		return call.unconfirmed(stderr)
	}
	return writeErr(stderr, unavailableMsg, exitUnavailable)
}

func (call invocation) unconfirmed(stderr io.Writer) int {
	if call.unknown == toolipc.CommandOutcomeUnknown && call.messageID != "" {
		return writeErr(stderr, "Command outcome unknown (message_id="+call.messageID+").\n", exitUnavailable)
	}
	if call.unknown != "" {
		return writeErr(stderr, call.unknown, exitUnavailable)
	}
	return writeErr(stderr, backendFailedMsg, exitUnavailable)
}

func validReceipt(data []byte) bool {
	return len(data) >= 3 && data[len(data)-1] == '\n' &&
		(data[0] == '{' || data[0] == '[') && jsontext.Value(data).IsValid()
}

func newConnectClient(grant toolipc.Grant, timeout time.Duration) *connectrpc.Client {
	hc := &http.Client{
		Timeout:   timeout,
		Transport: bearerTransport{next: selectTransport(grant.BaseURL), credential: grant.Credential},
		// Never follow redirects with the terminal credential.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return connectrpc.NewClient(connecthttp.NewTransport(hc, grant.BaseURL, connecthttp.WithReadMaxBytes(maxResponseBytes)))
}

func selectTransport(baseURL string) http.RoundTripper {
	rt := clikit.NewTransport(baseURL)
	tr, ok := rt.(*http.Transport)
	if !ok {
		return rt
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(baseURL)), "https://") {
		// Loopback HTTP traffic must not go through a proxy with the credential.
		tr.Proxy = nil
	}
	return tr
}

func validResponse(resp *workspacev1.RunResponse) bool {
	if resp == nil {
		return false
	}
	code := resp.GetExitCode()
	return code >= 0 && code <= 255 && len(resp.GetStdout()) <= toolipc.MaxStream && len(resp.GetStderr()) <= toolipc.MaxStream
}

func writeErr(stderr io.Writer, msg string, code int) int {
	_, _ = io.WriteString(stderr, msg)
	return code
}

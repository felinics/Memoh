// Package toolclient executes memoh tool commands directly against ToolService
// using a restricted credential fetched over the terminal's local IPC socket.
package toolclient

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	connectrpc "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
)

const (
	exitUsage       = 64
	exitData        = 65
	exitUnavailable = 69
	exitNoPerm      = 77

	maxResponseBytes = 256 << 10
	unavailableMsg   = "memoh tool is unavailable\n"
	deniedMsg        = "Tool access denied.\n"
)

type bearerTransport struct {
	next       http.RoundTripper
	credential string
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.credential)
	return t.next.RoundTrip(req)
}

// Run fetches the calling terminal's restricted credential over local IPC and
// invokes ToolService.Run directly without consulting the login CLI.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return run(ctx, args, stdin, stdout, stderr, os.Getenv)
}

func run(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	getenv func(string) string,
) int {
	if !toolipc.ValidArgs(args) {
		return writeErr(stderr, "Usage: memoh tool <command> [arguments]\n", exitUsage)
	}
	socket := getenv(toolipc.SocketEnv)
	if !toolipc.ValidSocketPath(socket) || ctx.Err() != nil {
		return writeErr(stderr, unavailableMsg, exitUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, toolipc.Timeout)
	defer cancel()

	grant, err := toolipc.Fetch(ctx, socket)
	if err != nil {
		return mapFetchError(stderr, err)
	}
	input, code := readStdinIfRequested(ctx, args, stdin, stderr)
	if code != 0 {
		return code
	}
	return invokeTool(ctx, grant, args, input, stdout, stderr)
}

func mapFetchError(stderr io.Writer, err error) int {
	if errors.Is(err, toolipc.ErrDenied) {
		return writeErr(stderr, deniedMsg, exitNoPerm)
	}
	return writeErr(stderr, unavailableMsg, exitUnavailable)
}

func readStdinIfRequested(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) ([]byte, int) {
	if !slices.Contains(args, "--stdin") {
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

func invokeTool(ctx context.Context, grant toolipc.Grant, args []string, input []byte, stdout, stderr io.Writer) int {
	client := workspacev1connect.NewToolServiceClient(newConnectClient(grant))
	resp, err := client.Run(ctx, &workspacev1.RunRequest{
		ExecutionId: grant.ExecutionID,
		Args:        args,
		Stdin:       input,
		WorkspaceId: grant.WorkspaceID,
		TenantId:    grant.TenantID,
	})
	if err != nil {
		return mapRPCError(ctx, stderr, err)
	}
	if ctx.Err() != nil || !validResponse(resp) {
		return writeErr(stderr, unavailableMsg, exitUnavailable)
	}
	if !toolipc.WriteStream(stdout, resp.GetStdout()) || !toolipc.WriteStream(stderr, resp.GetStderr()) {
		return exitUnavailable
	}
	return int(resp.GetExitCode())
}

func newConnectClient(grant toolipc.Grant) *connectrpc.Client {
	hc := &http.Client{
		Timeout:   toolipc.Timeout,
		Transport: bearerTransport{next: selectTransport(grant.BaseURL), credential: grant.Credential},
		// Never follow redirects with the terminal credential.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return connectrpc.NewClient(connecthttp.NewTransport(hc, grant.BaseURL, connecthttp.WithReadMaxBytes(maxResponseBytes)))
}

func selectTransport(baseURL string) http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}
	tr := base.Clone()
	if strings.HasPrefix(baseURL, "https://") {
		tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13}
		return tr
	}
	// Loopback HTTP traffic must not go through a proxy with the credential.
	tr.Proxy = nil
	return tr
}

func mapRPCError(ctx context.Context, stderr io.Writer, err error) int {
	if ctx.Err() == nil {
		if connectErr, ok := errors.AsType[*connectrpc.Error](err); ok {
			code := connectErr.Code()
			if code == connectrpc.CodeUnauthenticated || code == connectrpc.CodePermissionDenied {
				return writeErr(stderr, deniedMsg, exitNoPerm)
			}
		}
	}
	return writeErr(stderr, unavailableMsg, exitUnavailable)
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

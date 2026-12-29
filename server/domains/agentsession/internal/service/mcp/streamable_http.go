package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
)

const (
	headerMCPProtocolVersion = "Mcp-Protocol-Version"
	headerMCPSessionID       = "Mcp-Session-Id"
	httpCloseSessionTimeout  = 3 * time.Second
)

type streamableHTTPClient struct {
	client    *http.Client
	url       string
	headers   http.Header
	sessionID string
}

func newStreamableHTTPClient(
	httpClient *http.Client,
	rawURL string,
	secrets domain.MCPSecrets,
	allowInsecure bool,
) (*rpcClient, error) {
	if err := httpclient.ValidateExternalURL(rawURL, allowInsecure); err != nil {
		return nil, errors.New("mcp: streamable HTTP URL rejected")
	}
	headers := make(http.Header)
	for k, v := range secrets.Headers {
		headers.Set(k, v)
	}
	if secrets.BearerToken != "" && headers.Get("Authorization") == "" {
		headers.Set("Authorization", "Bearer "+secrets.BearerToken)
	}
	headers.Set(headerMCPProtocolVersion, mcpProtocolVersion)
	c := &streamableHTTPClient{client: httpClient, url: rawURL, headers: headers}
	return &rpcClient{exchange: c.post, closeSession: c.closeSession}, nil
}

func (c *streamableHTTPClient) request(ctx context.Context, method string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url, body)
	if err != nil {
		return nil, errors.New("mcp: invalid HTTP request")
	}
	req.Header = c.headers.Clone()
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if c.sessionID != "" {
		req.Header.Set(headerMCPSessionID, c.sessionID)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("mcp: HTTP request failed")
	}
	return resp, nil
}

func (c *streamableHTTPClient) post(ctx context.Context, payload []byte, id int64, budget *responseBudget) (jsontext.Value, error) {
	resp, err := c.request(ctx, http.MethodPost, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp: HTTP status %d", resp.StatusCode)
	}
	if id == 0 {
		if resp.StatusCode != http.StatusAccepted {
			return nil, errors.New("mcp: notification not accepted")
		}
		return nil, nil
	}
	if sid := strings.TrimSpace(resp.Header.Get(headerMCPSessionID)); sid != "" {
		if c.sessionID != "" && sid != c.sessionID {
			return nil, errors.New("mcp: HTTP session ID changed")
		}
		c.sessionID = sid
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, errors.New("mcp: invalid HTTP content type")
	}
	switch mediaType {
	case "text/event-stream":
		return parseSSERPCResponse(resp.Body, id, budget)
	case "application/json":
		return readJSONResponse(resp.Body, id, budget)
	default:
		return nil, errors.New("mcp: unsupported HTTP content type")
	}
}

func (c *streamableHTTPClient) closeSession(ctx context.Context) {
	if c.sessionID == "" {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), httpCloseSessionTimeout)
	defer cancel()
	resp, err := c.request(closeCtx, http.MethodDelete, nil)
	c.sessionID = ""
	if err == nil {
		_ = resp.Body.Close()
	}
}

func readJSONResponse(r io.Reader, id int64, budget *responseBudget) (jsontext.Value, error) {
	body, err := io.ReadAll(io.LimitReader(r, int64(maxMCPBodyBytes-budget.bytes)+1))
	if err != nil {
		return nil, errors.New("mcp: HTTP response read failed")
	}
	budget.bytes += len(body)
	if budget.bytes > maxMCPBodyBytes {
		return nil, errResponseSize
	}
	result, err := decodeRPCFrame(body, id)
	if err == nil && result == nil {
		return nil, errInvalidFrame
	}
	return result, err
}

// Count all wire bytes, including comments and CRLF, before dispatching an
// event. A truncated stream must never turn a partial event into a reply.
func parseSSERPCResponse(r io.Reader, id int64, budget *responseBudget) (jsontext.Value, error) {
	reader := bufio.NewReader(io.LimitReader(r, int64(maxMCPBodyBytes-budget.bytes)+1))
	var event bytes.Buffer
	for budget.frames < maxResponseFrames {
		line, err := reader.ReadBytes('\n')
		budget.bytes += len(line)
		if budget.bytes > maxMCPBodyBytes {
			return nil, errResponseSize
		}
		if err != nil {
			return nil, errors.New("mcp: incomplete SSE response")
		}
		line = bytes.TrimSuffix(line[:len(line)-1], []byte("\r"))
		if len(line) != 0 {
			appendSSEData(&event, line)
			continue
		}
		budget.frames++
		if event.Len() == 0 {
			continue
		}
		result, decodeErr := decodeRPCFrame(event.Bytes(), id)
		if decodeErr != nil || result != nil {
			return result, decodeErr
		}
		event.Reset()
	}
	return nil, errFrameLimit
}

func appendSSEData(event *bytes.Buffer, line []byte) {
	field, value, _ := bytes.Cut(line, []byte(":"))
	if string(field) == "data" {
		event.Write(bytes.TrimPrefix(value, []byte(" ")))
		event.WriteByte('\n')
	}
}

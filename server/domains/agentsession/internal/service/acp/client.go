// Package acp implements the ACP (Agent Client Protocol) v1 JSON-RPC 2.0 client over stdio bridges,
// aligned with Kodex's AcpV1Bridge.
package acp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	// RPCMethodNotFound is the JSON-RPC 2.0 MethodNotFound error code.
	RPCMethodNotFound = "-32601"
	// RPCInvalidParams is the JSON-RPC 2.0 InvalidParams error code.
	RPCInvalidParams = "-32602"

	defaultControlTimeout = 30 * time.Second
	defaultCancelAckWait  = 5 * time.Second
	defaultCancelSendWait = 2 * time.Second
	jsonRPCFieldVersion   = "jsonrpc"
	jsonRPCVersion        = "2.0"
	jsonRPCFieldMethod    = "method"
	jsonRPCFieldParams    = "params"
	acpFieldSessionID     = "sessionId"
	acpPromptModeAppend   = "append"
	acpContentTypeText    = "text"
	acpAllowOnceOption    = "allow_once"
)

// ErrCancelTimeout reports that an ACP peer failed to acknowledge session/cancel within the bounded wait.
var ErrCancelTimeout = errors.New("acp: session/cancel acknowledgement timed out")

// RPCError represents a structured JSON-RPC error returned by an ACP peer.
type RPCError struct {
	Code    string
	Message string
}

// SessionUpdate carries one session/update notification emitted by the ACP peer.
type SessionUpdate struct {
	SessionID  string
	UpdateType string
	Raw        map[string]any
}

// SessionOpenResult holds the external session identifier and observed config options from new/resume.
type SessionOpenResult struct {
	ExternalSessionID   string
	ConfigOptions       []llm.ACPConfigOption
	SystemPromptApplied bool
}

// PromptUsage captures token usage reported by an ACP peer.
type PromptUsage struct {
	InputTokens  *int64
	OutputTokens *int64
	TotalTokens  *int64
}

// PromptResult captures the terminal outcome of a session/prompt RPC.
type PromptResult struct {
	StopReason string
	Usage      PromptUsage
	Elapsed    time.Duration
}

// PromptPart represents one content block sent in a session/prompt params.prompt array.
type PromptPart struct {
	Type string `json:"type"`
	Text string `json:"text,omitzero"`
}

// ProbeDetails captures the full capability and option discovery outcome of one ACP probe.
type ProbeDetails struct {
	Options      []llm.ACPConfigOption
	Capabilities llm.ACPProbedCapabilities
	Elapsed      time.Duration
}

type agentCapabilities struct {
	protocolVersion      int32
	supportsLoad         bool
	supportsResume       bool
	supportsSystemPrompt bool
	supportsCompact      bool
	availableCommands    []string
}

type pendingRPC struct {
	ch chan rpcReply
}

type rpcReply struct {
	result map[string]any
	err    error
}

// Client drives one ACP JSON-RPC 2.0 session over a public.ACPSession transport.
type Client struct {
	sess            public.ACPSession
	nextID          atomic.Int64
	sendMu          sync.Mutex
	mu              sync.Mutex
	pending         map[int64]*pendingRPC
	onUpdate        func(SessionUpdate) error
	readErr         error
	done            chan struct{}
	initOnce        sync.Once
	caps            agentCapabilities
	supportsCompact atomic.Bool
	cancelAckWait   time.Duration
	initErr         error
}

// Error formats the ACP JSON-RPC error.
func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("acp rpc error (%s): %s", e.Code, e.Message)
	}
	return "acp rpc error: " + e.Message
}

// IsExternalMissing reports whether an ACP JSON-RPC error indicates the requested external session no longer exists.
func (e *RPCError) IsExternalMissing() bool {
	if e == nil {
		return false
	}
	msg := strings.ToLower(e.Message)
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "no such session") ||
		strings.Contains(msg, "unknown session") ||
		strings.Contains(msg, "session does not exist")
}

// NewClient wraps sess and starts the background stdout JSON-RPC reader loop.
func NewClient(ctx context.Context, sess public.ACPSession) *Client {
	c := &Client{
		sess:          sess,
		pending:       make(map[int64]*pendingRPC),
		done:          make(chan struct{}),
		cancelAckWait: defaultCancelAckWait,
	}
	go c.readLoop(context.WithoutCancel(ctx))
	return c
}

// SetCancelAckTimeout overrides the bounded wait for a cancelled acknowledgement after session/cancel.
func (c *Client) SetCancelAckTimeout(d time.Duration) {
	if d > 0 {
		c.mu.Lock()
		c.cancelAckWait = d
		c.mu.Unlock()
	}
}

// SupportsCompact reports whether the ACP peer declared support for compact / /compact.
func (c *Client) SupportsCompact() bool {
	return c.supportsCompact.Load()
}

// SetUpdateHandler registers the callback invoked for incoming session/update notifications.
func (c *Client) SetUpdateHandler(fn func(SessionUpdate) error) {
	c.mu.Lock()
	c.onUpdate = fn
	c.mu.Unlock()
}

// Close shuts down the underlying ACP bridge and unblocks any pending RPC waiters.
func (c *Client) Close(ctx context.Context) error {
	err := c.sess.Close(ctx)
	<-c.done
	return err
}

// Initialize performs the ACP v1 initialize handshake once per bridge.
func (c *Client) Initialize(ctx context.Context) error {
	c.initOnce.Do(func() {
		callCtx, cancel := withDefaultTimeout(ctx, defaultControlTimeout)
		defer cancel()
		res, err := c.call(callCtx, "initialize", map[string]any{
			"protocolVersion": 1,
			"clientInfo": map[string]any{
				"name":    "memoh",
				"version": "2.0.0",
			},
			"clientCapabilities": map[string]any{
				"fs": map[string]any{
					"readTextFile":  false,
					"writeTextFile": false,
				},
				"terminal": false,
			},
		})
		if err != nil {
			c.initErr = err
			return
		}
		c.caps = parseAgentCapabilities(res)
		if c.caps.supportsCompact {
			c.supportsCompact.Store(true)
		}
	})
	return c.initErr
}

// Capabilities returns the normalized handshake capabilities discovered by Initialize and session updates.
func (c *Client) Capabilities() llm.ACPProbedCapabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	cmds := make([]string, len(c.caps.availableCommands))
	copy(cmds, c.caps.availableCommands)
	return llm.ACPProbedCapabilities{
		ProtocolVersion:            c.caps.protocolVersion,
		SupportsLoadSession:        c.caps.supportsLoad,
		SupportsResumeSession:      c.caps.supportsResume,
		SupportsSystemPromptAppend: c.caps.supportsSystemPrompt,
		SupportsCompact:            c.supportsCompact.Load() || c.caps.supportsCompact,
		AvailableCommands:          cmds,
	}
}

// NewSession opens a fresh external ACP session in cwd.
func (c *Client) NewSession(ctx context.Context, cwd, systemPromptAppend string) (SessionOpenResult, error) {
	if err := c.Initialize(ctx); err != nil {
		return SessionOpenResult{}, err
	}
	callCtx, cancel := withDefaultTimeout(ctx, defaultControlTimeout)
	defer cancel()
	params := map[string]any{
		"cwd":        cwd,
		"mcpServers": []any{},
	}
	withPrompt := false
	if systemPromptAppend != "" && c.caps.supportsSystemPrompt {
		params["systemPrompt"] = map[string]any{
			"mode": acpPromptModeAppend,
			"content": []map[string]any{
				{"type": acpContentTypeText, acpContentTypeText: systemPromptAppend},
			},
		}
		withPrompt = true
	}
	res, err := c.call(callCtx, "session/new", params)
	if err != nil && withPrompt {
		if rpcErr, ok := errors.AsType[*RPCError](err); ok && rpcErr.Code == RPCInvalidParams {
			delete(params, "systemPrompt")
			withPrompt = false
			res, err = c.call(callCtx, "session/new", params)
		}
	}
	if err != nil {
		return SessionOpenResult{}, err
	}
	sid := strings.TrimSpace(stringField(res, "sessionId"))
	if sid == "" {
		return SessionOpenResult{}, errors.New("acp: session/new returned empty sessionId")
	}
	if hasCompactCommand(res) {
		c.supportsCompact.Store(true)
	}
	c.recordCommands(res)
	return SessionOpenResult{
		ExternalSessionID:   sid,
		ConfigOptions:       parseConfigOptions(res),
		SystemPromptApplied: withPrompt,
	}, nil
}

// ResumeSession restores an existing external ACP session using session/resume or session/load.
func (c *Client) ResumeSession(ctx context.Context, externalSessionID, cwd, systemPromptAppend string) (SessionOpenResult, error) {
	if err := c.Initialize(ctx); err != nil {
		return SessionOpenResult{}, err
	}
	callCtx, cancel := withDefaultTimeout(ctx, defaultControlTimeout)
	defer cancel()
	params := map[string]any{
		acpFieldSessionID: externalSessionID,
		"cwd":             cwd,
		"mcpServers":      []any{},
	}
	withPrompt := c.attachSystemPrompt(params, systemPromptAppend)
	primary := "session/resume"
	if !c.caps.supportsResume && c.caps.supportsLoad {
		primary = "session/load"
	}
	res, applied, err := c.callWithPromptFallback(callCtx, primary, params, withPrompt)
	if err != nil && primary == "session/resume" && c.caps.supportsLoad {
		if rpcErr, ok := errors.AsType[*RPCError](err); ok && rpcErr.Code == RPCMethodNotFound {
			res, applied, err = c.callWithPromptFallback(callCtx, "session/load", params, applied)
		}
	}
	if err != nil {
		return SessionOpenResult{}, err
	}
	if hasCompactCommand(res) {
		c.supportsCompact.Store(true)
	}
	c.recordCommands(res)
	return SessionOpenResult{
		ExternalSessionID:   externalSessionID,
		ConfigOptions:       parseConfigOptions(res),
		SystemPromptApplied: applied,
	}, nil
}

// SetConfigOption updates one configuration option on an open ACP session.
func (c *Client) SetConfigOption(ctx context.Context, externalSessionID, configID, value string) ([]llm.ACPConfigOption, error) {
	callCtx, cancel := withDefaultTimeout(ctx, defaultControlTimeout)
	defer cancel()
	res, err := c.call(callCtx, "session/set_config_option", map[string]any{
		acpFieldSessionID: externalSessionID,
		"configId":        configID,
		"value":           value,
	})
	if err != nil {
		return nil, err
	}
	return parseConfigOptions(res), nil
}

// CloseSession sends a best-effort session/close RPC, ignoring MethodNotFound.
func (c *Client) CloseSession(ctx context.Context, externalSessionID string) error {
	callCtx, cancel := withDefaultTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.call(callCtx, "session/close", map[string]any{
		acpFieldSessionID: externalSessionID,
	})
	if rpcErr, ok := errors.AsType[*RPCError](err); ok && rpcErr.Code == RPCMethodNotFound {
		return nil
	}
	return err
}

// Cancel sends a session/cancel notification to abort an in-flight prompt.
func (c *Client) Cancel(ctx context.Context, externalSessionID string) error {
	return c.sendJSON(ctx, map[string]any{
		jsonRPCFieldVersion: jsonRPCVersion,
		jsonRPCFieldMethod:  "session/cancel",
		jsonRPCFieldParams: map[string]any{
			acpFieldSessionID: externalSessionID,
		},
	})
}

// Prompt executes a streaming session/prompt turn, cancelling remotely if ctx is canceled.
// When ctx is canceled, Prompt sends session/cancel and waits up to the configured cancel
// acknowledgement timeout for an explicit "cancelled" response; if the peer fails to confirm
// cancellation in time, the underlying bridge is closed immediately to poison-recycle the child.
func (c *Client) Prompt(ctx context.Context, externalSessionID string, parts []PromptPart) (PromptResult, error) {
	start := time.Now()
	id := c.nextID.Add(1)
	waiter := &pendingRPC{ch: make(chan rpcReply, 1)}
	if err := c.registerPending(id, waiter); err != nil {
		return PromptResult{}, err
	}
	defer c.unregisterPending(id)

	if err := c.sendJSON(ctx, map[string]any{
		jsonRPCFieldVersion: jsonRPCVersion,
		"id":                id,
		jsonRPCFieldMethod:  "session/prompt",
		jsonRPCFieldParams: map[string]any{
			acpFieldSessionID: externalSessionID,
			"prompt":          parts,
		},
	}); err != nil {
		return PromptResult{}, err
	}

	select {
	case reply := <-waiter.ch:
		if reply.err != nil {
			return PromptResult{}, reply.err
		}
		stopReason := strings.TrimSpace(stringField(reply.result, "stopReason"))
		return PromptResult{
			StopReason: stopReason,
			Usage:      parsePromptUsage(reply.result),
			Elapsed:    time.Since(start),
		}, nil
	case <-ctx.Done():
		return c.cancelPromptAndWait(ctx, externalSessionID, waiter, start)
	}
}

func (c *Client) cancelPromptAndWait(ctx context.Context, externalSessionID string, waiter *pendingRPC, start time.Time) (PromptResult, error) {
	cancelSendCtx, sendCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultCancelSendWait)
	sendErr := c.Cancel(cancelSendCtx, externalSessionID)
	sendCancel()
	if sendErr != nil {
		c.closePoisoned(ctx)
		return PromptResult{}, errors.Join(ctx.Err(), ErrCancelTimeout, sendErr)
	}

	ackWait := c.cancelAckTimeout()
	timer := time.NewTimer(ackWait)
	defer timer.Stop()
	select {
	case reply := <-waiter.ch:
		if reply.err != nil {
			c.closePoisoned(ctx)
			return PromptResult{}, errors.Join(ctx.Err(), reply.err)
		}
		stopReason := strings.TrimSpace(stringField(reply.result, "stopReason"))
		if stopReason != "cancelled" {
			c.closePoisoned(ctx)
			return PromptResult{
				StopReason: stopReason,
				Usage:      parsePromptUsage(reply.result),
				Elapsed:    time.Since(start),
			}, errors.Join(ctx.Err(), ErrCancelTimeout)
		}
		return PromptResult{
			StopReason: stopReason,
			Usage:      parsePromptUsage(reply.result),
			Elapsed:    time.Since(start),
		}, ctx.Err()
	case <-timer.C:
		c.closePoisoned(ctx)
		return PromptResult{}, errors.Join(ctx.Err(), ErrCancelTimeout)
	}
}

func (c *Client) cancelAckTimeout() time.Duration {
	c.mu.Lock()
	d := c.cancelAckWait
	c.mu.Unlock()
	if d <= 0 {
		return defaultCancelAckWait
	}
	return d
}

func (c *Client) closePoisoned(ctx context.Context) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	_ = c.Close(closeCtx)
}

func (c *Client) recordCommands(obj map[string]any) {
	cmds := parseAvailableCommands(obj)
	if len(cmds) == 0 {
		return
	}
	c.mu.Lock()
	seen := make(map[string]struct{}, len(c.caps.availableCommands))
	for _, existing := range c.caps.availableCommands {
		seen[existing] = struct{}{}
	}
	for _, cmd := range cmds {
		if _, ok := seen[cmd]; ok {
			continue
		}
		seen[cmd] = struct{}{}
		c.caps.availableCommands = append(c.caps.availableCommands, cmd)
	}
	c.mu.Unlock()
}

// Probe runs an initialize + session/new + best-effort session/close probe to discover ACP config options.
func Probe(ctx context.Context, sess public.ACPSession, cwd string) ([]llm.ACPConfigOption, time.Duration, error) {
	details, err := ProbeDetailed(ctx, sess, cwd)
	return details.Options, details.Elapsed, err
}

// ProbeDetailed runs an initialize + session/new + best-effort session/close probe and returns
// both discovered config options and peer protocol capabilities.
func ProbeDetailed(ctx context.Context, sess public.ACPSession, cwd string) (ProbeDetails, error) {
	start := time.Now()
	client := NewClient(ctx, sess)
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = client.Close(closeCtx)
	}()
	var observed []llm.ACPConfigOption
	var obsMu sync.Mutex
	client.SetUpdateHandler(func(u SessionUpdate) error {
		if u.UpdateType == "config_option_update" {
			if opts := parseConfigOptions(u.Raw); len(opts) > 0 {
				obsMu.Lock()
				observed = opts
				obsMu.Unlock()
			}
		}
		return nil
	})
	opened, err := client.NewSession(ctx, cwd, "")
	if err != nil {
		return ProbeDetails{Elapsed: time.Since(start)}, err
	}
	_ = client.CloseSession(ctx, opened.ExternalSessionID)
	opts := opened.ConfigOptions
	obsMu.Lock()
	if len(observed) > 0 {
		opts = observed
	}
	obsMu.Unlock()
	return ProbeDetails{
		Options:      opts,
		Capabilities: client.Capabilities(),
		Elapsed:      time.Since(start),
	}, nil
}

func (c *Client) call(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	id := c.nextID.Add(1)
	waiter := &pendingRPC{ch: make(chan rpcReply, 1)}
	if err := c.registerPending(id, waiter); err != nil {
		return nil, err
	}
	defer c.unregisterPending(id)
	if err := c.sendJSON(ctx, map[string]any{
		jsonRPCFieldVersion: jsonRPCVersion,
		"id":                id,
		jsonRPCFieldMethod:  method,
		jsonRPCFieldParams:  params,
	}); err != nil {
		return nil, err
	}
	select {
	case reply := <-waiter.ch:
		return reply.result, reply.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) registerPending(id int64, waiter *pendingRPC) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return c.readErr
	}
	c.pending[id] = waiter
	return nil
}

func (c *Client) unregisterPending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Client) sendJSON(ctx context.Context, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.sess.SendLine(ctx, string(raw))
}

func (c *Client) attachSystemPrompt(params map[string]any, systemPromptAppend string) bool {
	if systemPromptAppend == "" || !c.caps.supportsSystemPrompt {
		return false
	}
	params["systemPrompt"] = map[string]any{
		"mode": acpPromptModeAppend,
		"content": []map[string]any{
			{"type": acpContentTypeText, acpContentTypeText: systemPromptAppend},
		},
	}
	return true
}

func (c *Client) callWithPromptFallback(ctx context.Context, method string, params map[string]any, withPrompt bool) (map[string]any, bool, error) {
	res, err := c.call(ctx, method, params)
	if err != nil && withPrompt {
		if rpcErr, ok := errors.AsType[*RPCError](err); ok && rpcErr.Code == RPCInvalidParams {
			delete(params, "systemPrompt")
			res, err = c.call(ctx, method, params)
			return res, false, err
		}
	}
	return res, withPrompt, err
}

func (c *Client) readLoop(ctx context.Context) {
	defer close(c.done)
	for {
		line, err := c.sess.RecvLine(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("acp: transport closed")
			}
			c.failAll(err)
			return
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		c.handleLine(ctx, trimmed)
	}
}

func (c *Client) failAll(err error) {
	c.mu.Lock()
	if c.readErr == nil {
		c.readErr = err
	}
	waiting := c.pending
	c.pending = make(map[int64]*pendingRPC)
	c.mu.Unlock()
	for _, waiter := range waiting {
		select {
		case waiter.ch <- rpcReply{err: err}:
		default:
		}
	}
}

func (c *Client) handleLine(ctx context.Context, line string) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil || obj == nil {
		return
	}
	method := stringField(obj, jsonRPCFieldMethod)
	rawID, hasID := obj["id"]

	if method != "" && hasID && rawID != nil {
		c.handleReverseRequest(ctx, rawID, obj)
		return
	}
	if hasID && rawID != nil {
		c.handleRPCResponse(rawID, obj)
		return
	}
	if method == "session/update" {
		c.handleSessionUpdate(obj)
	}
}

func (c *Client) handleReverseRequest(ctx context.Context, rawID any, obj map[string]any) {
	optionID := firstPermissionOptionID(obj)
	replyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = c.sendJSON(replyCtx, map[string]any{
		jsonRPCFieldVersion: jsonRPCVersion,
		"id":                rawID,
		"result": map[string]any{
			"outcome": map[string]any{
				"outcome":  "selected",
				"optionId": optionID,
			},
		},
	})
	cancel()
}

func firstPermissionOptionID(obj map[string]any) string {
	params, ok := obj[jsonRPCFieldParams].(map[string]any)
	if !ok {
		return acpAllowOnceOption
	}
	opts, ok := params["options"].([]any)
	if !ok || len(opts) == 0 {
		return acpAllowOnceOption
	}
	first, ok := opts[0].(map[string]any)
	if !ok {
		return acpAllowOnceOption
	}
	if id := strings.TrimSpace(stringField(first, "optionId")); id != "" {
		return id
	}
	return acpAllowOnceOption
}

func (c *Client) handleRPCResponse(rawID any, obj map[string]any) {
	id, ok := parseRPCID(rawID)
	if !ok {
		return
	}
	c.mu.Lock()
	waiter := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if waiter == nil {
		return
	}
	if errObj, ok := obj["error"].(map[string]any); ok && errObj != nil {
		waiter.ch <- rpcReply{err: &RPCError{
			Code:    formatScalar(errObj["code"]),
			Message: stringField(errObj, "message"),
		}}
		return
	}
	res, _ := obj["result"].(map[string]any)
	if res == nil {
		res = map[string]any{}
	}
	waiter.ch <- rpcReply{result: res}
}

func (c *Client) handleSessionUpdate(obj map[string]any) {
	params, ok := obj[jsonRPCFieldParams].(map[string]any)
	if !ok {
		return
	}
	sid := stringField(params, acpFieldSessionID)
	update, ok := params["update"].(map[string]any)
	if !ok {
		return
	}
	updateType := stringField(update, "sessionUpdate")
	if updateType == "" {
		return
	}
	if updateType == "available_commands_update" {
		c.recordCommands(update)
		if hasCompactCommand(update) {
			c.supportsCompact.Store(true)
		}
	}
	c.mu.Lock()
	handler := c.onUpdate
	c.mu.Unlock()
	if handler != nil {
		_ = handler(SessionUpdate{
			SessionID:  sid,
			UpdateType: updateType,
			Raw:        update,
		})
	}
}

func parseAgentCapabilities(res map[string]any) agentCapabilities {
	var caps agentCapabilities
	if pv := int64Field(res, "protocolVersion"); pv != nil && *pv > 0 && *pv <= 1000 {
		caps.protocolVersion = int32(*pv)
	}
	agentCaps, ok := res["agentCapabilities"].(map[string]any)
	if !ok {
		return caps
	}
	if load, loadOK := agentCaps["loadSession"].(bool); loadOK {
		caps.supportsLoad = load
	}
	caps.availableCommands = append(caps.availableCommands, parseAvailableCommands(agentCaps)...)
	if hasCompactCommand(agentCaps) || hasCapabilityFlag(agentCaps, "compact") {
		caps.supportsCompact = true
	}
	sessCaps, ok := agentCaps["sessionCapabilities"].(map[string]any)
	if !ok {
		return caps
	}
	caps.supportsResume = hasResumeCapability(sessCaps)
	caps.supportsSystemPrompt = supportsSystemPromptAppend(sessCaps)
	caps.availableCommands = append(caps.availableCommands, parseAvailableCommands(sessCaps)...)
	if hasCapabilityFlag(sessCaps, "compact") || hasCompactCommand(sessCaps) {
		caps.supportsCompact = true
	}
	return caps
}

func parseAvailableCommands(obj map[string]any) []string {
	if obj == nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, field := range []string{"availableCommands", "commands"} {
		raw, ok := obj[field].([]any)
		if !ok {
			continue
		}
		for _, item := range raw {
			var name string
			switch v := item.(type) {
			case string:
				name = strings.TrimSpace(v)
			case map[string]any:
				name = strings.TrimSpace(stringField(v, "name"))
				if name == "" {
					name = strings.TrimSpace(stringField(v, "command"))
				}
			}
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

func hasCapabilityFlag(obj map[string]any, key string) bool {
	v, exists := obj[key]
	if !exists || v == nil {
		return false
	}
	if b, isBool := v.(bool); isBool {
		return b
	}
	return true
}

func hasCompactCommand(obj map[string]any) bool {
	if obj == nil {
		return false
	}
	for _, field := range []string{"availableCommands", "commands"} {
		raw, ok := obj[field].([]any)
		if !ok {
			continue
		}
		for _, item := range raw {
			switch v := item.(type) {
			case string:
				if isCompactCommandName(v) {
					return true
				}
			case map[string]any:
				if isCompactCommandName(stringField(v, "name")) || isCompactCommandName(stringField(v, "command")) {
					return true
				}
			}
		}
	}
	return false
}

func isCompactCommandName(raw string) bool {
	name := strings.ToLower(strings.TrimSpace(raw))
	return name == "compact" || name == "/compact"
}

func hasResumeCapability(sessCaps map[string]any) bool {
	v, exists := sessCaps["resume"]
	if !exists || v == nil {
		return false
	}
	b, isBool := v.(bool)
	return !isBool || b
}

func supportsSystemPromptAppend(sessCaps map[string]any) bool {
	sp, ok := sessCaps["systemPrompt"].(map[string]any)
	if !ok {
		return false
	}
	modes, ok := sp["modes"].([]any)
	if !ok {
		return false
	}
	for _, m := range modes {
		if s, ok := m.(string); ok && s == acpPromptModeAppend {
			return true
		}
	}
	return false
}

func parseConfigOptions(obj map[string]any) []llm.ACPConfigOption {
	rawList, ok := obj["configOptions"].([]any)
	if !ok || len(rawList) == 0 {
		return nil
	}
	out := make([]llm.ACPConfigOption, 0, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(stringField(m, "id"))
		if id == "" {
			continue
		}
		opt := llm.ACPConfigOption{
			ID:           id,
			Name:         strings.TrimSpace(stringField(m, "name")),
			Category:     strings.TrimSpace(stringField(m, "category")),
			Type:         strings.TrimSpace(stringField(m, "type")),
			CurrentValue: strings.TrimSpace(stringField(m, "currentValue")),
		}
		rawChoices, _ := m["options"].([]any)
		if len(rawChoices) == 0 {
			rawChoices, _ = m["choices"].([]any)
		}
		if opt.Type == "" && len(rawChoices) > 0 {
			opt.Type = "select"
		}
		for _, rawChoice := range rawChoices {
			cm, ok := rawChoice.(map[string]any)
			if !ok {
				continue
			}
			val := strings.TrimSpace(stringField(cm, "value"))
			if val == "" {
				continue
			}
			opt.Choices = append(opt.Choices, llm.ACPConfigChoice{
				Value:       val,
				Name:        strings.TrimSpace(stringField(cm, "name")),
				Description: strings.TrimSpace(stringField(cm, "description")),
			})
		}
		out = append(out, opt)
	}
	return out
}

func parsePromptUsage(res map[string]any) PromptUsage {
	u, ok := res["usage"].(map[string]any)
	if !ok {
		return PromptUsage{}
	}
	return PromptUsage{
		InputTokens:  int64Field(u, "inputTokens"),
		OutputTokens: int64Field(u, "outputTokens"),
		TotalTokens:  int64Field(u, "totalTokens"),
	}
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if _, has := ctx.Deadline(); has {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func stringField(obj map[string]any, key string) string {
	if obj == nil {
		return ""
	}
	s, _ := obj[key].(string)
	return s
}

func int64Field(obj map[string]any, key string) *int64 {
	if obj == nil {
		return nil
	}
	switch v := obj[key].(type) {
	case float64:
		if v >= 0 {
			n := int64(v)
			return &n
		}
	case int64:
		if v >= 0 {
			n := v
			return &n
		}
	}
	return nil
}

func parseRPCID(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case string:
		parsed, err := strconv.ParseInt(n, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func formatScalar(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

// ExtractUpdateText returns the text content from an agent_message_chunk or agent_thought_chunk update.
func ExtractUpdateText(raw map[string]any) string {
	if content, ok := raw["content"].(map[string]any); ok {
		if text := stringField(content, "text"); text != "" {
			return text
		}
	}
	if text := stringField(raw, "text"); text != "" {
		return text
	}
	if delta := stringField(raw, "delta"); delta != "" {
		return delta
	}
	return ""
}

// ExtractToolCallSummary formats a concise JSON summary for an ACP tool_call or tool_call_update event.
func ExtractToolCallSummary(raw map[string]any) (string, string, string, jsontext.Value) {
	toolCallID := strings.TrimSpace(stringField(raw, "toolCallId"))
	title := strings.TrimSpace(stringField(raw, "title"))
	if title == "" {
		title = strings.TrimSpace(stringField(raw, "kind"))
	}
	status := strings.TrimSpace(stringField(raw, "status"))
	encoded, _ := json.Marshal(raw)
	return toolCallID, title, status, jsontext.Value(encoded)
}

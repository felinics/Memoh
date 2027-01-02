package agentcli

import (
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/readbody"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	maxAwaitTimeoutSeconds = math.MaxInt64 / int64(time.Second)
	maxAwaitEvents         = 64
	maxAwaitEventBytes     = 256
	maxAwaitMessageRunes   = 120
	eventAskPrefix         = "ask"
)

var errInvalid = errors.New("invalid command arguments")

// Request contains only the requested operation. The execution supplies all
// authority, including the bound conversation when Target is omitted.
type Request struct {
	CommandID, CompactCommand, RevertCommand                 string
	UntilExclusive                                           int64
	Schema                                                   bool
	Query                                                    string
	Path                                                     string
	Target, MessageID, Provider, Model, Message, Description string
	File, Detail                                             string
	ScheduleID, At, Cron, PageToken, CheckMessageID          string
	Clock, From, To, DelaySeconds                            *int64
	FromPart, ToPart                                         *int32
	Resume, Enabled                                          *bool
	Limit, First, Last                                       int32
	Count                                                    bool
	Types                                                    []string
	ReasoningEffort, ServiceTier                             *string
	ThinkingBudget                                           *int32
	Protocol, Before                                         string
	Body                                                     string
	RevertClock                                              *int64
	CheckMessageIDs                                          []string
	Label, Env, Command, Cwd                                 string
	Args                                                     []string
	Probe                                                    bool
	Scope, TargetScope                                       string
	Cached                                                   bool
	MaxAgeSeconds                                            *int64
	ACPConfigOverrides                                       map[string]string
	ReplaceACPConfigOverrides                                bool
	Timeout                                                  *int64
	Events                                                   []string
	MCPServer, MCPTool, MCPScope, MCPTargetScope             string
	MCPURL, MCPBearer                                        string
	MCPHeaders, MCPEnvVars                                   []string
	MCPDisabled                                              bool
	Parent, Name, Role, ACPClient                            string
	WorkspaceID, WorkingDirectory                            string
	Root, IncludeArchived                                    bool
}

// HasSideEffects reports whether losing the receipt leaves an operation in
// doubt. Every write command and live provider probe can take effect remotely.
func (r *Request) HasSideEffects() bool {
	switch r.Path {
	case ProviderTest, acpClientAdd, acpClientProbe, acpClientDelete, acpClientTransfer,
		MCPAdd, MCPRemove, MCPEnable, MCPDisable, MCPReconnect, MCPTransferScope, MCPToolCall:
		return true
	default:
		return isWritePath(r.Path)
	}
}

// Parse accepts a single managed command without the executable name.
// Never return parser diagnostics: they can contain private arguments.
func Parse(ctx context.Context, args []string) (Request, error) {
	if !toolipc.ValidArgs(args) {
		return Request{}, errInvalid
	}
	args = normalizeManagedArgs(args)
	var req Request
	app := parser(func(_ context.Context, inv *clikit.Invocation) error {
		req = bind(inv)
		if err := req.validate(inv); err != nil {
			return err
		}
		req.resolveSessionAction()
		if autoMessageID(req.Path) && req.MessageID == "" {
			req.MessageID = uuid.NewV7().String()
		}
		return nil
	})
	err := app.Execute(ctx, args)
	if err != nil || req.Path == "" {
		return Request{}, errInvalid
	}
	return req, nil
}

// normalizeManagedArgs maps exact managed command synonyms onto their canonical
// command path before parsing so both share identical validation and permissions.
func normalizeManagedArgs(args []string) []string {
	if len(args) >= 2 && args[0] == agentFlag && args[1] == sqlCommand {
		normalized := slices.Clone(args)
		normalized[0] = sessionFlag
		return normalized
	}
	return args
}

// Resolve only after parsing the public command's own flags and target.
// Both sides of the tool connection then use the same operation and receipts.
func (r *Request) resolveSessionAction() {
	switch r.Path {
	case sessionNew:
		r.Path, r.Root = agentSpawn, true
	case sessionDelegate:
		r.Path, r.Root = agentSpawn, false
	case sessionSend:
		r.Path = SessionSubmit
	case sessionResume:
		r.Path = agentResume
	case sessionCompact:
		r.Path = agentCompact
	case sessionConfigSet:
		r.Path = agentConfigSet
	case sessionUsage:
		r.Path = agentUsage
	case sessionNote:
		r.Path = sessionCommit
	case sessionFail:
		r.Path = agentThrow
	case sessionStop:
		r.Path = stop
	}
}

func parser(run func(context.Context, *clikit.Invocation) error) *clikit.App {
	app := clikit.NewApp("memoh", "")
	app.Strict, app.DisableDefaultGlobalFlags = true, true
	app.Stdin, app.Stdout, app.Stderr = strings.NewReader(""), io.Discard, io.Discard
	app.Getenv = func(string) string { return "" }
	for _, c := range commands {
		node := app.Root
		for name := range strings.SplitSeq(c.path, " ") {
			next := node.Find(name)
			if next == nil {
				next = &clikit.Command{Name: name}
				node.Add(next)
			}
			node = next
		}
		node.Flags, node.Run = c.flags, run
		switch {
		case takesSessionTarget(c.path):
			node.Args = []clikit.ArgSpec{{Name: "id", Required: requiresSessionTarget(c.path)}}
			node.ValidateArgs = validateSessionArgs
		case c.takesID():
			node.Args = []clikit.ArgSpec{{Name: "id", Required: true}}
		case c.takesServer():
			node.Args = []clikit.ArgSpec{{Name: "server", Required: true}}
		case isSessionDirectory(c.path):
			node.Args = []clikit.ArgSpec{{Name: "id", Required: true}}
			node.ValidateArgs = validateSessionTarget
		}
	}
	return app
}

func (r *Request) bindSessionFlags(inv *clikit.Invocation) {
	r.Parent = strings.TrimSpace(inv.String(parentFlag))
	r.Root = inv.Bool(rootFlag)
	r.Name = strings.TrimSpace(inv.String(nameFlag))
	r.Role = strings.TrimSpace(inv.String(roleFlag))
	r.WorkspaceID = strings.TrimSpace(inv.String(workspaceFlag))
	r.WorkingDirectory = strings.TrimSpace(inv.String(workdirFlag))
	r.IncludeArchived = inv.Bool(archivedFlag)
}

func optional[T any](inv *clikit.Invocation, name string, get func(string) T) *T {
	if !inv.FlagSet(name) {
		return nil
	}
	return new(get(name))
}

func bind(inv *clikit.Invocation) Request {
	req := Request{
		CommandID: inv.String("command-id"), CompactCommand: inv.String("compact-command"),
		RevertCommand: inv.String("revert-command"), UntilExclusive: inv.Int64("until-exclusive"),
		Schema: inv.Bool("schema"), Query: inv.String("query"),
		Path: strings.Join(inv.Path, " "), Target: inv.String(agentFlag), MessageID: inv.String("message-id"),
		Provider: strings.TrimSpace(inv.String(providerFlag)), Model: inv.String(modelFlag),
		Message: inv.String(messageFlag), Description: inv.String(descriptionFlag),
		File: inv.String(fileFlag), Detail: strings.TrimSpace(inv.String(detailFlag)),
		At: inv.String("at"), Cron: inv.String(cronFlag), PageToken: inv.String("page-token"),
		Clock: optional(inv, "expected-turn-clock", inv.Int64), RevertClock: optional(inv, revertFlag, inv.Int64),
		DelaySeconds: optional(inv, delayFlag, inv.Int64),
		Resume:       optional(inv, "resume", inv.Bool), Enabled: optional(inv, "enabled", inv.Bool),
		Limit: inv.Int32("limit"), First: inv.Int32(firstFlag), Last: inv.Int32(lastFlag),
		Count: inv.Bool("count"), Types: inv.Strings("types"), Body: inv.String(bodyFlag),
		ReasoningEffort: optional(inv, "reasoning-effort", inv.String),
		ServiceTier:     optional(inv, tierFlag, inv.String),
		ThinkingBudget:  optional(inv, "thinking-budget-tokens", inv.Int32),
		Protocol:        strings.TrimSpace(inv.String("protocol")), Before: strings.TrimSpace(inv.String("before")),
		CheckMessageIDs:           inv.Strings(checkFlag),
		Label:                     strings.TrimSpace(inv.String(nameFlag)),
		Env:                       strings.TrimSpace(inv.String(envFlag)),
		Command:                   strings.TrimSpace(inv.String(commandFlag)),
		Args:                      inv.Strings(argFlag),
		Cwd:                       strings.TrimSpace(inv.String(cwdFlag)),
		Probe:                     inv.Bool(probeFlag),
		Scope:                     strings.ToLower(strings.TrimSpace(inv.String(scopeFlag))),
		TargetScope:               strings.ToLower(strings.TrimSpace(inv.String(targetScopeFlag))),
		Cached:                    inv.Bool(cachedFlag),
		MaxAgeSeconds:             optional(inv, maxAgeFlag, inv.Int64),
		ReplaceACPConfigOverrides: inv.Bool(replaceACPFlag),
		Timeout:                   optional(inv, timeoutFlag, inv.Int64),
		Events:                    inv.Strings(eventFlag),
	}
	req.bindSessionFlags(inv)
	req.bindHistoryBounds(inv)
	if takesSessionTarget(req.Path) {
		if len(inv.Args) != 0 && inv.Args[0] != self {
			req.Target = inv.Args[0]
		}
		req.bindACPClient(inv)
		return req
	}
	if IsMCPPath(req.Path) {
		req.bindMCP(inv)
		return req
	}
	req.bindACPClient(inv)
	req.bindAliases(inv)
	return req
}

func (r *Request) bindAliases(inv *clikit.Invocation) {
	r.bindArgs(inv.Args)
	if inv.FlagSet(afterFlag) {
		r.PageToken = inv.String(afterFlag)
	}
	if inv.FlagSet(sessionFlag) && r.Target == "" {
		r.Target = inv.String(sessionFlag)
	}
	if inv.FlagSet(mediaFlag) && r.File == "" {
		r.File = inv.String(mediaFlag)
	}
	if r.Path == ProviderTest || r.Path == acpClientAdd {
		r.Model = strings.TrimSpace(r.Model)
	}
}

func (r *Request) bindHistoryBounds(inv *clikit.Invocation) {
	r.From = optional(inv, "from", inv.Int64)
	r.To = optional(inv, "to", inv.Int64)
	r.FromPart = optional(inv, fromPartFlag, inv.Int32)
	r.ToPart = optional(inv, toPartFlag, inv.Int32)
}

func (r *Request) bindACPClient(inv *clikit.Invocation) {
	acpID := strings.TrimSpace(inv.String(acpClientFlag))
	switch {
	case r.Path == agentSpawn, r.Path == sessionNew, r.Path == sessionDelegate, r.Path == spawn:
		r.ACPClient = acpID
	case r.Provider == "":
		r.Provider = acpID
	}
}

// An empty shell expansion must not select the caller's session.
func validateSessionArgs(args []string) error {
	if len(args) != 0 && args[0] == "" {
		return errInvalid
	}
	return nil
}

func (r *Request) validControl() bool {
	if r.Path == agentRevert && r.UntilExclusive < 2 {
		return false
	}
	selected := false
	for _, id := range []string{r.CommandID, r.CompactCommand, r.RevertCommand} {
		if id == "" {
			continue
		}
		if selected || !validUUID(id) || len(r.CheckMessageIDs) != 0 {
			return false
		}
		selected = true
	}
	return true
}

func (r *Request) validate(inv *clikit.Invocation) error {
	for _, f := range inv.Command.Flags {
		if f.EffectiveType() == clikit.FlagString && f.Name != tierFlag && inv.FlagSet(f.Name) && strings.TrimSpace(inv.String(f.Name)) == "" {
			return errInvalid
		}
	}
	if !r.validIDs() || !r.validSettings() || !r.validRange() || !r.validPage(inv) || !r.validSchedule() || !r.validEventAwait(inv) || !r.validMCP(inv) {
		return errInvalid
	}
	if err := r.validateACPFlags(inv); err != nil {
		return err
	}
	if !r.validSubagentFlags() {
		return errInvalid
	}
	return r.validateInput(inv)
}

func (r *Request) validSubagentFlags() bool {
	if r.Path == agentSpawn && !r.Root && r.Name == "" {
		return false
	}
	if r.ACPClient != "" {
		if prefix, _, err := typeid.ParseAny(r.ACPClient); err != nil || prefix != "llmp" {
			return false
		}
	}
	if r.WorkspaceID != "" {
		if prefix, _, err := typeid.ParseAny(r.WorkspaceID); err != nil || prefix != workspacePrefix {
			return false
		}
	}
	return true
}

func (r *Request) validateACPFlags(inv *clikit.Invocation) error {
	if inv.FlagSet(providerFlag) && inv.FlagSet(acpClientFlag) {
		return errInvalid
	}
	if r.Path == spawn && r.Provider == "" && r.ACPClient == "" {
		return errInvalid
	}
	if !validScopeValue(r.Scope) || !validScopeValue(r.TargetScope) {
		return errInvalid
	}
	if !r.validACPUsageFlags() {
		return errInvalid
	}
	return r.parseACPConfigFlag(inv.Strings(acpConfigFlag))
}

func validScopeValue(scope string) bool {
	return scope == "" || scope == "user" || scope == "tenant"
}

func (r *Request) validACPUsageFlags() bool {
	if r.Path != acpClientUsage {
		return true
	}
	if r.Cached && r.MaxAgeSeconds != nil {
		return false
	}
	return r.MaxAgeSeconds == nil || *r.MaxAgeSeconds >= 0
}

func (r *Request) parseACPConfigFlag(raw []string) error {
	if len(raw) == 0 {
		return nil
	}
	overrides := make(map[string]string, len(raw))
	for _, entry := range raw {
		k, v, ok := strings.Cut(entry, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || len(k) > 128 {
			return errInvalid
		}
		if _, dup := overrides[k]; dup {
			return errInvalid
		}
		overrides[k] = strings.TrimSpace(v)
	}
	r.ACPConfigOverrides = overrides
	return nil
}

func (r *Request) bindMCP(inv *clikit.Invocation) {
	r.MCPServer = strings.TrimSpace(inv.String(serverFlag))
	if len(inv.Args) != 0 {
		r.MCPServer = strings.TrimSpace(inv.Args[0])
	}
	r.MCPTool = strings.TrimSpace(inv.String(toolFlag))
	r.MCPScope, r.MCPTargetScope = r.Scope, r.TargetScope
	r.MCPURL = strings.TrimSpace(inv.String(urlFlag))
	r.MCPBearer = inv.String(bearerFlag)
	r.MCPHeaders, r.MCPEnvVars = inv.Strings(headerFlag), inv.Strings(envVarFlag)
	r.MCPDisabled = inv.Bool(disabledFlag)
	r.Message = inv.String(jsonFlag)
}

func (r *Request) validMCP(inv *clikit.Invocation) bool {
	if !IsMCPPath(r.Path) {
		return true
	}
	switch r.Path {
	case MCPStatus, MCPRemove, MCPEnable, MCPDisable, MCPReconnect, MCPToolHelp:
		return r.MCPServer != ""
	case MCPTransferScope:
		return r.MCPServer != "" && r.MCPTargetScope != "" && validScopeValue(r.MCPTargetScope)
	case MCPAdd:
		return r.validMCPAdd()
	case MCPToolCall:
		return r.MCPServer != "" && r.MCPTool != "" && (!inv.FlagSet(jsonFlag) || !inv.FlagSet(fileFlag))
	default:
		return true
	}
}

func (r *Request) validMCPAdd() bool {
	if r.MCPServer == "" {
		return false
	}
	if r.MCPURL != "" {
		return r.Env == "" && r.Command == "" && len(r.Args) == 0 && r.Cwd == "" && len(r.MCPEnvVars) == 0
	}
	prefix, _, err := typeid.ParseAny(r.Env)
	return err == nil && prefix == workspacePrefix && r.Command != "" && r.MCPBearer == "" && len(r.MCPHeaders) == 0
}

func (r *Request) validEventAwait(inv *clikit.Invocation) bool {
	if r.Path != EventAwait {
		return true
	}
	if (r.Timeout == nil && len(r.Events) == 0) || (r.Timeout != nil && (*r.Timeout < 1 || *r.Timeout > maxAwaitTimeoutSeconds)) {
		return false
	}
	if len(r.Events) > maxAwaitEvents {
		return false
	}
	for _, raw := range r.Events {
		if !validCanonicalEventID(raw) {
			return false
		}
	}
	if inv.FlagSet(messageFlag) {
		trimmed := strings.TrimSpace(r.Message)
		if trimmed == "" || strings.ContainsAny(r.Message, "\r\n") || utf8.RuneCountInString(trimmed) > maxAwaitMessageRunes {
			return false
		}
	}
	return true
}

func validCanonicalEventID(raw string) bool {
	if raw == "" || len(raw) > maxAwaitEventBytes || !utf8.ValidString(raw) || !isPrintableASCII(raw) {
		return false
	}
	return validCanonicalEventParts(strings.Split(raw, ":"))
}

func validCanonicalEventParts(parts []string) bool {
	switch len(parts) {
	case 7:
		return validTurnStopParts(parts)
	case 3:
		if parts[0] == "terminal" && parts[2] == "exited" {
			return parts[1] != ""
		}
		return parts[0] == "session" && parts[2] == "complete" && isAgentSessionID(parts[1])
	case 4, 5:
		return validAskEventParts(parts)
	default:
		return false
	}
}

func validTurnStopParts(parts []string) bool {
	return parts[0] == sessionFlag && isAgentSessionID(parts[1]) && parts[2] == "turn" &&
		isCanonicalPositiveInt(parts[3]) && (parts[4] == "0" || isCanonicalPositiveInt(parts[4])) &&
		isCanonicalPositiveInt(parts[5]) && parts[6] == "stopped"
}

func validAskEventParts(parts []string) bool {
	if parts[0] != eventAskPrefix || parts[len(parts)-1] != "answered" || !isAgentSessionID(parts[1]) {
		return false
	}
	if len(parts) == 4 {
		return isCanonicalPositiveInt(parts[2])
	}
	return isCanonicalPositiveInt(parts[2]) && isCanonicalPositiveInt(parts[3])
}

func isPrintableASCII(s string) bool {
	for i := range len(s) {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

func isAgentSessionID(raw string) bool {
	prefix, _, err := typeid.ParseAny(raw)
	return err == nil && prefix == "asess"
}

func isCanonicalPositiveInt(raw string) bool {
	id, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

func (r *Request) validateInput(inv *clikit.Invocation) error {
	if err := r.validateSubmitFlags(inv); err != nil {
		return err
	}
	switch {
	case r.Path == SessionSQL:
		if !r.validSQL(inv) {
			return errInvalid
		}
	case IsSubmit(r.Path):
		if !inv.FlagSet(messageFlag) && !inv.FlagSet(fileFlag) && !inv.FlagSet(mediaFlag) {
			return errInvalid
		}
	case requiresTextInput(r.Path):
		if inv.FlagSet(fileFlag) == inv.FlagSet(messageFlag) {
			return errInvalid
		}
	case r.Path == scheduleUpdate:
		if inv.FlagSet(fileFlag) && inv.FlagSet(messageFlag) {
			return errInvalid
		}
	}
	return nil
}

func (r *Request) validSQL(inv *clikit.Invocation) bool {
	if inv.FlagSet("schema") {
		return r.Schema && r.Query == "" && r.File == ""
	}
	return (r.Query == "") != (r.File == "")
}

func (r *Request) validateSubmitFlags(inv *clikit.Invocation) error {
	if inv.FlagSet(agentFlag) && inv.FlagSet(sessionFlag) || inv.FlagSet(fileFlag) && inv.FlagSet(mediaFlag) {
		return errInvalid
	}
	if inv.FlagSet(detailFlag) {
		if !IsSubmit(r.Path) || r.File == "" || (r.Detail != "high" && r.Detail != "original") {
			return errInvalid
		}
	}
	return nil
}

func isWritePath(path string) bool {
	return autoMessageID(path) || path == stop || path == agentThrow || isSessionDirectory(path)
}

func autoMessageID(path string) bool {
	switch path {
	case spawn, agentSpawn, SessionSubmit, sessionCommit, "agent config set", submit, commit, "agent resume", "agent compact", agentRevert,
		scheduleCreate, scheduleUpdate, scheduleDelete:
		return true
	default:
		return false
	}
}

func validUUID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil() && raw == id.String()
}

func validAgentRef(raw string) bool {
	return validUUID(raw) || isAgentSessionID(raw)
}

func (r *Request) validIDs() bool {
	if !r.validControl() {
		return false
	}
	if !r.validSessionTargets() || (r.MessageID != "" && !validUUID(r.MessageID)) {
		return false
	}
	if (r.Path == scheduleDelete || r.Path == scheduleUpdate) && !validUUID(r.ScheduleID) {
		return false
	}
	for i, raw := range r.CheckMessageIDs {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil() {
			return false
		}
		r.CheckMessageIDs[i] = id.String()
	}
	if len(r.CheckMessageIDs) == 1 {
		r.CheckMessageID = r.CheckMessageIDs[0]
	}
	return true
}

func (r *Request) validSessionTargets() bool {
	ownChildren := r.Path == sessionList && r.Parent == self
	if r.Parent != "" && !ownChildren && !validAgentRef(r.Parent) {
		return false
	}
	if r.Target == "" {
		return true
	}
	if r.Path == spawn || r.Path == agentSpawn || r.Path == sessionDelegate {
		return validUUID(r.Target)
	}
	return validAgentRef(r.Target)
}

func (r *Request) validSettings() bool {
	if r.Provider != "" {
		if prefix, _, err := typeid.ParseAny(r.Provider); err != nil || prefix != "llmp" {
			return false
		}
	}
	if !r.validProviderOps() || !r.validClock() {
		return false
	}
	if r.ThinkingBudget != nil && *r.ThinkingBudget < 0 {
		return false
	}
	switch r.Protocol {
	case "", "responses", "deepseek_responses", "chat_completions", "messages", "gemini_interactions", "acp":
		return true
	default:
		return false
	}
}

func (r *Request) validClock() bool {
	if r.Clock == nil {
		return true
	}
	if *r.Clock < 0 {
		return false
	}
	if r.Path == spawn && *r.Clock != 0 {
		return false
	}
	return *r.Clock != 0 || (!IsSubmit(r.Path) && r.Path != sessionSend)
}

func (r *Request) validProviderOps() bool {
	if r.Path == acpClientAdd {
		if prefix, _, err := typeid.ParseAny(r.Env); err != nil || prefix != workspacePrefix {
			return false
		}
		if r.Cwd != "" && !r.Probe {
			return false
		}
	}
	return true
}

func (r *Request) validRange() bool {
	if r.RevertClock != nil && *r.RevertClock < 0 {
		return false
	}
	if r.Before != "" {
		return r.RevertClock != nil && validPosition(r.Before)
	}
	if (r.From != nil && *r.From < 1) || (r.To != nil && *r.To < 1) ||
		(r.From != nil && r.To != nil && *r.From > *r.To) {
		return false
	}
	return r.validPartBounds()
}

func (r *Request) validPartBounds() bool {
	if r.FromPart == nil && r.ToPart == nil {
		return true
	}
	if (r.Path != agentRead && r.Path != sessionHistory) || r.Count || r.RevertClock == nil {
		return false
	}
	if !validPartAnchor(r.From, r.FromPart) || !validPartAnchor(r.To, r.ToPart) {
		return false
	}
	sameCommit := r.From != nil && r.To != nil && *r.From == *r.To
	return !sameCommit || r.FromPart == nil || r.ToPart == nil || *r.FromPart <= *r.ToPart
}

func validPartAnchor(commit *int64, part *int32) bool {
	return part == nil || (commit != nil && *part >= 0)
}

func (r *Request) validPage(inv *clikit.Invocation) bool {
	if inv.FlagSet(bodyFlag) {
		return r.validBody(inv)
	}
	if r.Limit < 0 {
		return false
	}
	if inv.FlagSet(firstFlag) {
		return r.First > 0 && !r.Count && !inv.FlagSet(lastFlag)
	}
	return !inv.FlagSet(lastFlag) || r.Last > 0 && !r.Count
}

func (r *Request) validBody(inv *clikit.Invocation) bool {
	cursor, err := readbody.Parse(r.Body)
	return err == nil && !r.Count && r.From == nil && r.To == nil && len(r.Types) == 0 &&
		!inv.FlagSet(firstFlag) && !inv.FlagSet(lastFlag) &&
		(r.RevertClock == nil || cursor.Revision == nil || *cursor.Revision == *r.RevertClock)
}

func validPosition(before string) bool {
	commit, part, _ := strings.Cut(before, ":")
	i, err := strconv.ParseInt(commit, 10, 64)
	j, partErr := strconv.ParseInt(part, 10, 32)
	return err == nil && partErr == nil && i > 0 && j >= 0
}

func (r *Request) validSchedule() bool {
	switch {
	case r.DelaySeconds != nil:
		return *r.DelaySeconds > 0 && r.At == "" && r.Cron == ""
	case r.At != "":
		_, err := time.ParseInLocation(time.RFC3339Nano, r.At, time.UTC)
		return err == nil && r.Cron == ""
	case r.Cron != "":
		// The scheduler resolves the time zone and calendar against the database clock.
		normalized, ok := normalizeManagedCron(r.Cron)
		if !ok {
			return false
		}
		r.Cron = normalized
		return true
	case r.Path == scheduleUpdate:
		return r.Description != "" || r.Message != "" || r.File != "" || r.Enabled != nil
	default:
		return r.Path != scheduleCreate
	}
}

func normalizeManagedCron(raw string) (string, bool) {
	fields := strings.Fields(raw)
	if len(fields) == 5 && !strings.Contains(fields[0], "=") {
		return "CRON_TZ=UTC " + strings.Join(fields, " "), true
	}
	if len(fields) == 6 && strings.HasPrefix(fields[0], "CRON_TZ=") && fields[0] != "CRON_TZ=" {
		return strings.Join(fields, " "), true
	}
	return "", false
}

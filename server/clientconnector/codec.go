package clientconnector

import (
	"math"
	"strings"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

var phases = map[workspacepub.ExecutionPhase]workspacev1.ExecutionPhase{
	workspacepub.ExecutionPhaseRegistered:       workspacev1.ExecutionPhase_EXECUTION_PHASE_REGISTERED,
	workspacepub.ExecutionPhaseStartUnconfirmed: workspacev1.ExecutionPhase_EXECUTION_PHASE_START_UNCONFIRMED,
	workspacepub.ExecutionPhaseRunning:          workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING,
	workspacepub.ExecutionPhaseFinished:         workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED,
	workspacepub.ExecutionPhaseOutcomeUnknown:   workspacev1.ExecutionPhase_EXECUTION_PHASE_OUTCOME_UNKNOWN,
}

// Check every message boundary. Binary protobuf preserves unknown fields.
func clean(m proto.Message) bool {
	v := m.ProtoReflect()
	return v.IsValid() && len(v.GetUnknown()) == 0
}

func encodeBinding(b sessionpub.BindingRequest) *operationsv1.Binding {
	return &operationsv1.Binding{
		TenantId: iampub.FormatTenantID(b.TenantID), SessionId: b.SessionID.String(),
		WorkspaceId: b.WorkspaceID.String(), WorkerFence: b.WorkerFence,
	}
}

func decodeBinding(b *operationsv1.Binding) (sessionpub.BindingRequest, bool) {
	if !clean(b) {
		return sessionpub.BindingRequest{}, false
	}
	tenant, tenantErr := iampub.ParseTenantID(b.GetTenantId())
	session, sessionErr := sessionpub.ParseSessionID(b.GetSessionId())
	workspace, workspaceErr := workspacepub.ParseWorkspaceID(b.GetWorkspaceId())
	req := sessionpub.BindingRequest{TenantID: tenant.UUID(), SessionID: session, WorkspaceID: workspace, WorkerFence: b.GetWorkerFence()}
	return req, tenantErr == nil && sessionErr == nil && workspaceErr == nil && req.Valid()
}

func encodeCapabilities(caps sessionpub.WorkspaceCapabilities, includeContext bool) *operationsv1.Capabilities {
	if !includeContext && caps.Project != nil {
		return nil
	}
	project, ok := encodeProject(caps.Project)
	if !ok {
		return nil
	}
	catalog, ok := encodeCatalog(caps.Catalog)
	if !ok {
		return nil
	}
	return &operationsv1.Capabilities{
		CanStart:          caps.CanStart,
		CanInspect:        caps.CanInspect,
		CanReadOutput:     caps.CanReadOutput,
		CanStop:           caps.CanStop,
		CanWriteStdin:     caps.CanWriteStdin,
		CanPatch:          caps.CanPatch,
		Source:            caps.Source,
		Directory:         caps.Directory,
		Name:              caps.Name,
		Shell:             caps.Shell,
		Interpreters:      splitCSV(caps.Interpreters),
		CustomScripts:     splitCSV(caps.CustomScripts),
		Catalog:           catalog,
		Cli:               caps.CLI,
		CanAsk:            caps.CLI && caps.CanAsk,
		CanAgent:          caps.CLI && caps.CanAgent,
		CanReadProviders:  caps.CLI && caps.CanReadProviders,
		CanWriteProviders: caps.CLI && caps.CanWriteProviders,
		Project:           project,
	}
}

func decodeCapabilities(caps *operationsv1.Capabilities, includeContext bool) (sessionpub.WorkspaceCapabilities, bool) {
	if !clean(caps) || (!includeContext && caps.GetProject() != nil) {
		return sessionpub.WorkspaceCapabilities{}, false
	}
	project, ok := decodeProject(caps.GetProject())
	if !ok {
		return sessionpub.WorkspaceCapabilities{}, false
	}
	catalog, ok := decodeCatalog(caps.GetCatalog())
	if !ok {
		return sessionpub.WorkspaceCapabilities{}, false
	}
	return sessionpub.WorkspaceCapabilities{
		Source:            caps.GetSource(),
		Directory:         caps.GetDirectory(),
		Name:              caps.GetName(),
		Shell:             caps.GetShell(),
		Interpreters:      strings.Join(caps.GetInterpreters(), ","),
		CustomScripts:     strings.Join(caps.GetCustomScripts(), ","),
		Catalog:           catalog,
		CLI:               caps.GetCli(),
		CanAsk:            caps.GetCli() && caps.GetCanAsk(),
		CanAgent:          caps.GetCli() && caps.GetCanAgent(),
		CanReadProviders:  caps.GetCli() && caps.GetCanReadProviders(),
		CanWriteProviders: caps.GetCli() && caps.GetCanWriteProviders(),
		Project:           project,
		CanStart:          caps.GetCanStart(),
		CanInspect:        caps.GetCanInspect(),
		CanReadOutput:     caps.GetCanReadOutput(),
		CanStop:           caps.GetCanStop(),
		CanWriteStdin:     caps.GetCanWriteStdin(),
		CanPatch:          caps.GetCanPatch(),
	}, true
}

func encodeCatalog(c *sessionpub.WorkspaceCatalog) (*operationsv1.WorkspaceCatalog, bool) {
	if c == nil {
		return nil, true
	}
	wire := &operationsv1.WorkspaceCatalog{
		Entries: make([]*operationsv1.WorkspaceCatalogEntry, len(c.Workspaces)),
	}
	for i, w := range c.Workspaces {
		if w.ID == "" {
			return nil, false
		}
		wire.Entries[i] = &operationsv1.WorkspaceCatalogEntry{
			Id:            w.ID,
			Name:          w.Name,
			Availability:  w.Availability,
			Current:       w.Current,
			Executors:     w.Executors,
			CustomScripts: w.CustomScripts,
		}
	}
	return wire, true
}

func decodeCatalog(c *operationsv1.WorkspaceCatalog) (*sessionpub.WorkspaceCatalog, bool) {
	if c == nil {
		return nil, true
	}
	if !clean(c) {
		return nil, false
	}
	out := &sessionpub.WorkspaceCatalog{
		Workspaces: make([]sessionpub.WorkspaceCatalogEntry, 0, len(c.GetEntries())),
	}
	for _, entry := range c.GetEntries() {
		if !clean(entry) || entry.GetId() == "" {
			return nil, false
		}
		out.Workspaces = append(out.Workspaces, sessionpub.WorkspaceCatalogEntry{
			ID:            entry.GetId(),
			Name:          entry.GetName(),
			Availability:  entry.GetAvailability(),
			Current:       entry.GetCurrent(),
			Executors:     entry.GetExecutors(),
			CustomScripts: entry.GetCustomScripts(),
		})
	}
	return out, true
}

func splitCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func encodeProject(p *sessionpub.WorkspaceContext) (*operationsv1.WorkspaceContext, bool) {
	if p == nil {
		return nil, true
	}
	if p.Cwd == "" {
		return nil, false
	}
	wire := &operationsv1.WorkspaceContext{Cwd: p.Cwd, Incomplete: p.Incomplete}
	if len(p.Instructions) > 0 {
		wire.Instructions = make([]*operationsv1.ProjectInstruction, len(p.Instructions))
		for i, item := range p.Instructions {
			if item.Path == "" || item.Text == "" {
				return nil, false
			}
			wire.Instructions[i] = &operationsv1.ProjectInstruction{Path: item.Path, Text: item.Text}
		}
	}
	if len(p.Skills) > 0 {
		wire.Skills = make([]*operationsv1.Skill, len(p.Skills))
		for i, skill := range p.Skills {
			if skill.Name == "" || skill.Description == "" || skill.Path == "" {
				return nil, false
			}
			wire.Skills[i] = &operationsv1.Skill{Name: skill.Name, Description: skill.Description, Path: skill.Path}
		}
	}
	return wire, true
}

func decodeProject(p *operationsv1.WorkspaceContext) (*sessionpub.WorkspaceContext, bool) {
	if p == nil {
		return nil, true
	}
	if !clean(p) || p.GetCwd() == "" {
		return nil, false
	}
	out := &sessionpub.WorkspaceContext{Cwd: p.GetCwd(), Incomplete: p.GetIncomplete()}
	for _, item := range p.GetInstructions() {
		if !clean(item) || item.GetPath() == "" || item.GetText() == "" {
			return nil, false
		}
		out.Instructions = append(out.Instructions, sessionpub.ProjectInstruction{Path: item.GetPath(), Text: item.GetText()})
	}
	for _, skill := range p.GetSkills() {
		if !clean(skill) || skill.GetName() == "" || skill.GetDescription() == "" || skill.GetPath() == "" {
			return nil, false
		}
		out.Skills = append(out.Skills, sessionpub.Skill{Name: skill.GetName(), Description: skill.GetDescription(), Path: skill.GetPath()})
	}
	return out, true
}

func encodeInvocation(i sessionpub.Invocation) *operationsv1.Invocation {
	return &operationsv1.Invocation{
		Binding:    encodeBinding(sessionpub.BindingRequest{TenantID: i.TenantID, SessionID: i.SessionID, WorkspaceID: i.WorkspaceID, WorkerFence: i.WorkerFence}),
		InstanceId: i.InstanceID, DispatchId: i.DispatchID,
	}
}

func decodeInvocation(i *operationsv1.Invocation) (sessionpub.Invocation, bool) {
	b, ok := decodeBinding(i.GetBinding())
	if !ok || !clean(i) {
		return sessionpub.Invocation{}, false
	}
	req := sessionpub.Invocation{
		TenantID: b.TenantID, SessionID: b.SessionID, WorkspaceID: b.WorkspaceID, WorkerFence: b.WorkerFence,
		InstanceID: i.GetInstanceId(), DispatchID: i.GetDispatchId(),
	}
	return req, req.Valid()
}

func encodeTarget(req sessionpub.ExecutionRequest) *operationsv1.ExecutionTarget {
	return &operationsv1.ExecutionTarget{Invocation: encodeInvocation(req.Invocation), ExecutionId: req.ExecutionID.String()}
}

func decodeTarget(t *operationsv1.ExecutionTarget) (sessionpub.ExecutionRequest, bool) {
	invocation, ok := decodeInvocation(t.GetInvocation())
	id, err := workspacepub.ParseExecutionID(t.GetExecutionId())
	return sessionpub.ExecutionRequest{Invocation: invocation, ExecutionID: id}, ok && err == nil && clean(t)
}

func encodeSummary(req sessionpub.ExecutionRequest, result sessionpub.ExecutionResult) *operationsv1.ExecutionSummary {
	phase, ok := phases[result.Phase]
	if !ok || result.ExecutionID != req.ExecutionID || !result.HasValidExitEvidence() {
		return nil
	}
	return &operationsv1.ExecutionSummary{Phase: phase, ExitCode: result.ExitCode, Signal: result.Signal}
}

func decodeSummary(id workspacepub.ExecutionID, s *operationsv1.ExecutionSummary) (sessionpub.ExecutionResult, bool) {
	if !clean(s) {
		return sessionpub.ExecutionResult{}, false
	}
	for phase, wire := range phases {
		if wire == s.GetPhase() {
			result := sessionpub.ExecutionResult{ExecutionID: id, Phase: phase, ExitCode: s.ExitCode, Signal: s.GetSignal()}
			return result, result.HasValidExitEvidence()
		}
	}
	return sessionpub.ExecutionResult{}, false
}

func decodeInputResult(id workspacepub.ExecutionID, outcome string) (sessionpub.InputResult, bool) {
	res := sessionpub.InputResult{ExecutionID: id, Outcome: outcome}
	return res, res.Valid(id)
}

func encodePatch(result *patch.Result) *linkv1.FilePatchResult {
	if !result.Valid() {
		return nil
	}
	wire := &linkv1.FilePatchResult{Changes: make([]*linkv1.FilePatchChange, len(result.Changes))}
	for i, c := range result.Changes {
		if c.Added < 0 || c.Added > math.MaxInt32 || c.Removed < 0 || c.Removed > math.MaxInt32 {
			return nil
		}
		wire.Changes[i] = &linkv1.FilePatchChange{
			Operation: c.Operation, Status: string(c.Status), Moved: c.Moved,
			Added: int32(c.Added), Removed: int32(c.Removed),
		}
	}
	return wire
}

func decodePatch(wire *linkv1.FilePatchResult) (*patch.Result, error) {
	if !clean(wire) || wire.GetFailure() != linkv1.FileStatus_FILE_STATUS_UNSPECIFIED {
		return nil, unavailable()
	}
	result := &patch.Result{Changes: make([]patch.Change, len(wire.GetChanges()))}
	for i, c := range wire.GetChanges() {
		if !clean(c) {
			return nil, unavailable()
		}
		result.Changes[i] = patch.Change{
			Operation: c.GetOperation(), Status: patch.Status(c.GetStatus()), Moved: c.GetMoved(),
			Added: int(c.GetAdded()), Removed: int(c.GetRemoved()),
		}
	}
	if !result.Valid() {
		return nil, unavailable()
	}
	return result, nil
}

func encodeOutput(output sessionpub.ClientOutput) *operationsv1.ClientOutput {
	return &operationsv1.ClientOutput{Stdout: encodeRange(output.Stdout)}
}

func encodeRange(r sessionpub.ClientOutputRange) *operationsv1.ClientOutputRange {
	segments := make([]*workspacev1.OutputSegment, len(r.Segments))
	for i, s := range r.Segments {
		segments[i] = &workspacev1.OutputSegment{Stream: workspacev1.OutputStream(s.Stream), Length: int32(s.Length)} //nolint:gosec // G115: a segment never exceeds the client output limit.
	}
	return &operationsv1.ClientOutputRange{
		Data: r.Data, Segments: segments, Offset: r.Offset, NextOffset: r.NextOffset,
		Eof: r.EOF, Truncated: r.Truncated, Lost: r.Lost, Unavailable: r.Unavailable,
	}
}

func decodeOutput(output *operationsv1.ClientOutput) (sessionpub.ClientOutput, bool) {
	stdout := output.GetStdout()
	if !clean(output) || !clean(stdout) {
		return sessionpub.ClientOutput{}, false
	}
	result := sessionpub.ClientOutput{Stdout: decodeRange(stdout)}
	return result, result.Valid()
}

func decodeRange(r *operationsv1.ClientOutputRange) sessionpub.ClientOutputRange {
	var segments []workspacepub.OutputSegment
	if wire := r.GetSegments(); len(wire) > 0 {
		segments = make([]workspacepub.OutputSegment, len(wire))
		for i, s := range wire {
			segments[i] = workspacepub.OutputSegment{Stream: workspacepub.OutputStream(s.GetStream()), Length: int(s.GetLength())}
		}
	}
	return sessionpub.ClientOutputRange{
		Data: r.GetData(), Segments: segments, Offset: r.GetOffset(), NextOffset: r.GetNextOffset(),
		EOF: r.GetEof(), Truncated: r.GetTruncated(), Lost: r.GetLost(), Unavailable: r.GetUnavailable(),
	}
}

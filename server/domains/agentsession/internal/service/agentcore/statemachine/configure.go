package statemachine

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	turnllm "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

// An HTTP-only resolver cannot vouch for a device by rejecting an HTTP bind.
type deviceResolver interface {
	ResolveACPEnvironment(ctx context.Context, tenantID uuid.UUID, id llm.ProviderID) (string, error)
}

type configuration struct {
	current  *agentcore.Snapshot
	next     domain.LlmSettingsSnapshotPayload
	decision domain.CommitPayload
	reuse    bool
	replay   *turnllm.Replay
}

func (m *machine) Configure(ctx context.Context, changes domain.SettingsChanges, resume *bool) (int64, error) {
	current, err := m.ReadSnapshot(ctx, true)
	if err != nil {
		return 0, err
	}
	state, decision, err := configurationDecision(current.State, resume)
	if err != nil {
		return 0, err
	}
	change := configuration{current: current, next: MergeSettings(current.Settings, changes), decision: decision}
	if err = change.next.Validate(); err != nil {
		return 0, apperr.Wrap(err, apperr.KindPrecondition, public.CodeInvalidInput, "invalid LLM settings")
	}
	if err = change.selectReplay(ctx, m.Models, state); err != nil {
		return 0, err
	}
	current.SettingsUnchanged = change.sameSettings()
	return change.save(ctx)
}

// MergeSettings applies the same sparse patch at chat admission and execution.
// Reasoning controls and service tiers belong to one provider and model.
func MergeSettings(saved domain.LlmSettingsSnapshotPayload, changes domain.SettingsChanges) domain.LlmSettingsSnapshotPayload {
	next := saved
	if target := changes.Provider; target != nil {
		selectProvider(&next, *target)
	}
	if changes.Model != nil {
		next.Model = *changes.Model
	}
	switched := next.ProviderID != saved.ProviderID || next.Protocol != saved.Protocol || next.Model != saved.Model
	if switched || changes.ReasoningEffort != nil || changes.ThinkingBudgetTokens != nil {
		next.ReasoningEffort, next.ThinkingBudgetTokens = "", 0
	}
	if changes.ReasoningEffort != nil {
		next.ReasoningEffort = *changes.ReasoningEffort
	}
	if changes.ThinkingBudgetTokens != nil {
		next.ThinkingBudgetTokens = *changes.ThinkingBudgetTokens
	}
	if changes.ServiceTier != nil {
		next.ServiceTier = *changes.ServiceTier
	} else if switched {
		next.ServiceTier = ""
	}
	if cwd := changes.Cwd; cwd != nil {
		next.Cwd = nil
		if *cwd != (domain.WorkspaceCwd{}) {
			next.Cwd = new(*cwd)
		}
	}
	if changes.ACPConfigOverrides != nil {
		next.ACPConfigOverrides = maps.Clone(changes.ACPConfigOverrides)
	}
	return next
}

func selectProvider(next *domain.LlmSettingsSnapshotPayload, target domain.ProviderSelection) {
	if target.ID == next.ProviderID && target.Protocol == next.Protocol {
		return
	}
	if target.Protocol == llm.ProtocolACP || next.Protocol == llm.ProtocolACP {
		// An ACP profile and its overrides belong to one device, not the HTTP catalog.
		next.Model, next.ACPConfigOverrides = "", nil
	}
	next.ProviderID, next.Protocol = target.ID, target.Protocol
}

func (c *configuration) sameSettings() bool {
	a, b := c.current.Settings, c.next
	return a.ProviderID == b.ProviderID && a.Protocol == b.Protocol && a.Model == b.Model &&
		cmp.Or(a.ReasoningEffort, llm.ReasoningEffortAuto) == cmp.Or(b.ReasoningEffort, llm.ReasoningEffortAuto) &&
		a.ThinkingBudgetTokens == b.ThinkingBudgetTokens && a.ServiceTier == b.ServiceTier &&
		agentcore.SameCwd(a.Cwd, b.Cwd) && maps.Equal(a.ACPConfigOverrides, b.ACPConfigOverrides)
}

// Propose the lifecycle decision for a switch before validating the target.
func configurationDecision(state domain.AgentState, resume *bool) (domain.AgentState, domain.CommitPayload, error) {
	if len(state.PendingCalls) != 0 {
		return state, nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "cannot switch providers with pending tools")
	}
	if state.ResumesAfter(resume) {
		if !state.AtSafePoint().CanResume(domain.ResumeReasonUserRequest) {
			return state, nil, apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "cannot resume from this execution position")
		}
		state = domain.AgentState{Stage: domain.StateStageResuming, ResumeReason: domain.ResumeReasonUserRequest}
		return state, domain.ResumePayload{Reason: state.ResumeReason}, nil
	}
	if !state.CanRequestLLM() {
		return state, nil, nil
	}
	state = domain.AgentState{Stage: domain.StateStageCompletedFailure, FailureCancelled: true}
	return state, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled, AbortReason: domain.AbortReasonCancelled}, nil
}

func (c *configuration) selectReplay(ctx context.Context, models llm.ModelResolver, state domain.AgentState) error {
	if models == nil {
		return apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "no provider resolver configured")
	}
	// Revalidate the binding and persist the settings as the control receipt,
	// but only an actual switch can stop work already in progress.
	if _, stop := c.decision.(domain.CompletedFailurePayload); stop && c.sameSettings() {
		state, c.decision = c.current.State, nil
	}
	if c.next.Protocol == llm.ProtocolACP {
		return c.selectDevice(ctx, models)
	}
	target, err := turnllm.BindReplay(ctx, c.current, c.next, state)
	if err != nil {
		return err
	}
	// A prior HTTP cursor cannot cover progress from a device session.
	if c.current.Settings.Protocol != llm.ProtocolACP {
		c.reuse, err = target.CanContinue(ctx)
		if err != nil {
			return err
		}
	}
	if !c.reuse {
		c.replay = target
	}
	return nil
}

func (c *configuration) selectDevice(ctx context.Context, models llm.ModelResolver) error {
	resolver, ok := models.(deviceResolver)
	if !ok {
		return apperr.New(apperr.KindPrecondition, llm.CodeTransportUnsupported, "cannot resolve an ACP device")
	}
	env, err := resolver.ResolveACPEnvironment(ctx, c.current.Session.TenantID, c.next.ProviderID)
	if err != nil {
		return err
	}
	if env == "" || c.next.Cwd != nil && c.next.Cwd.EnvironmentID != env {
		return apperr.New(apperr.KindPrecondition, public.CodeInvalidInput, "workspace does not belong to the ACP environment")
	}
	device, ok := c.current.Continuation.Payload.(domain.ContinuationACPPayload)
	// Keep the external ACP session alive when staying on the same ACP provider and workspace directory;
	// option changes (e.g. model/thought_level/mode) are applied via session/set_config_option on resume.
	c.reuse = ok && c.current.HasContinuation() &&
		c.current.Settings.Protocol == llm.ProtocolACP &&
		device.ProviderID == c.next.ProviderID && agentcore.SameCwd(device.Cwd, c.next.Cwd)
	return nil
}

// Only retained progress can extend the fixed head. Neither a history
// re-read nor a second target binding is needed to retry the decision.
func (c *configuration) save(ctx context.Context) (int64, error) {
	head := c.current.Session.HeadCommitIndex
	var delta []domain.CommitRecord
	for {
		var point store.CommitInput
		var err error
		if c.replay != nil {
			point, err = c.replay.Checkpoint(ctx, c.current.Settings.Protocol == llm.ProtocolACP, delta, head)
			if err != nil {
				return 0, err
			}
		}
		group, through := c.group(head, point)
		if err = ctx.Err(); err != nil {
			return 0, err
		}
		index, err := c.current.Append(ctx, group, through)
		if !errors.Is(err, store.ErrRetentionChanged) {
			return index, err
		}
		delta, head, err = c.current.ReadRetentionDelta(ctx, head)
		if err != nil {
			return 0, err
		}
	}
}

func (c *configuration) group(head int64, point store.CommitInput) ([]store.CommitInput, *int64) {
	group := []store.CommitInput{{Payload: c.next}}
	decision := c.decision
	var through *int64
	if !c.reuse && (c.current.HasContinuation() || c.next.Protocol == llm.ProtocolACP) {
		invalid := domain.ContinuationInvalidPayload{Reason: "configuration changed"}
		if c.next.Protocol == llm.ProtocolACP {
			through = &head
			invalid.HistoryUpperBound = through
			if _, resume := decision.(domain.ResumePayload); resume {
				decision = domain.ResumePayload{Reason: domain.ResumeReasonHandoff}
			}
		}
		group = append(group, store.CommitInput{Payload: invalid})
	}
	// Progress from a device is part of the first HTTP replay even when
	// there is no earlier business history to checkpoint.
	if point.Payload != nil || (c.current.Settings.Protocol == llm.ProtocolACP && c.next.Protocol != llm.ProtocolACP) {
		through = &head
	}
	if point.Payload != nil {
		group = append(group, point)
	}
	if decision != nil {
		group = append(group, store.CommitInput{Payload: decision})
	}
	return group, through
}

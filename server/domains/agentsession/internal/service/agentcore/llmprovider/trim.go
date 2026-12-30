package llmprovider

import (
	"math"
	"slices"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

const (
	historyBudget    = 64000
	freshTarget      = 48000
	minHistoryBudget = 1024
	imageEstimate    = 1024
	fileEstimate     = 4096
)

// A unit represents a whole occurrence, including all its media.
type trimUnit struct {
	members         []domain.TrimHistoryItem
	cost            int64
	tier            int
	fresh, required bool
}

type trimOccurrence struct {
	pos  public.CommitPos
	slot int
}

type trimSelectionPlan struct {
	units      []trimUnit
	keep       []bool
	evictOrder []int
}

func trimTier(kind string) int {
	switch kind {
	case domain.PayloadTypeUserMessage, domain.PayloadTypeAskUserAnswered, domain.PayloadTypeSchedule, domain.PayloadTypeImEvent:
		return 4
	case string(domain.CommitTypeAssistantMessageCommentary), string(domain.CommitTypeAssistantMessageFinal):
		return 3
	case domain.PayloadTypeProgressNote:
		return 2
	default:
		return 1
	}
}

func (p trimSelectionPlan) buildPrefix() []domain.TrimHistoryItem {
	prefix := make([]domain.TrimHistoryItem, 0)
	for i, keep := range p.keep {
		if keep {
			prefix = append(prefix, p.units[i].members...)
		}
	}
	return prefix
}

// trimBudgetsForWindow scales local retained-history budgets for models with smaller
// context windows while preserving the 64k/48k ceiling for >=256k or unknown windows.
func trimBudgetsForWindow(contextWindow *int64) (int64, int64) {
	if contextWindow == nil || *contextWindow <= 0 || *contextWindow >= 256000 {
		return historyBudget, freshTarget
	}
	budget := max(minHistoryBudget, *contextWindow/4)
	budget = min(budget, historyBudget)
	fresh := budget * 3 / 4
	return budget, fresh
}

// Both inputs follow replay order. A commit part may occupy several slots;
// its earliest generation owns the entire unit. Unsourced leaves are distinct.
func selectTrimPlan(old, fresh []domain.TrimHistoryItem) trimSelectionPlan {
	return selectTrimPlanWithBudget(old, fresh, historyBudget, freshTarget)
}

func selectTrimPlanWithBudget(old, fresh []domain.TrimHistoryItem, budget, freshShare int64) trimSelectionPlan {
	seen := make(map[trimOccurrence]bool)
	groups := make(map[public.CommitPos]int)
	var units []trimUnit
	anchor := -1
	for gen, items := range [][]domain.TrimHistoryItem{old, fresh} {
		for _, item := range items {
			idx := len(units)
			if src := item.SourcePos; src != nil {
				pos := public.CommitPos{CommitIndex: src.CommitIndex, PartIndex: src.PartIndex}
				id := trimOccurrence{pos, src.Slot}
				if seen[id] {
					continue
				}
				seen[id] = true
				if group, ok := groups[pos]; ok {
					idx = group
				} else {
					groups[pos] = idx
				}
			}
			if idx == len(units) {
				units = append(units, trimUnit{tier: trimTier(item.Kind), fresh: gen == 1})
				if item.Kind == domain.PayloadTypeUserMessage || item.Kind == domain.PayloadTypeAskUserAnswered {
					anchor = idx
				}
			}
			units[idx].cost = satSum(units[idx].cost, estimateItem(renderHistory(item)))
			units[idx].members = append(units[idx].members, item)
		}
	}
	if anchor >= 0 {
		units[anchor].required = true
	}
	keep, evictOrder := trimSelectionWithEvictionBudget(units, budget, freshShare)
	return trimSelectionPlan{units: units, keep: keep, evictOrder: evictOrder}
}

// Walk the timeline backwards within each tier. A blocked head seals all
// lower tiers in that generation, even if a cheaper unit would fit.
func trimOrder(units []trimUnit) ([]int, []int) {
	var old, fresh []int
	for tier := 4; tier >= 1; tier-- {
		for i, u := range slices.Backward(units) {
			if u.tier != tier || u.required {
				continue
			}
			if u.fresh {
				fresh = append(fresh, i)
			} else {
				old = append(old, i)
			}
		}
	}
	return old, fresh
}

// Evict in strict reverse priority: reclaimed fresh (N2\N1), inherited (O1),
// reserved fresh (N1), and finally the delivered user anchor (K).
func trimSelectionWithEviction(units []trimUnit) ([]bool, []int) {
	return trimSelectionWithEvictionBudget(units, historyBudget, freshTarget)
}

func trimSelectionWithEvictionBudget(units []trimUnit, budget, freshShare int64) ([]bool, []int) {
	keep := make([]bool, len(units))
	old, fresh := trimOrder(units)
	var admitted []int
	remaining, reserve := budget, freshShare
	for i, u := range units {
		if !u.required {
			continue
		}
		keep[i] = true
		admitted = append(admitted, i)
		remaining = max(0, remaining-u.cost)
		if u.fresh {
			reserve = max(0, reserve-u.cost)
		}
	}
	// An unused fresh reservation can hold one indivisible head, still
	// subject to the total budget. Never skip a blocked head.
	if reserve == freshShare && len(fresh) > 0 {
		reserve = max(reserve, units[fresh[0]].cost)
	}
	take := func(indices []int, budget int64) []int {
		for len(indices) > 0 {
			i := indices[0]
			if units[i].cost > budget {
				break
			}
			budget -= units[i].cost
			remaining -= units[i].cost
			keep[i] = true
			admitted = append(admitted, i)
			indices = indices[1:]
		}
		return indices
	}
	fresh = take(fresh, min(remaining, reserve))
	take(old, remaining)
	take(fresh, remaining)
	slices.Reverse(admitted)
	return keep, admitted
}

// satSum adds nonnegative estimates without wrapping a full window to zero.
func satSum(costs ...int64) int64 {
	var total int64
	for _, cost := range costs {
		if cost > math.MaxInt64-total {
			return math.MaxInt64
		}
		total += cost
	}
	return total
}

func estimateText(s string) int64 {
	return estimateBytes(int64(len(s)))
}

func estimateBytes(b int64) int64 {
	if b <= 0 {
		return 0
	}
	q, r := b/10, b%10
	return satSum(q*3, (r*3+9)/10)
}

func estimateTools(tools []llm.ToolDefinition) int64 {
	var total int64
	for _, t := range tools {
		total = satSum(total, estimateText(t.Name), estimateText(t.Description), estimateText(string(t.Parameters)))
	}
	return total
}

func estimateItems(items []llm.InputItem) int64 {
	var total int64
	for _, item := range items {
		total = satSum(total, estimateItem(item))
	}
	return total
}

func estimateItem(item llm.InputItem) int64 {
	const overhead = 8
	switch v := item.(type) {
	case llm.MessageItem:
		return satSum(overhead, estimateContent(int64(len(v.Text)), v.Parts))
	case llm.ToolCallItem:
		return satSum(overhead, estimateText(v.Name), estimateText(string(v.Arguments)))
	case llm.ToolResultItem:
		return satSum(overhead, estimateText(v.Name), estimateContent(int64(len(v.Output)), v.Parts))
	case llm.ReasoningItem:
		return satSum(overhead, estimateText(v.Text))
	case llm.UnknownItem:
		var preview int64
		if len(v.Parts) != 0 {
			preview = estimateContent(0, v.Parts)
		} else {
			preview = estimateText(v.Text)
		}
		return max(satSum(overhead, preview), estimateResponses(v))
	default:
		return overhead
	}
}

// Same-origin replay keeps the native item intact. Price its readable content
// without charging the preview twice or treating opaque bytes as text.
func estimateResponses(item llm.UnknownItem) int64 {
	if !item.Protocol.IsResponses() || len(item.Raw) == 0 {
		return 0
	}
	projected, err := portableResponsesUnknown(item, llm.RoleUser, nil)
	if err != nil || projected.item == nil {
		return 0
	}
	return estimateItem(projected.item)
}

func estimateContent(textBytes int64, parts []llm.ContentPart) int64 {
	var extra int64
	for _, p := range parts {
		textBytes = satSum(textBytes, int64(len(p.Text)))
		extra = satSum(extra, estimateText(p.Filename))
		switch p.Type {
		case llm.ContentPartTypeText:
		case llm.ContentPartTypeImageURL, llm.ContentPartTypeImageBase64:
			extra = satSum(extra, imageEstimate)
		case llm.ContentPartTypeFile:
			extra = satSum(extra, fileEstimate)
		}
	}
	return satSum(estimateBytes(textBytes), extra)
}

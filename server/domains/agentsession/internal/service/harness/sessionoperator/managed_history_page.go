package sessionoperator

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"unicode/utf8"

	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const (
	managedTruncatedText     = "record exceeded response size budget; content omitted"
	managedMaxMinimalNameLen = 256
	managedMaxMinimalRoleLen = 128
)

type managedHistoryBounds struct {
	From     int64
	FromPart *int32
	To       *int64
	ToPart   *int32
}

type managedHistoryNext struct {
	From     int64  `json:"from"`
	FromPart *int32 `json:"from_part,omitzero"`
	To       *int64 `json:"to"`
	ToPart   *int32 `json:"to_part,omitzero"`
}

type encodedManagedRecord struct {
	rec         managedRecord
	commitIndex int64
	data        []byte
}

func managedHistoryPageJSON(
	head op.HistoryHead,
	items []managedRecord,
	bounds managedHistoryBounds,
	pageNext *op.HistoryRange,
	fromEnd bool,
	budget int,
) ([]byte, error) {
	if budget <= 0 {
		budget = managedMaxReplyBytes
	}
	if bounds.From <= 0 {
		bounds.From = 1
	}
	filtered := filterManagedRecordsByPart(items, bounds)
	nextIfAll := managedNextIfAll(bounds, pageNext, fromEnd)
	if len(filtered) == 0 {
		return assembleManagedHistoryJSON(managedHead(head), nil, nextIfAll)
	}
	encoded, err := encodeManagedRecords(filtered)
	if err != nil {
		return nil, err
	}
	envHead := managedHead(head)
	if fits, okErr := managedRecordsFit(envHead, encoded, nextIfAll, budget); okErr != nil {
		return nil, okErr
	} else if fits {
		return assembleManagedHistoryJSON(envHead, encoded, nextIfAll)
	}
	groups := groupEncodedManagedRecords(encoded)
	if fromEnd {
		return packManagedHistoryBackward(envHead, groups, bounds, nextIfAll, budget)
	}
	return packManagedHistoryForward(envHead, groups, bounds, nextIfAll, budget)
}

func filterManagedRecordsByPart(items []managedRecord, bounds managedHistoryBounds) []managedRecord {
	if bounds.FromPart == nil && bounds.ToPart == nil {
		return items
	}
	out := make([]managedRecord, 0, len(items))
	for _, rec := range items {
		if rec.Pos != nil {
			if bounds.FromPart != nil && rec.Pos.CommitIndex == bounds.From && rec.Pos.PartIndex < *bounds.FromPart {
				continue
			}
			if bounds.ToPart != nil && bounds.To != nil && rec.Pos.CommitIndex == *bounds.To && rec.Pos.PartIndex > *bounds.ToPart {
				continue
			}
		}
		out = append(out, rec)
	}
	return out
}

func encodeManagedRecords(items []managedRecord) ([]encodedManagedRecord, error) {
	out := make([]encodedManagedRecord, len(items))
	for i, rec := range items {
		raw, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		var ci int64
		if rec.Pos != nil {
			ci = rec.Pos.CommitIndex
		}
		out[i] = encodedManagedRecord{rec: rec, commitIndex: ci, data: raw}
	}
	return out, nil
}

func groupEncodedManagedRecords(items []encodedManagedRecord) [][]encodedManagedRecord {
	var groups [][]encodedManagedRecord
	for _, item := range items {
		if len(groups) == 0 || groups[len(groups)-1][0].commitIndex != item.commitIndex {
			groups = append(groups, []encodedManagedRecord{item})
			continue
		}
		last := len(groups) - 1
		groups[last] = append(groups[last], item)
	}
	return groups
}

func packManagedHistoryForward(
	head managedHead,
	groups [][]encodedManagedRecord,
	bounds managedHistoryBounds,
	nextIfAll *managedHistoryNext,
	budget int,
) ([]byte, error) {
	var selected []encodedManagedRecord
	selectedBytes := 0
	for gi, group := range groups {
		nextAfterGroup := nextIfAll
		if gi < len(groups)-1 {
			nextAfterGroup = managedNextBeforeGroup(groups[gi+1], bounds)
		}
		groupBytes := encodedSliceBytes(group)
		extra := groupBytes
		if len(selected) > 0 {
			extra++
		}
		overhead, err := managedFrameLen(head, nextAfterGroup)
		if err != nil {
			return nil, err
		}
		if overhead+selectedBytes+extra <= budget {
			selected = append(selected, group...)
			selectedBytes += extra
			continue
		}
		if len(selected) > 0 {
			return assembleManagedHistoryJSON(head, selected, managedNextBeforeGroup(group, bounds))
		}
		return packSingleGroupForward(head, group, bounds, nextAfterGroup, budget)
	}
	return assembleManagedHistoryJSON(head, selected, nextIfAll)
}

func packSingleGroupForward(
	head managedHead,
	group []encodedManagedRecord,
	bounds managedHistoryBounds,
	nextAfterGroup *managedHistoryNext,
	budget int,
) ([]byte, error) {
	var selected []encodedManagedRecord
	selectedBytes := 0
	for pi, item := range group {
		nextAfterPart := nextAfterGroup
		if pi < len(group)-1 {
			nextAfterPart = managedNextAtPartForward(group[pi+1], bounds)
		}
		extra := len(item.data)
		if len(selected) > 0 {
			extra++
		}
		overhead, err := managedFrameLen(head, nextAfterPart)
		if err != nil {
			return nil, err
		}
		if overhead+selectedBytes+extra <= budget {
			selected = append(selected, item)
			selectedBytes += extra
			continue
		}
		if len(selected) > 0 {
			return assembleManagedHistoryJSON(head, selected, managedNextAtPartForward(item, bounds))
		}
		minimal, minErr := encodeMinimalManagedRecord(item, budget-overhead)
		if minErr != nil {
			return nil, minErr
		}
		return assembleManagedHistoryJSON(head, []encodedManagedRecord{minimal}, nextAfterPart)
	}
	return assembleManagedHistoryJSON(head, selected, nextAfterGroup)
}

func packManagedHistoryBackward(
	head managedHead,
	groups [][]encodedManagedRecord,
	bounds managedHistoryBounds,
	nextIfAll *managedHistoryNext,
	budget int,
) ([]byte, error) {
	var selected []encodedManagedRecord
	selectedBytes := 0
	for gi, group := range slices.Backward(groups) {
		nextAfterGroup := nextIfAll
		if gi > 0 {
			nextAfterGroup = managedNextAfterGroupBackward(groups[gi-1], bounds)
		}
		groupBytes := encodedSliceBytes(group)
		extra := groupBytes
		if len(selected) > 0 {
			extra++
		}
		overhead, err := managedFrameLen(head, nextAfterGroup)
		if err != nil {
			return nil, err
		}
		if overhead+selectedBytes+extra <= budget {
			selected = append(selected, group...)
			selectedBytes += extra
			continue
		}
		if len(selected) > 0 {
			return assembleManagedHistoryJSON(head, restoreChronological(selected), managedNextAfterGroupBackward(group, bounds))
		}
		return packSingleGroupBackward(head, group, bounds, nextAfterGroup, budget)
	}
	return assembleManagedHistoryJSON(head, restoreChronological(selected), nextIfAll)
}

func packSingleGroupBackward(
	head managedHead,
	group []encodedManagedRecord,
	bounds managedHistoryBounds,
	nextAfterGroup *managedHistoryNext,
	budget int,
) ([]byte, error) {
	var selected []encodedManagedRecord
	selectedBytes := 0
	for pi, item := range slices.Backward(group) {
		nextAfterPart := nextAfterGroup
		if pi > 0 {
			nextAfterPart = managedNextAtPartBackward(group[pi-1], bounds)
		}
		extra := len(item.data)
		if len(selected) > 0 {
			extra++
		}
		overhead, err := managedFrameLen(head, nextAfterPart)
		if err != nil {
			return nil, err
		}
		if overhead+selectedBytes+extra <= budget {
			selected = append(selected, item)
			selectedBytes += extra
			continue
		}
		if len(selected) > 0 {
			reverseEncoded(selected)
			return assembleManagedHistoryJSON(head, selected, managedNextAtPartBackward(item, bounds))
		}
		minimal, minErr := encodeMinimalManagedRecord(item, budget-overhead)
		if minErr != nil {
			return nil, minErr
		}
		return assembleManagedHistoryJSON(head, []encodedManagedRecord{minimal}, nextAfterPart)
	}
	reverseEncoded(selected)
	return assembleManagedHistoryJSON(head, selected, nextAfterGroup)
}

// restoreChronological reverses group insertion order while keeping parts within
// each group in their original ascending part_index order.
func restoreChronological(reversedGroups []encodedManagedRecord) []encodedManagedRecord {
	if len(reversedGroups) <= 1 {
		return reversedGroups
	}
	reverseEncoded(reversedGroups)
	start := 0
	for i := 1; i <= len(reversedGroups); i++ {
		if i == len(reversedGroups) || reversedGroups[i].commitIndex != reversedGroups[start].commitIndex {
			reverseEncoded(reversedGroups[start:i])
			start = i
		}
	}
	return reversedGroups
}

func reverseEncoded(items []encodedManagedRecord) {
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
}

func encodedSliceBytes(items []encodedManagedRecord) int {
	total := 0
	for i, item := range items {
		if i > 0 {
			total++
		}
		total += len(item.data)
	}
	return total
}

func managedNextIfAll(bounds managedHistoryBounds, pageNext *op.HistoryRange, fromEnd bool) *managedHistoryNext {
	if pageNext == nil {
		return nil
	}
	if fromEnd {
		return &managedHistoryNext{
			From:     bounds.From,
			FromPart: cloneInt32Ptr(bounds.FromPart),
			To:       cloneInt64Ptr(pageNext.UpTo),
		}
	}
	to := bounds.To
	if to == nil {
		to = pageNext.UpTo
	}
	return &managedHistoryNext{
		From:   pageNext.After + 1,
		To:     cloneInt64Ptr(to),
		ToPart: cloneInt32Ptr(bounds.ToPart),
	}
}

func managedNextBeforeGroup(nextGroup []encodedManagedRecord, bounds managedHistoryBounds) *managedHistoryNext {
	return &managedHistoryNext{
		From:   nextGroup[0].commitIndex,
		To:     cloneInt64Ptr(bounds.To),
		ToPart: cloneInt32Ptr(bounds.ToPart),
	}
}

func managedNextAtPartForward(nextItem encodedManagedRecord, bounds managedHistoryBounds) *managedHistoryNext {
	next := &managedHistoryNext{
		From:   nextItem.commitIndex,
		To:     cloneInt64Ptr(bounds.To),
		ToPart: cloneInt32Ptr(bounds.ToPart),
	}
	if nextItem.rec.Pos != nil {
		next.FromPart = new(nextItem.rec.Pos.PartIndex)
	}
	return next
}

func managedNextAfterGroupBackward(prevGroup []encodedManagedRecord, bounds managedHistoryBounds) *managedHistoryNext {
	return &managedHistoryNext{
		From:     bounds.From,
		FromPart: cloneInt32Ptr(bounds.FromPart),
		To:       new(prevGroup[0].commitIndex),
	}
}

func managedNextAtPartBackward(prevItem encodedManagedRecord, bounds managedHistoryBounds) *managedHistoryNext {
	next := &managedHistoryNext{
		From:     bounds.From,
		FromPart: cloneInt32Ptr(bounds.FromPart),
		To:       new(prevItem.commitIndex),
	}
	if prevItem.rec.Pos != nil {
		next.ToPart = new(prevItem.rec.Pos.PartIndex)
	}
	return next
}

func managedRecordsFit(head managedHead, items []encodedManagedRecord, next *managedHistoryNext, budget int) (bool, error) {
	overhead, err := managedFrameLen(head, next)
	if err != nil {
		return false, err
	}
	return overhead+encodedSliceBytes(items) <= budget, nil
}

func managedFrameLen(head managedHead, next *managedHistoryNext) (int, error) {
	prefix, suffix, err := marshalManagedHistoryFrame(head, next)
	if err != nil {
		return 0, err
	}
	return len(prefix) + len(suffix), nil
}

func marshalManagedHistoryFrame(head managedHead, next *managedHistoryNext) ([]byte, []byte, error) {
	base, err := json.Marshal(struct {
		managedHead
		Items []jsontext.Value    `json:"items"`
		Next  *managedHistoryNext `json:"next,omitzero"`
	}{head, []jsontext.Value{}, next})
	if err != nil {
		return nil, nil, err
	}
	const marker = `"items":[]`
	idx := bytes.Index(base, []byte(marker))
	if idx < 0 {
		return nil, nil, errors.New("failed to locate items array in history envelope")
	}
	split := idx + len(`"items":[`)
	return base[:split], base[split:], nil
}

func assembleManagedHistoryJSON(head managedHead, items []encodedManagedRecord, next *managedHistoryNext) ([]byte, error) {
	prefix, suffix, err := marshalManagedHistoryFrame(head, next)
	if err != nil {
		return nil, err
	}
	total := len(prefix) + len(suffix) + encodedSliceBytes(items)
	var buf bytes.Buffer
	buf.Grow(total)
	buf.Write(prefix)
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(item.data)
	}
	buf.Write(suffix)
	return buf.Bytes(), nil
}

func encodeMinimalManagedRecord(item encodedManagedRecord, avail int) (encodedManagedRecord, error) {
	candidates := minimalManagedRecordCandidates(item.rec)
	var (
		lastRec  managedRecord
		lastData []byte
	)
	for _, candidate := range candidates {
		raw, err := json.Marshal(candidate)
		if err != nil {
			return encodedManagedRecord{}, err
		}
		lastRec, lastData = candidate, raw
		if len(raw) <= avail {
			return encodedManagedRecord{rec: candidate, commitIndex: item.commitIndex, data: raw}, nil
		}
	}
	return encodedManagedRecord{rec: lastRec, commitIndex: item.commitIndex, data: lastData}, nil
}

func minimalManagedRecordCandidates(rec managedRecord) []managedRecord {
	note := managedTruncatedText
	if len(rec.Tools) > 0 {
		note += " (" + strconv.Itoa(len(rec.Tools)) + " tools)"
	}
	base := managedRecord{
		Pos:        rec.Pos,
		CommitType: rec.CommitType,
		CreatedAt:  rec.CreatedAt,
		MessageID:  rec.MessageID,
		AskID:      rec.AskID,
		Role:       rec.Role,
		Outcome:    rec.Outcome,
		Truncated:  true,
		Text:       note,
		Tool:       minimalManagedTool(rec.Tool),
		Event:      minimalManagedEvent(rec.Event, false),
	}
	compact := base
	compact.Event = minimalManagedEvent(rec.Event, true)
	bare := managedRecord{Pos: rec.Pos, CommitType: rec.CommitType, Truncated: true}
	if rec.Event != nil {
		bare.Event = &managedEvent{Kind: rec.Event.Kind}
	}
	if len(rec.Tools) == 0 {
		return []managedRecord{base, compact, bare}
	}
	withTools := base
	withTools.Tools = make([]managedTool, len(rec.Tools))
	for i, t := range rec.Tools {
		withTools.Tools[i] = *minimalManagedTool(&t)
	}
	return []managedRecord{withTools, base, compact, bare}
}

func minimalManagedTool(tool *managedTool) *managedTool {
	if tool == nil {
		return nil
	}
	return &managedTool{
		InstanceID: tool.InstanceID,
		Name:       tool.Name,
		IsError:    tool.IsError,
		Settlement: tool.Settlement,
	}
}

func minimalManagedEvent(ev *managedEvent, compact bool) *managedEvent {
	if ev == nil {
		return nil
	}
	out := &managedEvent{
		Kind:                ev.Kind,
		SubagentID:          ev.SubagentID,
		ChildConversationID: ev.ChildConversationID,
		AskID:               ev.AskID,
		ExpectedRevertClock: ev.ExpectedRevertClock,
		Outcome:             ev.Outcome,
		CompletionEventID:   ev.CompletionEventID,
	}
	if !compact {
		out.ScheduleID = ev.ScheduleID
		out.EventID = ev.EventID
		out.ChildName = truncateUTF8To(ev.ChildName, managedMaxMinimalNameLen)
		out.Role = truncateUTF8To(ev.Role, managedMaxMinimalRoleLen)
	}
	return out
}

func truncateUTF8To(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "...[truncated]"
	limit := max(0, maxBytes-len(suffix))
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + suffix
}

func cloneInt32Ptr(v *int32) *int32 {
	if v == nil {
		return nil
	}
	return new(*v)
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	return new(*v)
}

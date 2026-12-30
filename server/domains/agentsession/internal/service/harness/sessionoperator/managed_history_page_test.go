package sessionoperator

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

type decodedManagedHistoryPage struct {
	RevertClock     int64               `json:"revert_clock"`
	HeadCommitIndex int64               `json:"head_commit_index"`
	Items           []managedRecord     `json:"items"`
	Next            *managedHistoryNext `json:"next"`
}

func makePosRecord(commit int64, part int32, text string) managedRecord {
	return managedRecord{
		Pos:        &managedPosition{CommitIndex: commit, PartIndex: part},
		CommitType: op.HistoryIndexEventSteerUserMessage,
		Role:       "user",
		Text:       text,
	}
}

func decodeHistoryPage(t *testing.T, data []byte, budget int) decodedManagedHistoryPage {
	t.Helper()
	if len(data) > budget {
		t.Fatalf("page size %d exceeds budget %d", len(data), budget)
	}
	if len(data) >= toolipc.MaxStream {
		t.Fatalf("page size %d must be strictly less than MaxStream %d", len(data), toolipc.MaxStream)
	}
	if bytes.ContainsRune(data, '\n') {
		t.Fatalf("page JSON must be compact without newlines")
	}
	var page decodedManagedHistoryPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("invalid page JSON: %v\n%s", err, data)
	}
	return page
}

func collectAllPages(
	t *testing.T,
	head op.HistoryHead,
	all []managedRecord,
	initBounds managedHistoryBounds,
	fromEnd bool,
	groupLimit int,
	budget int,
) ([]managedPosition, []decodedManagedHistoryPage) {
	t.Helper()
	bounds := initBounds
	var (
		seen  []managedPosition
		pages []decodedManagedHistoryPage
	)
	for step := range 200 {
		subset, storeNext := simulateStoreWindow(all, bounds, fromEnd, groupLimit)
		raw, err := managedHistoryPageJSON(head, subset, bounds, storeNext, fromEnd, budget)
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		page := decodeHistoryPage(t, raw, budget)
		pages = append(pages, page)
		for _, item := range page.Items {
			if item.Pos == nil {
				t.Fatalf("step %d: missing pos on emitted item", step)
			}
			pos := *item.Pos
			if slices.Contains(seen, pos) {
				t.Fatalf("step %d: duplicate position %+v across pages", step, pos)
			}
			seen = append(seen, pos)
		}
		if page.Next == nil {
			return seen, pages
		}
		assertCursorMoves(t, bounds, *page.Next, fromEnd)
		bounds = managedHistoryBounds{
			From:     page.Next.From,
			FromPart: cloneInt32Ptr(page.Next.FromPart),
			To:       cloneInt64Ptr(page.Next.To),
			ToPart:   cloneInt32Ptr(page.Next.ToPart),
		}
	}
	t.Fatal("pagination did not terminate within 200 steps")
	return nil, nil
}

func assertCursorMoves(t *testing.T, prev managedHistoryBounds, next managedHistoryNext, fromEnd bool) {
	t.Helper()
	if fromEnd {
		if prev.To == nil || next.To == nil {
			t.Fatalf("backward paging lost To bound: prev=%+v next=%+v", prev, next)
		}
		if next.From != prev.From {
			t.Fatalf("backward paging mutated From bound: prev=%+v next=%+v", prev, next)
		}
		if *next.To > *prev.To {
			t.Fatalf("backward cursor moved forward: prev=%+v next=%+v", prev, next)
		}
		if *next.To == *prev.To {
			if next.ToPart == nil || (prev.ToPart != nil && *next.ToPart >= *prev.ToPart) {
				t.Fatalf("backward part cursor failed to advance: prev=%+v next=%+v", prev, next)
			}
		}
		return
	}
	if prev.To != nil && (next.To == nil || *next.To != *prev.To) {
		t.Fatalf("forward paging mutated To bound: prev=%+v next=%+v", prev, next)
	}
	if next.From < prev.From {
		t.Fatalf("forward cursor moved backward: prev=%+v next=%+v", prev, next)
	}
	if next.From == prev.From {
		if next.FromPart == nil || (prev.FromPart != nil && *next.FromPart <= *prev.FromPart) {
			t.Fatalf("forward part cursor failed to advance: prev=%+v next=%+v", prev, next)
		}
	}
}

func simulateStoreWindow(all []managedRecord, bounds managedHistoryBounds, fromEnd bool, groupLimit int) ([]managedRecord, *op.HistoryRange) {
	end := int64(1 << 30)
	if bounds.To != nil {
		end = *bounds.To
	}
	var groups []int64
	byCommit := map[int64][]managedRecord{}
	for _, rec := range all {
		ci := rec.Pos.CommitIndex
		if ci < bounds.From || ci > end {
			continue
		}
		if _, ok := byCommit[ci]; !ok {
			groups = append(groups, ci)
		}
		byCommit[ci] = append(byCommit[ci], rec)
	}
	slices.Sort(groups)
	if len(groups) == 0 {
		return nil, nil
	}
	if groupLimit <= 0 || len(groups) <= groupLimit {
		var out []managedRecord
		for _, ci := range groups {
			out = append(out, byCommit[ci]...)
		}
		return out, nil
	}
	if fromEnd {
		selected := groups[len(groups)-groupLimit:]
		remaining := groups[:len(groups)-groupLimit]
		var out []managedRecord
		for _, ci := range selected {
			out = append(out, byCommit[ci]...)
		}
		last := remaining[len(remaining)-1]
		return out, &op.HistoryRange{After: bounds.From - 1, UpTo: &last}
	}
	selected := groups[:groupLimit]
	var out []managedRecord
	for _, ci := range selected {
		out = append(out, byCommit[ci]...)
	}
	return out, &op.HistoryRange{After: selected[len(selected)-1], UpTo: cloneInt64Ptr(bounds.To)}
}

func expectedPositions(all []managedRecord, bounds managedHistoryBounds) []managedPosition {
	end := int64(1 << 30)
	if bounds.To != nil {
		end = *bounds.To
	}
	var out []managedPosition
	for _, rec := range all {
		pos := *rec.Pos
		if pos.CommitIndex < bounds.From || pos.CommitIndex > end {
			continue
		}
		if bounds.FromPart != nil && pos.CommitIndex == bounds.From && pos.PartIndex < *bounds.FromPart {
			continue
		}
		if bounds.ToPart != nil && pos.CommitIndex == end && pos.PartIndex > *bounds.ToPart {
			continue
		}
		out = append(out, pos)
	}
	return out
}

func TestManagedHistoryPaginationConvergence(t *testing.T) {
	t.Parallel()
	escaped := strings.Repeat(`"quote"\backslash`+"\u001b\t", 20)
	utf8Text := strings.Repeat("中文🙂", 50)
	all := make([]managedRecord, 0, 11)
	for _, part := range []int32{0, 1} {
		all = append(all, makePosRecord(10, part, strings.Repeat("a", 240)))
	}
	for _, part := range []int32{0, 2, 5, 7, 9} {
		all = append(all, makePosRecord(12, part, escaped+fmt.Sprintf("-p%d", part)))
	}
	for _, part := range []int32{0, 1, 2} {
		all = append(all, makePosRecord(15, part, utf8Text+fmt.Sprintf("-p%d", part)))
	}
	all = append(all, makePosRecord(18, 0, strings.Repeat("z", 120)))

	head := op.HistoryHead{RevertClock: 3, HeadCommitIndex: 20}
	cases := []struct {
		name       string
		bounds     managedHistoryBounds
		fromEnd    bool
		groupLimit int
		budget     int
	}{
		{"forward full range", managedHistoryBounds{From: 10, To: new(int64(18))}, false, 4, 1200},
		{"backward full range", managedHistoryBounds{From: 10, To: new(int64(18))}, true, 4, 1200},
		{"forward restricted range", managedHistoryBounds{From: 12, FromPart: new(int32(2)), To: new(int64(15)), ToPart: new(int32(1))}, false, 2, 1100},
		{"backward restricted range", managedHistoryBounds{From: 12, FromPart: new(int32(2)), To: new(int64(15)), ToPart: new(int32(1))}, true, 2, 1100},
		{"same commit forward", managedHistoryBounds{From: 12, FromPart: new(int32(0)), To: new(int64(12)), ToPart: new(int32(9))}, false, 2, 1000},
		{"same commit backward", managedHistoryBounds{From: 12, FromPart: new(int32(0)), To: new(int64(12)), ToPart: new(int32(9))}, true, 2, 1000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seen, pages := collectAllPages(t, head, all, tc.bounds, tc.fromEnd, tc.groupLimit, tc.budget)
			want := expectedPositions(all, tc.bounds)
			slices.SortFunc(seen, comparePos)
			slices.SortFunc(want, comparePos)
			if !reflect.DeepEqual(seen, want) {
				t.Fatalf("union mismatch:\ngot  %+v\nwant %+v", seen, want)
			}
			if pages[len(pages)-1].Next != nil {
				t.Fatalf("last page retained next cursor: %+v", pages[len(pages)-1].Next)
			}
		})
	}
}

func TestManagedHistoryPrefersWholeGroupsBeforePartSplit(t *testing.T) {
	t.Parallel()
	head := op.HistoryHead{RevertClock: 1, HeadCommitIndex: 25}
	items := []managedRecord{
		makePosRecord(21, 0, strings.Repeat("a", 150)),
		makePosRecord(22, 0, strings.Repeat("b", 180)),
		makePosRecord(22, 1, strings.Repeat("c", 180)),
	}
	raw, err := managedHistoryPageJSON(head, items, managedHistoryBounds{From: 21, To: new(int64(25))}, nil, false, 450)
	if err != nil {
		t.Fatal(err)
	}
	page := decodeHistoryPage(t, raw, 450)
	if len(page.Items) != 1 || page.Items[0].Pos.CommitIndex != 21 {
		t.Fatalf("expected whole commit 21 only, got %+v", page.Items)
	}
	if page.Next == nil || page.Next.From != 22 || page.Next.FromPart != nil || page.Next.To == nil || *page.Next.To != 25 {
		t.Fatalf("expected whole-group next cursor without from_part, got %+v", page.Next)
	}
}

func TestManagedHistoryPartZeroIsNotOmitted(t *testing.T) {
	t.Parallel()
	head := op.HistoryHead{RevertClock: 2, HeadCommitIndex: 30}
	items := []managedRecord{
		makePosRecord(22, 0, strings.Repeat("a", 300)),
		makePosRecord(22, 1, strings.Repeat("b", 300)),
	}
	raw, err := managedHistoryPageJSON(head, items, managedHistoryBounds{From: 20, To: new(int64(22))}, nil, true, 500)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"to_part":0`)) {
		t.Fatalf("expected explicit to_part:0 in JSON, got %s", raw)
	}
	page := decodeHistoryPage(t, raw, 500)
	if page.Next == nil || page.Next.From != 20 || page.Next.To == nil || *page.Next.To != 22 || page.Next.ToPart == nil || *page.Next.ToPart != 0 {
		t.Fatalf("unexpected backward zero-part cursor: %+v", page.Next)
	}

	next := managedNextAtPartForward(encodedManagedRecord{
		rec:         makePosRecord(22, 0, ""),
		commitIndex: 22,
	}, managedHistoryBounds{From: 22, To: new(int64(30))})
	enc, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(enc, []byte(`"from_part":0`)) {
		t.Fatalf("expected explicit from_part:0 in JSON, got %s", enc)
	}
}

func TestManagedHistoryTruncatesOversizedSingleRecord(t *testing.T) {
	t.Parallel()
	head := op.HistoryHead{RevertClock: 4, HeadCommitIndex: 10}
	tools := make([]managedTool, 200)
	for i := range tools {
		tools[i] = managedTool{
			InstanceID: fmt.Sprintf("inst-%03d", i),
			Name:       "spawn_script",
			Arguments:  strings.Repeat(`"x"`, 120),
		}
	}
	items := []managedRecord{
		{
			Pos:        &managedPosition{CommitIndex: 5, PartIndex: 0},
			CommitType: op.HistorySnapshotPendingTools,
			Tools:      tools,
		},
		makePosRecord(5, 1, "follow-up"),
	}
	raw, err := managedHistoryPageJSON(head, items, managedHistoryBounds{From: 5, To: new(int64(10))}, nil, false, managedMaxReplyBytes)
	if err != nil {
		t.Fatal(err)
	}
	page := decodeHistoryPage(t, raw, managedMaxReplyBytes)
	if len(page.Items) != 1 || !page.Items[0].Truncated {
		t.Fatalf("expected single truncated projection, got %+v", page.Items)
	}
	if page.Items[0].Pos == nil || page.Items[0].Pos.CommitIndex != 5 || page.Items[0].Pos.PartIndex != 0 {
		t.Fatalf("truncated projection lost position: %+v", page.Items[0].Pos)
	}
	if page.Next == nil || page.Next.From != 5 || page.Next.FromPart == nil || *page.Next.FromPart != 1 || page.Next.To == nil || *page.Next.To != 10 {
		t.Fatalf("expected next cursor at (5,1), got %+v", page.Next)
	}
	if !strings.Contains(page.Items[0].Text, "200 tools") {
		t.Fatalf("expected tool count in truncation note, got %q", page.Items[0].Text)
	}
}

func TestManagedHistoryAdvancesPastEmptyFilteredCommit(t *testing.T) {
	t.Parallel()
	head := op.HistoryHead{RevertClock: 1, HeadCommitIndex: 30}
	items := []managedRecord{
		makePosRecord(22, 0, "before"),
		makePosRecord(22, 1, "before"),
	}
	storeNext := &op.HistoryRange{After: 22, UpTo: new(int64(30))}
	raw, err := managedHistoryPageJSON(head, items, managedHistoryBounds{From: 22, FromPart: new(int32(6)), To: new(int64(30))}, storeNext, false, managedMaxReplyBytes)
	if err != nil {
		t.Fatal(err)
	}
	page := decodeHistoryPage(t, raw, managedMaxReplyBytes)
	if len(page.Items) != 0 {
		t.Fatalf("expected empty filtered items, got %+v", page.Items)
	}
	if page.Next == nil || page.Next.From != 23 || page.Next.FromPart != nil || page.Next.To == nil || *page.Next.To != 30 {
		t.Fatalf("expected forward advance past filtered commit, got %+v", page.Next)
	}
}

func TestManagedHistoryRealBudgetEscapedRecords(t *testing.T) {
	t.Parallel()
	head := op.HistoryHead{RevertClock: 5, HeadCommitIndex: 10}
	escaped := strings.Repeat(`"`+"\x01"+`\`, 2000)
	items := make([]managedRecord, 0, 8)
	for i := range int32(8) {
		items = append(items, managedRecord{
			Pos:        &managedPosition{CommitIndex: 3, PartIndex: i},
			CommitType: op.HistoryWorkCompletedTool,
			Tool: &managedTool{
				InstanceID: fmt.Sprintf("i-%d", i),
				Name:       "read_output",
				Arguments:  escaped,
				Result:     escaped,
			},
		})
	}
	seen, pages := collectAllPages(t, head, items, managedHistoryBounds{From: 3, To: new(int64(10))}, false, 10, managedMaxReplyBytes)
	if len(pages) < 2 {
		t.Fatalf("expected multiple pages under 56 KiB budget, got %d", len(pages))
	}
	want := expectedPositions(items, managedHistoryBounds{From: 3, To: new(int64(10))})
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("positions mismatch: got %+v want %+v", seen, want)
	}
}

func comparePos(a, b managedPosition) int {
	if a.CommitIndex != b.CommitIndex {
		if a.CommitIndex < b.CommitIndex {
			return -1
		}
		return 1
	}
	if a.PartIndex < b.PartIndex {
		return -1
	}
	if a.PartIndex > b.PartIndex {
		return 1
	}
	return 0
}

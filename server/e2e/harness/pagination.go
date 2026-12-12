package harness

import (
	"context"
	"encoding/base64"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const defaultPaginationSeamMaxPages = 64

// SeamPage captures the normalized IDs and sealed bidirectional page tokens returned by one RPC call.
type SeamPage struct {
	// IDs holds the canonical item identifiers returned on this page in wire display order.
	IDs []string
	// NextPageToken is the sealed forward cursor returned by the RPC, or empty at the end of the list.
	NextPageToken string
	// PrevPageToken is the sealed backward cursor returned by the RPC, or empty on Page 1.
	PrevPageToken string
}

// PaginationSeamSpec configures RunPaginationSeam to verify forward/backward keyset paging,
// interleaved live database mutations, mid-walk page_size changes, and backward short-leading-page fallback.
type PaginationSeamSpec struct {
	// Name labels test failure diagnostics for this paginated endpoint.
	Name string
	// PageSize is the initial page size for Page 1 and backward walks (must be >= 1).
	PageSize int32
	// MidWalkPageSize is applied starting on forward Page 2 to prove page_size is excluded from cursor AAD.
	// Defaults to PageSize + 1 when <= 0.
	MidWalkPageSize int32
	// UntouchedIDs lists pre-existing rows in canonical forward order that are never deleted or re-ordered
	// during the forward walk; every ID must appear exactly once in this exact relative order.
	UntouchedIDs []string
	// Fetch executes one paginated RPC call with the requested pageSize and pageToken.
	Fetch func(ctx context.Context, pageSize int32, pageToken string) (SeamPage, error)
	// OnAfterForwardPage is called after each forward page fetch (pageNum is 1-based) to interleave
	// real runtime-role INSERT/UPDATE/DELETE mutations between page fetches.
	OnAfterForwardPage func(pageNum int, page SeamPage)
	// FetchLiveCanonical returns the full live canonical ID order after forward mutations so the backward
	// walk can assert exact display ordering, zero duplicates, and full coverage back to Page 1.
	FetchLiveCanonical func(ctx context.Context) []string
	// DeleteLeadingRowsForFallback is invoked with Page 1's IDs to delete enough leading rows so a subsequent
	// backward fetch from Page 2's prev_page_token sees fewer than PageSize rows and triggers Page 1 fallback.
	DeleteLeadingRowsForFallback func(page1IDs []string)
	// MaxPages bounds the walk to prevent accidental infinite pagination loops (defaults to 64).
	MaxPages int
}

// PaginationSeamResult exposes pages and tokens captured during RunPaginationSeam for follow-up AAD probes.
type PaginationSeamResult struct {
	// ForwardPages records every page returned during the forward walk.
	ForwardPages []SeamPage
	// ForwardIDs is the flattened ID sequence collected during the forward walk.
	ForwardIDs []string
	// BackwardPages records every page returned during the backward walk (newest step first).
	BackwardPages []SeamPage
	// FirstNextToken is Page 1's next_page_token from the forward walk.
	FirstNextToken string
	// LastPrevToken is the last non-empty forward page's prev_page_token.
	LastPrevToken string
}

// RunPaginationSeam executes a three-phase real-database keyset pagination verification:
//  1. Forward walk with interleaved mutations and mid-walk page_size change (zero duplicates, all untouched rows
//     visited once in canonical relative order, strict prev_page_token emptiness on Page 1).
//  2. Full backward walk from the last forward page back to Page 1 (zero duplicates on non-terminal steps,
//     exact canonical forward display order on every page, terminating with empty prev_page_token).
//  3. Optional short-leading-page fallback check when DeleteLeadingRowsForFallback is provided.
func RunPaginationSeam(t *testing.T, spec PaginationSeamSpec) PaginationSeamResult {
	t.Helper()
	validateSeamSpec(t, spec)

	ctx := t.Context()
	midSize := spec.MidWalkPageSize
	if midSize <= 0 {
		midSize = spec.PageSize + 1
	}
	maxPages := spec.MaxPages
	if maxPages <= 0 {
		maxPages = defaultPaginationSeamMaxPages
	}

	res := runForwardSeamWalk(ctx, t, spec, midSize, maxPages)
	runBackwardSeamWalk(ctx, t, spec, &res, maxPages)
	if spec.DeleteLeadingRowsForFallback != nil {
		runShortLeadingFallbackCheck(ctx, t, spec)
	}
	return res
}

// TamperPageToken flips a byte inside a Base64URL-encoded AEAD page token while keeping it syntactically valid Base64URL.
func TamperPageToken(token string) string {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) == 0 {
		if token == "" {
			return "tampered-empty-token"
		}
		last := token[len(token)-1]
		if last == 'A' {
			return token[:len(token)-1] + "B"
		}
		return token[:len(token)-1] + "A"
	}
	raw[len(raw)-1] ^= 0x5A
	return base64.RawURLEncoding.EncodeToString(raw)
}

// AssertInvalidPageToken asserts err is a Connect InvalidArgument error with detail code
// pagination.invalid_page_token and a field violation targeting "page_token".
func AssertInvalidPageToken(tb testing.TB, err error) {
	tb.Helper()
	rpckittest.RequireCode(tb, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
	detail, ok := rpckit.ExtractErrorDetail(err)
	if !ok {
		tb.Fatalf("harness: missing ErrorDetail on invalid_page_token error: %v", err)
	}
	for _, v := range detail.GetFieldViolations() {
		if v.GetField() == "page_token" {
			return
		}
	}
	tb.Fatalf("harness: expected field_violation on \"page_token\", got %+v", detail.GetFieldViolations())
}

func validateSeamSpec(t *testing.T, spec PaginationSeamSpec) {
	t.Helper()
	if spec.Name == "" {
		t.Fatal("harness: PaginationSeamSpec.Name must not be empty")
	}
	if spec.PageSize <= 0 {
		t.Fatalf("harness: %s: PageSize must be positive, got %d", spec.Name, spec.PageSize)
	}
	if spec.Fetch == nil {
		t.Fatalf("harness: %s: Fetch callback must not be nil", spec.Name)
	}
}

func runForwardSeamWalk(
	ctx context.Context,
	t *testing.T,
	spec PaginationSeamSpec,
	midSize int32,
	maxPages int,
) PaginationSeamResult {
	t.Helper()

	var (
		res   PaginationSeamResult
		token string
		seen  = make(map[string]int)
	)

	for pageNum := 1; ; pageNum++ {
		if pageNum > maxPages {
			t.Fatalf("harness: %s: forward walk exceeded %d pages (possible pagination loop)", spec.Name, maxPages)
		}
		reqSize := spec.PageSize
		if pageNum >= 2 {
			reqSize = midSize
		}

		page, err := spec.Fetch(ctx, reqSize, token)
		if err != nil {
			t.Fatalf("harness: %s: forward page %d (size=%d) failed: %v", spec.Name, pageNum, reqSize, err)
		}
		recordForwardPage(t, spec.Name, pageNum, reqSize, page, seen, &res)

		if spec.OnAfterForwardPage != nil {
			spec.OnAfterForwardPage(pageNum, page)
		}
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
	}

	assertUntouchedCanonicalOrder(t, spec.Name, spec.UntouchedIDs, res.ForwardIDs)
	return res
}

func recordForwardPage(
	t *testing.T,
	name string,
	pageNum int,
	reqSize int32,
	page SeamPage,
	seen map[string]int,
	res *PaginationSeamResult,
) {
	t.Helper()
	if len(page.IDs) > int(reqSize) {
		t.Fatalf("harness: %s: forward page %d returned %d items > requested page_size=%d", name, pageNum, len(page.IDs), reqSize)
	}
	if pageNum == 1 {
		if page.PrevPageToken != "" {
			t.Fatalf("harness: %s: forward page 1 must have empty prev_page_token, got %q", name, page.PrevPageToken)
		}
		res.FirstNextToken = page.NextPageToken
	} else if len(page.IDs) > 0 && page.PrevPageToken == "" {
		t.Fatalf("harness: %s: forward page %d with %d items must emit non-empty prev_page_token", name, pageNum, len(page.IDs))
	}
	for _, id := range page.IDs {
		if prevPage, dup := seen[id]; dup {
			t.Fatalf("harness: %s: duplicate ID %q on forward page %d (already seen on page %d)", name, id, pageNum, prevPage)
		}
		seen[id] = pageNum
		res.ForwardIDs = append(res.ForwardIDs, id)
	}
	if len(page.IDs) > 0 && page.PrevPageToken != "" {
		res.LastPrevToken = page.PrevPageToken
	}
	res.ForwardPages = append(res.ForwardPages, page)
}

func assertUntouchedCanonicalOrder(t *testing.T, name string, untouched, observed []string) {
	t.Helper()
	if len(untouched) == 0 {
		return
	}
	posByID := make(map[string]int, len(observed))
	for i, id := range observed {
		posByID[id] = i
	}
	prevPos := -1
	for _, id := range untouched {
		pos, ok := posByID[id]
		if !ok {
			t.Fatalf("harness: %s: untouched canonical row %q missing from forward walk (observed=%v)", name, id, observed)
		}
		if pos <= prevPos {
			t.Fatalf("harness: %s: untouched row %q appeared out of canonical order (pos=%d <= prev=%d; observed=%v)", name, id, pos, prevPos, observed)
		}
		prevPos = pos
	}
}

func runBackwardSeamWalk(
	ctx context.Context,
	t *testing.T,
	spec PaginationSeamSpec,
	res *PaginationSeamResult,
	maxPages int,
) {
	t.Helper()
	if res.LastPrevToken == "" {
		t.Fatalf("harness: %s: forward walk produced no prev_page_token for backward verification (pages=%d)", spec.Name, len(res.ForwardPages))
	}

	lastPage := findLastNonEmptyPage(res.ForwardPages)
	canonical, canonicalIndex := loadCanonicalIndex(ctx, spec.FetchLiveCanonical)

	seen := make(map[string]int, len(lastPage.IDs))
	for _, id := range lastPage.IDs {
		seen[id] = 0
	}

	token := lastPage.PrevPageToken
	prevBoundaryFirst := lastPage.IDs[0]
	covered := make(map[string]bool)
	for step := 1; token != ""; step++ {
		if step > maxPages {
			t.Fatalf("harness: %s: backward walk exceeded %d pages (possible pagination loop)", spec.Name, maxPages)
		}
		page, err := spec.Fetch(ctx, spec.PageSize, token)
		if err != nil {
			t.Fatalf("harness: %s: backward step %d failed: %v", spec.Name, step, err)
		}
		verifyBackwardPage(t, spec, step, page, prevBoundaryFirst, canonical, canonicalIndex, seen, covered)
		res.BackwardPages = append(res.BackwardPages, page)
		prevBoundaryFirst = page.IDs[0]
		token = page.PrevPageToken
	}

	assertBackwardPrefixCovered(t, spec.Name, canonical, canonicalIndex, lastPage.IDs[0], covered)
}

func findLastNonEmptyPage(pages []SeamPage) SeamPage {
	for _, page := range slices.Backward(pages) {
		if len(page.IDs) > 0 {
			return page
		}
	}
	return SeamPage{}
}

func loadCanonicalIndex(ctx context.Context, fetch func(context.Context) []string) ([]string, map[string]int) {
	if fetch == nil {
		return nil, nil
	}
	canonical := fetch(ctx)
	index := make(map[string]int, len(canonical))
	for i, id := range canonical {
		index[id] = i
	}
	return canonical, index
}

func verifyBackwardPage(
	t *testing.T,
	spec PaginationSeamSpec,
	step int,
	page SeamPage,
	prevBoundaryFirst string,
	canonical []string,
	canonicalIndex map[string]int,
	seen map[string]int,
	covered map[string]bool,
) {
	t.Helper()
	if len(page.IDs) == 0 {
		t.Fatalf("harness: %s: backward step %d returned 0 items", spec.Name, step)
	}
	if len(page.IDs) > int(spec.PageSize) {
		t.Fatalf("harness: %s: backward step %d returned %d items > page_size=%d", spec.Name, step, len(page.IDs), spec.PageSize)
	}
	if page.NextPageToken == "" && len(canonical) > len(page.IDs) {
		t.Fatalf("harness: %s: backward step %d must emit non-empty next_page_token", spec.Name, step)
	}
	verifyBackwardPageItems(t, spec.Name, step, page, canonical, canonicalIndex, seen, covered)
	verifyBackwardPageBoundary(t, spec, step, page, prevBoundaryFirst, canonical, canonicalIndex)
}

func verifyBackwardPageItems(
	t *testing.T,
	name string,
	step int,
	page SeamPage,
	canonical []string,
	canonicalIndex map[string]int,
	seen map[string]int,
	covered map[string]bool,
) {
	t.Helper()
	pageSeen := make(map[string]struct{}, len(page.IDs))
	for i, id := range page.IDs {
		if _, dup := pageSeen[id]; dup {
			t.Fatalf("harness: %s: duplicate ID %q within backward step %d", name, id, step)
		}
		pageSeen[id] = struct{}{}
		covered[id] = true
		if page.PrevPageToken != "" {
			if prevStep, dup := seen[id]; dup {
				t.Fatalf("harness: %s: duplicate ID %q on non-terminal backward step %d (already seen at step %d)", name, id, step, prevStep)
			}
			seen[id] = step
		}
		if canonicalIndex == nil {
			continue
		}
		idx, ok := canonicalIndex[id]
		if !ok {
			t.Fatalf("harness: %s: backward step %d returned unexpected ID %q not in live canonical %v", name, step, id, canonical)
		}
		if i > 0 && idx <= canonicalIndex[page.IDs[i-1]] {
			t.Fatalf("harness: %s: backward step %d not in canonical forward display order: %v (canonical=%v)", name, step, page.IDs, canonical)
		}
	}
}

func verifyBackwardPageBoundary(
	t *testing.T,
	spec PaginationSeamSpec,
	step int,
	page SeamPage,
	prevBoundaryFirst string,
	canonical []string,
	canonicalIndex map[string]int,
) {
	t.Helper()
	if canonicalIndex == nil {
		return
	}
	if page.PrevPageToken != "" {
		prevIdx, ok := canonicalIndex[prevBoundaryFirst]
		if !ok {
			return
		}
		lastIdx := canonicalIndex[page.IDs[len(page.IDs)-1]]
		if lastIdx >= prevIdx {
			t.Fatalf("harness: %s: backward step %d did not strictly precede %q (last=%q)", spec.Name, step, prevBoundaryFirst, page.IDs[len(page.IDs)-1])
		}
		return
	}
	wantLen := min(int(spec.PageSize), len(canonical))
	wantFirstPage := canonical[:wantLen]
	if !slices.Equal(page.IDs, wantFirstPage) {
		t.Fatalf("harness: %s: backward terminal Page 1 mismatch:\n got=%v\nwant=%v", spec.Name, page.IDs, wantFirstPage)
	}
}

func assertBackwardPrefixCovered(
	t *testing.T,
	name string,
	canonical []string,
	canonicalIndex map[string]int,
	lastPageFirstID string,
	covered map[string]bool,
) {
	t.Helper()
	if canonicalIndex == nil {
		return
	}
	endIdx, ok := canonicalIndex[lastPageFirstID]
	if !ok {
		return
	}
	for _, wantID := range canonical[:endIdx] {
		if !covered[wantID] {
			t.Fatalf("harness: %s: backward walk skipped canonical row %q (canonical=%v)", name, wantID, canonical)
		}
	}
}

func runShortLeadingFallbackCheck(ctx context.Context, t *testing.T, spec PaginationSeamSpec) {
	t.Helper()

	page1, err := spec.Fetch(ctx, spec.PageSize, "")
	if err != nil {
		t.Fatalf("harness: %s: fallback setup page 1 failed: %v", spec.Name, err)
	}
	if len(page1.IDs) < int(spec.PageSize) || page1.NextPageToken == "" {
		t.Fatalf("harness: %s: fallback setup needs a full page 1 (size=%d) with next_page_token, got len=%d next=%q",
			spec.Name, spec.PageSize, len(page1.IDs), page1.NextPageToken)
	}
	page2, err := spec.Fetch(ctx, spec.PageSize, page1.NextPageToken)
	if err != nil {
		t.Fatalf("harness: %s: fallback setup page 2 failed: %v", spec.Name, err)
	}
	if page2.PrevPageToken == "" {
		t.Fatalf("harness: %s: fallback setup page 2 missing prev_page_token", spec.Name)
	}

	spec.DeleteLeadingRowsForFallback(slices.Clone(page1.IDs))

	fallbackPage, err := spec.Fetch(ctx, spec.PageSize, page2.PrevPageToken)
	if err != nil {
		t.Fatalf("harness: %s: backward short-leading-page fallback call failed: %v", spec.Name, err)
	}
	if fallbackPage.PrevPageToken != "" {
		t.Fatalf("harness: %s: fallback Page 1 must emit empty prev_page_token, got %q", spec.Name, fallbackPage.PrevPageToken)
	}
	if spec.FetchLiveCanonical != nil {
		live := spec.FetchLiveCanonical(ctx)
		wantLen := min(int(spec.PageSize), len(live))
		want := live[:wantLen]
		if !slices.Equal(fallbackPage.IDs, want) {
			t.Fatalf("harness: %s: short-leading-page fallback mismatch:\n got=%v\nwant=%v (live=%v)",
				spec.Name, fallbackPage.IDs, want, live)
		}
	}
}

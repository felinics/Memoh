package pagination

import (
	"context"
	"errors"
	"slices"
)

// PageResult holds a finalized keyset page in canonical forward display order along with
// sealed forward and backward navigation tokens.
type PageResult[T any] struct {
	// Items contains at most pageSize rows in canonical forward display order.
	Items []T
	// NextPageToken is the sealed forward cursor for the next page, or empty at the end of the list.
	NextPageToken string
	// PrevPageToken is the sealed backward cursor for the previous page, or empty on Page 1.
	PrevPageToken string
	// NeedsFirstPageFallback is true when a backward query returned fewer than pageSize rows
	// with no earlier rows remaining, indicating a short leading page that should fall back to Page 1.
	NeedsFirstPageFallback bool
}

// FinalizePage trims a pageSize+1 query result, reverses rows in memory on backward traversal
// so display order matches forward traversal, detects short leading pages on backward walks,
// and seals NextPageToken and PrevPageToken strictly from the last and first returned items.
func FinalizePage[T any](
	sealer *Sealer,
	scope Scope,
	inCursor *Cursor,
	rows []T,
	pageSize int32,
	cursorOf func(T) Cursor,
) (PageResult[T], error) {
	if err := validateFinalizeArgs(sealer, scope, pageSize, cursorOf == nil); err != nil {
		return PageResult[T]{}, err
	}

	items, hasMore := TrimPage(rows, pageSize)
	isBackward := inCursor.IsBackward()
	if isBackward && len(items) > 0 {
		items = slices.Clone(items)
		slices.Reverse(items)
	}

	res := PageResult[T]{
		Items:                  items,
		NeedsFirstPageFallback: isBackward && !hasMore && len(items) < int(pageSize),
	}
	if len(items) == 0 {
		return res, nil
	}

	nextTok, prevTok, err := sealNavigationTokens(sealer, scope, inCursor, hasMore, isBackward, items, cursorOf)
	if err != nil {
		return PageResult[T]{}, err
	}
	res.NextPageToken = nextTok
	res.PrevPageToken = prevTok
	return res, nil
}

// FinalizePageWithFallback runs FinalizePage and, when NeedsFirstPageFallback is true and
// fetchFirstPage is non-nil, executes fetchFirstPage and finalizes the resulting Page 1
// forward query so backward walks never strand callers on a shrunken leading page.
func FinalizePageWithFallback[T any](
	ctx context.Context,
	sealer *Sealer,
	scope Scope,
	inCursor *Cursor,
	rows []T,
	pageSize int32,
	cursorOf func(T) Cursor,
	fetchFirstPage func(context.Context) ([]T, error),
) (PageResult[T], error) {
	res, err := FinalizePage(sealer, scope, inCursor, rows, pageSize, cursorOf)
	if err != nil || !res.NeedsFirstPageFallback || fetchFirstPage == nil {
		return res, err
	}
	firstRows, err := fetchFirstPage(ctx)
	if err != nil {
		return PageResult[T]{}, err
	}
	return FinalizePage(sealer, scope, nil, firstRows, pageSize, cursorOf)
}

func validateFinalizeArgs(sealer *Sealer, scope Scope, pageSize int32, nilCursorOf bool) error {
	if sealer == nil || sealer.keyring == nil {
		return sealerUnavailableError()
	}
	if !scope.Valid() {
		return errors.New("pagination: FinalizePage requires a valid Scope")
	}
	if pageSize <= 0 {
		return errors.New("pagination: FinalizePage requires positive pageSize")
	}
	if nilCursorOf {
		return errors.New("pagination: FinalizePage requires a non-nil cursorOf callback")
	}
	return nil
}

func sealNavigationTokens[T any](
	sealer *Sealer,
	scope Scope,
	inCursor *Cursor,
	hasMore, isBackward bool,
	items []T,
	cursorOf func(T) Cursor,
) (string, string, error) {
	needNext, needPrev := resolveNavigationFlags(inCursor, hasMore, isBackward)
	var (
		nextTok string
		prevTok string
		err     error
	)
	if needNext {
		nextCur := cursorOf(items[len(items)-1])
		nextCur.Dir = DirectionForward
		nextTok, err = sealer.Seal(nextCur, scope)
		if err != nil {
			return "", "", err
		}
	}
	if needPrev {
		prevCur := cursorOf(items[0])
		prevCur.Dir = DirectionBackward
		prevTok, err = sealer.Seal(prevCur, scope)
		if err != nil {
			return "", "", err
		}
	}
	return nextTok, prevTok, nil
}

func resolveNavigationFlags(inCursor *Cursor, hasMore, isBackward bool) (bool, bool) {
	if isBackward {
		return true, hasMore
	}
	return hasMore, inCursor != nil
}

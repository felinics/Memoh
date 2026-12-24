package pagination

import (
	"math"
	"time"
	"uuid"
)

// AxisQueries holds the four query callbacks for a bidirectional non-null sortable keyset axis.
type AxisQueries[T, V, K any] struct {
	// AscFirst fetches the initial page in ascending order.
	AscFirst func() ([]T, error)
	// DescFirst fetches the initial page in descending order.
	DescFirst func() ([]T, error)
	// AscSeek seeks strictly after (val, key) in ascending order.
	AscSeek func(val V, key K) ([]T, error)
	// DescSeek seeks strictly before (val, key) in descending order.
	DescSeek func(val V, key K) ([]T, error)
}

// FixedQueries holds the three query callbacks for a single-order keyset-paginated list
// keyed by a (primary, tiebreaker) pair.
type FixedQueries[T, V, K any] struct {
	// First fetches the initial page in the list's canonical order.
	First func() ([]T, error)
	// AscSeek seeks strictly after (val, key) in ascending order.
	AscSeek func(val V, key K) ([]T, error)
	// DescSeek seeks strictly before (val, key) in descending order.
	DescSeek func(val V, key K) ([]T, error)
}

// FixedFlagQueries holds the three zero-argument query callbacks for a single-order list
// whose caller has already extracted cursor fields into a filter struct.
type FixedFlagQueries[T any] struct {
	// First fetches the initial page in the list's canonical order.
	First func() ([]T, error)
	// AscSeek executes the ascending keyset seek query.
	AscSeek func() ([]T, error)
	// DescSeek executes the descending keyset seek query.
	DescSeek func() ([]T, error)
}

// NullableAxisQueries holds the partition callbacks and cursor extractors for a NULLS LAST
// nullable sortable keyset axis.
type NullableAxisQueries[T any, ID comparable, V, K any] struct {
	// KeyOf returns the stable deduplication key for a row during two-step cross-partition stitching.
	KeyOf func(T) ID
	// ExtractNonNull extracts the primary sort value and unique tiebreaker key from a non-null cursor.
	ExtractNonNull func(*Cursor) (V, K, error)
	// ExtractNull extracts the unique tiebreaker key from a null-partition cursor.
	ExtractNull func(*Cursor) (K, error)
	// NonNullAscFirst fetches the initial page of non-null rows in ascending order.
	NonNullAscFirst func(limit int32) ([]T, error)
	// NonNullDescFirst fetches the initial page of non-null rows in descending order.
	NonNullDescFirst func(limit int32) ([]T, error)
	// NonNullAscSeek seeks strictly after (val, key) inside the non-null partition in ascending order.
	NonNullAscSeek func(val V, key K, limit int32) ([]T, error)
	// NonNullDescSeek seeks strictly before (val, key) inside the non-null partition in descending order.
	NonNullDescSeek func(val V, key K, limit int32) ([]T, error)
	// NullAscFirst fetches the initial page of null-partition rows in ascending tiebreaker order.
	NullAscFirst func(limit int32) ([]T, error)
	// NullDescFirst fetches the initial page of null-partition rows in descending tiebreaker order.
	NullDescFirst func(limit int32) ([]T, error)
	// NullAscSeek seeks strictly after key inside the null partition in ascending tiebreaker order.
	NullAscSeek func(key K, limit int32) ([]T, error)
	// NullDescSeek seeks strictly before key inside the null partition in descending tiebreaker order.
	NullDescSeek func(key K, limit int32) ([]T, error)
}

// ResolveDir returns dir when valid, otherwise defaultDir when valid, falling back to SortDesc.
func ResolveDir(dir, defaultDir SortDir) SortDir {
	if dir.Valid() {
		return dir
	}
	if defaultDir.Valid() {
		return defaultDir
	}
	return SortDesc
}

// EffectiveDir returns the physical SQL traversal direction after resolving defaultDir
// and inverting when cur requests backward traversal.
func EffectiveDir(dir, defaultDir SortDir, cur *Cursor) SortDir {
	resolved := ResolveDir(dir, defaultDir)
	if cur.IsBackward() {
		return resolved.Opposite()
	}
	return resolved
}

// ExtractTimeUUID extracts a non-null UTC timestamp primary value and non-zero UUID tiebreaker from cur.
func ExtractTimeUUID(cur *Cursor) (time.Time, uuid.UUID, error) {
	if cur == nil || cur.IsNullValue() {
		return time.Time{}, uuid.Nil(), InvalidPageTokenError()
	}
	ts := cur.TimeParam()
	id := cur.UUIDParam()
	if ts == nil || id == nil {
		return time.Time{}, uuid.Nil(), InvalidPageTokenError()
	}
	return ts.UTC(), *id, nil
}

// ExtractIntUUID extracts a non-null int64 primary value and non-zero UUID tiebreaker from cur.
func ExtractIntUUID(cur *Cursor) (int64, uuid.UUID, error) {
	if cur == nil || cur.IsNullValue() {
		return 0, uuid.Nil(), InvalidPageTokenError()
	}
	v := cur.IntParam()
	id := cur.UUIDParam()
	if v == nil || id == nil {
		return 0, uuid.Nil(), InvalidPageTokenError()
	}
	return *v, *id, nil
}

// ExtractInt32UUID extracts a non-null int32-bounded integer primary value and non-zero UUID tiebreaker from cur.
func ExtractInt32UUID(cur *Cursor) (int32, uuid.UUID, error) {
	v, id, err := ExtractIntUUID(cur)
	if err != nil || v < math.MinInt32 || v > math.MaxInt32 {
		return 0, uuid.Nil(), InvalidPageTokenError()
	}
	return int32(v), id, nil
}

// ExtractTextUUID extracts a non-null text primary value and non-zero UUID tiebreaker from cur.
func ExtractTextUUID(cur *Cursor) (string, uuid.UUID, error) {
	if cur == nil || cur.IsNullValue() {
		return "", uuid.Nil(), InvalidPageTokenError()
	}
	s := cur.TextParam()
	id := cur.UUIDParam()
	if s == nil || id == nil {
		return "", uuid.Nil(), InvalidPageTokenError()
	}
	return *s, *id, nil
}

// ExtractTimeStringKey extracts a non-null UTC timestamp primary value and non-empty string tiebreaker from cur.
func ExtractTimeStringKey(cur *Cursor) (time.Time, string, error) {
	if cur == nil || cur.IsNullValue() {
		return time.Time{}, "", InvalidPageTokenError()
	}
	ts := cur.TimeParam()
	key := cur.StringKeyParam()
	if ts == nil || key == "" {
		return time.Time{}, "", InvalidPageTokenError()
	}
	return ts.UTC(), key, nil
}

// ExtractTimeBytesKey extracts a non-null UTC timestamp primary value and non-empty raw byte tiebreaker from cur.
func ExtractTimeBytesKey(cur *Cursor) (time.Time, []byte, error) {
	if cur == nil || cur.IsNullValue() {
		return time.Time{}, nil, InvalidPageTokenError()
	}
	ts := cur.TimeParam()
	key := cur.BytesKeyParam()
	if ts == nil || len(key) == 0 {
		return time.Time{}, nil, InvalidPageTokenError()
	}
	return ts.UTC(), key, nil
}

// ExtractTimeKeys extracts a non-null UTC timestamp primary value and a composite string tiebreaker of exact arity.
func ExtractTimeKeys(cur *Cursor, arity int) (time.Time, []string, error) {
	if cur == nil || cur.IsNullValue() || arity <= 0 {
		return time.Time{}, nil, InvalidPageTokenError()
	}
	ts := cur.TimeParam()
	keys := cur.KeysParam()
	if ts == nil || len(keys) != arity {
		return time.Time{}, nil, InvalidPageTokenError()
	}
	return ts.UTC(), keys, nil
}

// ExtractTimeByteKeys extracts a non-null UTC timestamp primary value and a composite binary tiebreaker of exact arity.
func ExtractTimeByteKeys(cur *Cursor, arity int) (time.Time, [][]byte, error) {
	if cur == nil || cur.IsNullValue() || arity <= 0 {
		return time.Time{}, nil, InvalidPageTokenError()
	}
	ts := cur.TimeParam()
	keys := cur.ByteKeysParam()
	if ts == nil || len(keys) != arity {
		return time.Time{}, nil, InvalidPageTokenError()
	}
	return ts.UTC(), keys, nil
}

// ExtractUUID extracts a non-zero UUID tiebreaker from a null-partition or PK-only cursor.
func ExtractUUID(cur *Cursor) (uuid.UUID, error) {
	if cur == nil || hasPrimaryValue(cur) {
		return uuid.Nil(), InvalidPageTokenError()
	}
	id := cur.UUIDParam()
	if id == nil {
		return uuid.Nil(), InvalidPageTokenError()
	}
	return *id, nil
}

// ExtractStringKey extracts a non-empty string tiebreaker from a PK-only cursor carrying no primary value.
func ExtractStringKey(cur *Cursor) (string, error) {
	if cur == nil || cur.RequireNoPrimaryValue() != nil {
		return "", InvalidPageTokenError()
	}
	key := cur.StringKeyParam()
	if key == "" {
		return "", InvalidPageTokenError()
	}
	return key, nil
}

// ExtractInt32Key extracts an int32-bounded integer tiebreaker from a PK-only cursor carrying no primary value.
func ExtractInt32Key(cur *Cursor) (int32, error) {
	if cur == nil || cur.RequireNoPrimaryValue() != nil {
		return 0, InvalidPageTokenError()
	}
	v := cur.IntKeyParam()
	if v == nil || *v < math.MinInt32 || *v > math.MaxInt32 {
		return 0, InvalidPageTokenError()
	}
	return int32(*v), nil
}

// ExtractByteKeys extracts a composite binary tiebreaker of exact arity from a null-partition or PK-only cursor.
func ExtractByteKeys(cur *Cursor, arity int) ([][]byte, error) {
	if cur == nil || hasPrimaryValue(cur) || arity <= 0 {
		return nil, InvalidPageTokenError()
	}
	keys := cur.ByteKeysParam()
	if len(keys) != arity {
		return nil, InvalidPageTokenError()
	}
	return keys, nil
}

// DispatchAxis routes a bidirectional non-null sortable keyset axis between AscFirst, DescFirst,
// AscSeek, and DescSeek using dir, defaultDir, and cur.
func DispatchAxis[T, V, K any](
	dir, defaultDir SortDir,
	cur *Cursor,
	extract func(*Cursor) (V, K, error),
	q AxisQueries[T, V, K],
) ([]T, error) {
	resolved := ResolveDir(dir, defaultDir)
	if cur == nil {
		if resolved == SortAsc {
			return q.AscFirst()
		}
		return q.DescFirst()
	}
	val, key, err := extract(cur)
	if err != nil {
		return nil, err
	}
	if EffectiveDir(resolved, resolved, cur) == SortAsc {
		return q.AscSeek(val, key)
	}
	return q.DescSeek(val, key)
}

// DispatchFixed routes a fixed-order keyset list between First, AscSeek, and DescSeek
// using the list's canonical defaultDir and optional cursor.
func DispatchFixed[T, V, K any](
	defaultDir SortDir,
	cur *Cursor,
	extract func(*Cursor) (V, K, error),
	q FixedQueries[T, V, K],
) ([]T, error) {
	if cur == nil {
		return q.First()
	}
	val, key, err := extract(cur)
	if err != nil {
		return nil, err
	}
	if EffectiveDir(defaultDir, SortDesc, cur) == SortAsc {
		return q.AscSeek(val, key)
	}
	return q.DescSeek(val, key)
}

// DispatchFixedByFlag routes a fixed-order list whose cursor fields were pre-extracted into a filter struct
// between First, AscSeek, and DescSeek using the list's canonical defaultDir and traversal flags.
func DispatchFixedByFlag[T any](
	defaultDir SortDir,
	hasCursor, backward bool,
	q FixedFlagQueries[T],
) ([]T, error) {
	if !hasCursor {
		return q.First()
	}
	resolved := ResolveDir(defaultDir, SortDesc)
	if backward {
		resolved = resolved.Opposite()
	}
	if resolved == SortAsc {
		return q.AscSeek()
	}
	return q.DescSeek()
}

// ExecTwoStep executes a primary partition query and, when it yields fewer than limit rows,
// fetches a full limit from the secondary partition and appends deduplicated rows up to limit.
// Requesting a full limit from secondary ensures concurrent cross-partition row moves under
// READ COMMITTED isolation cannot shrink the stitched result below limit and lose hasMore.
func ExecTwoStep[T any, ID comparable](
	limit int32,
	keyOf func(T) ID,
	primary, secondary func(limit int32) ([]T, error),
) ([]T, error) {
	if limit <= 0 {
		return primary(limit)
	}
	rows, err := primary(limit)
	if err != nil || len(rows) >= int(limit) {
		return rows, err
	}
	more, err := secondary(limit)
	if err != nil {
		return nil, err
	}
	if len(more) == 0 {
		return rows, nil
	}
	if len(rows) == 0 {
		if len(more) > int(limit) {
			return more[:limit:limit], nil
		}
		return more, nil
	}
	seen := make(map[ID]struct{}, len(rows))
	for _, r := range rows {
		seen[keyOf(r)] = struct{}{}
	}
	for _, r := range more {
		id := keyOf(r)
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			rows = append(rows, r)
			if len(rows) >= int(limit) {
				break
			}
		}
	}
	return rows, nil
}

// DispatchNullableAxis routes a NULLS LAST nullable sortable keyset axis across its non-null
// and null partitions, automatically stitching cross-partition boundaries with ExecTwoStep
// and primary-key deduplication when a primary partition returns fewer than limit rows.
func DispatchNullableAxis[T any, ID comparable, V, K any](
	dir, defaultDir SortDir,
	cur *Cursor,
	limit int32,
	q NullableAxisQueries[T, ID, V, K],
) ([]T, error) {
	asc := ResolveDir(dir, defaultDir) == SortAsc
	if cur == nil {
		if asc {
			return ExecTwoStep(limit, q.KeyOf, q.NonNullAscFirst, q.NullAscFirst)
		}
		return ExecTwoStep(limit, q.KeyOf, q.NonNullDescFirst, q.NullDescFirst)
	}
	if cur.IsNullValue() {
		return dispatchNullableNullSeek(asc, cur, limit, q)
	}
	return dispatchNullableNonNullSeek(asc, cur, limit, q)
}

func hasPrimaryValue(cur *Cursor) bool {
	return cur.Time != nil || cur.Int != nil || cur.Text != nil || cur.Bool != nil
}

func dispatchNullableNullSeek[T any, ID comparable, V, K any](
	asc bool,
	cur *Cursor,
	limit int32,
	q NullableAxisQueries[T, ID, V, K],
) ([]T, error) {
	key, err := q.ExtractNull(cur)
	if err != nil {
		return nil, err
	}
	if !cur.IsBackward() {
		if asc {
			return q.NullAscSeek(key, limit)
		}
		return q.NullDescSeek(key, limit)
	}
	if asc {
		return ExecTwoStep(
			limit,
			q.KeyOf,
			func(l int32) ([]T, error) { return q.NullDescSeek(key, l) },
			q.NonNullDescFirst,
		)
	}
	return ExecTwoStep(
		limit,
		q.KeyOf,
		func(l int32) ([]T, error) { return q.NullAscSeek(key, l) },
		q.NonNullAscFirst,
	)
}

func dispatchNullableNonNullSeek[T any, ID comparable, V, K any](
	asc bool,
	cur *Cursor,
	limit int32,
	q NullableAxisQueries[T, ID, V, K],
) ([]T, error) {
	val, key, err := q.ExtractNonNull(cur)
	if err != nil {
		return nil, err
	}
	if cur.IsBackward() {
		if asc {
			return q.NonNullDescSeek(val, key, limit)
		}
		return q.NonNullAscSeek(val, key, limit)
	}
	if asc {
		return ExecTwoStep(
			limit,
			q.KeyOf,
			func(l int32) ([]T, error) { return q.NonNullAscSeek(val, key, l) },
			q.NullAscFirst,
		)
	}
	return ExecTwoStep(
		limit,
		q.KeyOf,
		func(l int32) ([]T, error) { return q.NonNullDescSeek(val, key, l) },
		q.NullDescFirst,
	)
}

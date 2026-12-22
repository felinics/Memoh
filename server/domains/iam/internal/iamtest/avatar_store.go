package iamtest

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"maps"
	"slices"
	"sync"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/avatar"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/storage"
)

var _ ports.AvatarStore = (*FakeAvatarStore)(nil)

type memAvatarObjects struct {
	mu                sync.Mutex
	objects           map[string][]byte
	putErr            error
	headErr           error
	getErr            error
	deleteErr         error
	readErr           error
	zeroContentLength bool
	headCalls         int
	getCalls          int
	puts              []string
	deletes           []string
}

type failingReader struct {
	r   io.Reader
	err error
}

// FakeAvatarStore is a thread-safe in-memory ports.AvatarStore backed by the real avatar.Store
// sanitization and key-validation logic.
type FakeAvatarStore struct {
	inner     *avatar.Store
	objects   *memAvatarObjects
	mu        sync.Mutex
	fetchFunc func(ctx context.Context, rawURL string) ([]byte, error)
}

func (f *failingReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if err == io.EOF {
		return n, f.err
	}
	return n, err
}

func (m *memAvatarObjects) PutObject(_ context.Context, in storage.PutObjectInput) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return m.putErr
	}
	raw, err := io.ReadAll(in.Body)
	if err != nil {
		return err
	}
	if m.objects == nil {
		m.objects = make(map[string][]byte)
	}
	m.objects[in.Key] = bytes.Clone(raw)
	m.puts = append(m.puts, in.Key)
	return nil
}

func (m *memAvatarObjects) HeadObject(_ context.Context, key string) (storage.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.headCalls++
	if m.headErr != nil {
		return storage.ObjectInfo{}, m.headErr
	}
	raw, ok := m.objects[key]
	if !ok {
		return storage.ObjectInfo{}, apperr.New(apperr.KindNotFound, storage.CodeObjectNotFound, "object not found")
	}
	length := int64(len(raw))
	if m.zeroContentLength {
		length = 0
	}
	return storage.ObjectInfo{
		ContentLength: length,
		ContentType:   avatar.OutputContentType,
	}, nil
}

func (m *memAvatarObjects) GetObject(_ context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.getCalls++
	if m.getErr != nil {
		return nil, storage.ObjectInfo{}, m.getErr
	}
	raw, ok := m.objects[key]
	if !ok {
		return nil, storage.ObjectInfo{}, apperr.New(apperr.KindNotFound, storage.CodeObjectNotFound, "object not found")
	}
	cloned := bytes.Clone(raw)
	length := int64(len(cloned))
	if m.zeroContentLength {
		length = 0
	}
	var reader io.Reader = bytes.NewReader(cloned)
	if m.readErr != nil {
		reader = &failingReader{r: reader, err: m.readErr}
	}
	return io.NopCloser(reader), storage.ObjectInfo{
		ContentLength: length,
		ContentType:   avatar.OutputContentType,
	}, nil
}

func (m *memAvatarObjects) DeleteObject(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletes = append(m.deletes, key)
	if m.deleteErr != nil {
		return m.deleteErr
	}
	if _, ok := m.objects[key]; !ok {
		return apperr.New(apperr.KindNotFound, storage.CodeObjectNotFound, "object not found")
	}
	delete(m.objects, key)
	return nil
}

// NewFakeAvatarStore constructs an in-memory FakeAvatarStore.
func NewFakeAvatarStore() *FakeAvatarStore {
	objs := &memAvatarObjects{objects: make(map[string][]byte)}
	return &FakeAvatarStore{
		inner:   avatar.NewStore(objs, nil),
		objects: objs,
	}
}

// Process delegates to the real avatar sanitizer.
func (f *FakeAvatarStore) Process(ctx context.Context, raw []byte, declaredContentType string) ([]byte, error) {
	return f.inner.Process(ctx, raw, declaredContentType)
}

// NewUserKey generates a canonical user avatar object key.
func (f *FakeAvatarStore) NewUserKey(userID public.UserID) (string, error) {
	return f.inner.NewUserKey(userID)
}

// NewTenantKey generates a canonical tenant avatar object key.
func (f *FakeAvatarStore) NewTenantKey(tenantID public.TenantID) (string, error) {
	return f.inner.NewTenantKey(tenantID)
}

// ValidatePath validates raw HTTP route segments using the real validator.
func (f *FakeAvatarStore) ValidatePath(kind, id, file string) (string, error) {
	return f.inner.ValidatePath(kind, id, file)
}

// Put writes sanitized PNG bytes to the in-memory object map.
func (f *FakeAvatarStore) Put(ctx context.Context, key string, pngBytes []byte) error {
	return f.inner.Put(ctx, key, pngBytes)
}

// Head fetches avatar metadata from the in-memory object map without reading object bytes.
func (f *FakeAvatarStore) Head(ctx context.Context, key string) (int64, error) {
	return f.inner.Head(ctx, key)
}

// Open reads an avatar object stream from the in-memory object map.
func (f *FakeAvatarStore) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	return f.inner.Open(ctx, key)
}

// Delete removes an object from the in-memory object map, treating missing objects as a no-op.
func (f *FakeAvatarStore) Delete(ctx context.Context, key string) error {
	return f.inner.Delete(ctx, key)
}

// DeleteBestEffort removes an object from the in-memory object map.
func (f *FakeAvatarStore) DeleteBestEffort(ctx context.Context, key string) {
	f.inner.DeleteBestEffort(ctx, key)
}

// FetchAndProcess calls the configured test hook when set, otherwise delegates to avatar.Store.
func (f *FakeAvatarStore) FetchAndProcess(ctx context.Context, rawURL string) ([]byte, error) {
	f.mu.Lock()
	fn := f.fetchFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, rawURL)
	}
	return f.inner.FetchAndProcess(ctx, rawURL)
}

// SetFetchFunc overrides FetchAndProcess for deterministic service tests.
func (f *FakeAvatarStore) SetFetchFunc(fn func(ctx context.Context, rawURL string) ([]byte, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchFunc = fn
}

// SetPutErr configures PutObject to fail with err until cleared.
func (f *FakeAvatarStore) SetPutErr(err error) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.putErr = err
}

// SetHeadErr configures HeadObject to fail with err until cleared.
func (f *FakeAvatarStore) SetHeadErr(err error) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.headErr = err
}

// SetGetErr configures GetObject to fail with err until cleared.
func (f *FakeAvatarStore) SetGetErr(err error) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.getErr = err
}

// SetDeleteErr configures DeleteObject to fail with err until cleared.
func (f *FakeAvatarStore) SetDeleteErr(err error) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.deleteErr = err
}

// SetReadErr configures the stream returned by GetObject to fail with err after delivering buffered bytes.
func (f *FakeAvatarStore) SetReadErr(err error) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.readErr = err
}

// SetZeroContentLength makes HeadObject and GetObject report ContentLength == 0 (simulating chunked responses).
func (f *FakeAvatarStore) SetZeroContentLength(enabled bool) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.zeroContentLength = enabled
}

// HeadCalls returns the number of HeadObject invocations.
func (f *FakeAvatarStore) HeadCalls() int {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	return f.objects.headCalls
}

// GetCalls returns the number of GetObject invocations.
func (f *FakeAvatarStore) GetCalls() int {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	return f.objects.getCalls
}

// SeedObject inserts raw bytes directly under key for serving/deletion tests.
func (f *FakeAvatarStore) SeedObject(key string, raw []byte) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	f.objects.objects[key] = bytes.Clone(raw)
}

// Has reports whether key is currently stored in memory.
func (f *FakeAvatarStore) Has(key string) bool {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	_, ok := f.objects.objects[key]
	return ok
}

// GetBytes returns a copy of stored bytes for key.
func (f *FakeAvatarStore) GetBytes(key string) ([]byte, bool) {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	raw, ok := f.objects.objects[key]
	if !ok {
		return nil, false
	}
	return bytes.Clone(raw), true
}

// Keys returns all currently stored keys in sorted order.
func (f *FakeAvatarStore) Keys() []string {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	out := slices.Collect(maps.Keys(f.objects.objects))
	slices.Sort(out)
	return out
}

// Puts returns the chronological history of PutObject keys.
func (f *FakeAvatarStore) Puts() []string {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	return slices.Clone(f.objects.puts)
}

// Deletes returns the chronological history of DeleteObject keys.
func (f *FakeAvatarStore) Deletes() []string {
	f.objects.mu.Lock()
	defer f.objects.mu.Unlock()
	return slices.Clone(f.objects.deletes)
}

// SamplePNG builds a valid solid-color PNG image of size width x height.
func SamplePNG(width, height int, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

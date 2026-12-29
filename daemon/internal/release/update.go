package release

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/felinics/memoh/v2/cli/releasesource"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
)

var errBusy = errors.New("client installation in progress")

// Do not inherit proxy settings, cookies or the application's HTTP transport.
var client = &http.Client{
	Transport: &http.Transport{
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
		TLSClientConfig:        kcrypto.OutboundTLSConfig(kcrypto.TLSOptions{}),
	},
	Timeout:       5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Ensure only contacts the publisher for a first install or an unmet minimum.
func Ensure(ctx context.Context, cache string, minimum uint64) (Installed, error) {
	return selection(Open(ctx, cache, minimum))
}

// Open keeps the verified local image when it meets the minimum. After an
// install, verify and pin the actual executable, not just the staged download.
func Open(ctx context.Context, cache string, minimum uint64) (*os.File, uint64, error) {
	core, number, err := OpenLocal(ctx, cache)
	if err == nil && number >= minimum {
		return core, number, nil
	}
	if err == nil {
		_ = core.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	installed, err := install(ctx, cache, "", minimum, false)
	if err != nil {
		return nil, 0, err
	}
	core, number, err = OpenLocal(ctx, cache)
	if err == nil && number < max(installed.Number, minimum) {
		_ = core.Close()
		return nil, 0, errors.New("client release changed during installation")
	}
	return core, number, err
}

// Update explicitly checks the publisher, without replacing an existing release.
func Update(ctx context.Context, cache string) (Installed, error) {
	return install(ctx, cache, "", 0, true)
}

// UpdateFrom explicitly checks a caller-supplied manifest URL while still
// requiring a valid Ed25519 signature from the pinned release key.
func UpdateFrom(ctx context.Context, cache, manifestURL string) (Installed, error) {
	return install(ctx, cache, manifestURL, 0, true)
}

// Refresh only checks for a newer release when a trusted local image exists.
// On failure, reselect locally (never reuse a stale descriptor or bypass the
// installed floor). First installs and mandatory upgrades use Open instead.
func Refresh(ctx context.Context, cache string) (*os.File, error) {
	local, err := Local(ctx, cache)
	if errors.Is(err, os.ErrNotExist) {
		core, _, openErr := Open(ctx, cache, 0)
		return core, openErr
	}
	if err != nil {
		return nil, err
	}
	budget, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	installed, err := Update(budget, cache)
	if err != nil {
		installed = local
	}
	core, number, err := OpenLocal(ctx, cache)
	if err == nil && number < max(local.Number, installed.Number) {
		_ = core.Close()
		return nil, errUnsafe
	}
	return core, err
}

func install(ctx context.Context, cache, overrideURL string, minimum uint64, explicit bool) (Installed, error) {
	source, err := publisherFrom(overrideURL)
	if err != nil {
		return Installed{}, err
	}
	s, err := openStore(cache, true)
	if err != nil {
		return Installed{}, err
	}
	defer s.close()
	// Serialize downloads on versions, not on the root used for selection.
	lock, err := acquire(ctx, s.dir, false)
	if err != nil {
		return Installed{}, err
	}
	defer func() { _ = lock.Close() }()
	return s.selectRelease(ctx, source, minimum, explicit)
}

func (s *store) selectRelease(ctx context.Context, source *url.URL, minimum uint64, explicit bool) (Installed, error) {
	highest, err := s.highest()
	if err != nil {
		return Installed{}, err
	}
	var current manifest
	if highest != 0 {
		current, err = s.check(strconv.FormatUint(highest, 10), highest)
		if err != nil && !explicit {
			return Installed{}, err
		}
		if !explicit && highest >= minimum {
			return s.installed(current), nil
		}
	}
	data, next, err := fetchManifest(ctx, source)
	if err != nil {
		return Installed{}, err
	}
	if next.Release < max(minimum, highest) {
		return Installed{}, errors.New("published client release is too old")
	}
	if next.Release == highest {
		// A broken release can only be superseded, never replaced in place.
		if next != current {
			return Installed{}, errors.New("published client release changed")
		}
		if err = s.confirm(ctx, current); err != nil {
			return Installed{}, err
		}
		return s.installed(current), nil
	}
	return s.publish(ctx, source, data, next)
}

func acquire(ctx context.Context, dir *os.Root, shared bool) (*os.File, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, err := tryLock(dir, shared)
		if !errors.Is(err, errBusy) {
			return f, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func publisher() (*url.URL, error) {
	return publisherFrom("")
}

func publisherFrom(overrideURL string) (*url.URL, error) {
	if _, err := trustKey(); err != nil {
		return nil, err
	}
	raw := ManifestURL
	if overrideURL != "" {
		raw = overrideURL
	}
	u, ok := releasesource.Parse(raw)
	if !ok {
		return nil, errors.New("client release source is not configured correctly")
	}
	return u, nil
}

func fetch(ctx context.Context, u *url.URL) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("invalid client release request")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("client release download failed")
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("release download: HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func fetchManifest(ctx context.Context, source *url.URL) ([]byte, manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	key, err := trustKey()
	if err != nil {
		return nil, manifest{}, err
	}
	body, err := fetch(ctx, source)
	if err != nil {
		return nil, manifest{}, err
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(io.LimitReader(body, maxManifest+1))
	if err != nil {
		return nil, manifest{}, errors.New("failed to read client release manifest")
	}
	m, err := verifyManifest(data, key)
	return data, m, err
}

func (s *store) publish(ctx context.Context, source *url.URL, data []byte, m manifest) (Installed, error) {
	name := strconv.FormatUint(m.Release, 10)
	stage := ".install-" + rand.Text()
	if err := s.dir.Mkdir(stage, 0o700); err != nil {
		return Installed{}, err
	}
	dir, err := openDir(s.dir, stage)
	if err != nil {
		return Installed{}, err
	}
	info, err := dir.Stat(".")
	if err != nil {
		_ = dir.Close()
		return Installed{}, err
	}
	defer func() {
		if matches(s.dir, stage, info) {
			_ = s.dir.RemoveAll(stage)
		}
	}()
	u := source.JoinPath("..", versions, name, binaryName())
	err = m.download(ctx, dir, u, data)
	if err == nil {
		syncRoot(dir)
	}
	_ = dir.Close()
	if err != nil {
		return Installed{}, err
	}
	checked, err := s.check(stage, m.Release)
	if err != nil || checked != m || !matches(s.dir, stage, info) {
		return Installed{}, errUnsafe
	}
	if err := ctx.Err(); err != nil {
		return Installed{}, err
	}
	if err := s.commit(ctx, stage, info, m.Release); err != nil {
		return Installed{}, err
	}
	return s.installed(m), nil
}

func (m manifest) download(ctx context.Context, dir *os.Root, u *url.URL, signed []byte) error {
	body, err := fetch(ctx, u)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	f, err := dir.OpenFile(binaryName(), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = m.verify(body, f); err == nil {
		err = f.Chmod(0o700)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	file, err := dir.OpenFile(manifestFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = file.Write(signed); err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

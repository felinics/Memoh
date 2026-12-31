//go:build linux || darwin

package owneripc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

const (
	unixSocketFileName       = "owner.sock"
	fallbackSocketFileName   = "o.sock"
	fallbackDirPrefix        = "mo-"
	fallbackRandomBytes      = 4
	maxFallbackCreateRetries = 8
	maxUnixSocketPathBytes   = 96
	staleProbeTimeout        = 200 * time.Millisecond
)

type unixPeerListener struct {
	inner       net.Listener
	expectedUID int
	validator   func(Peer) error
}

func (l *unixPeerListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.inner.Accept()
		if err != nil {
			return nil, err
		}
		peer, credErr := peerCredentials(conn)
		if credErr != nil || peer.UID != l.expectedUID || peer.PID <= 0 {
			_ = conn.Close()
			continue
		}
		if l.validator != nil && l.validator(peer) != nil {
			_ = conn.Close()
			continue
		}
		return &peerConn{Conn: conn, peer: peer}, nil
	}
}

func (l *unixPeerListener) Close() error {
	return l.inner.Close()
}

func (l *unixPeerListener) Addr() net.Addr {
	return l.inner.Addr()
}

func listenPlatform(cfg ServerConfig) (*platformListener, error) {
	runtimeDir, err := ensureRuntimeDir(cfg.ServiceDir)
	if err != nil {
		return nil, err
	}
	sockPath, fallbackDir, err := selectUnixSocketPath(runtimeDir)
	if err != nil {
		return nil, err
	}
	if err = prepareUnixSocketPath(sockPath); err != nil {
		cleanupFallbackDir(fallbackDir)
		return nil, err
	}
	ln, err := bindUnixSocket(sockPath)
	if err != nil {
		cleanupFallbackDir(fallbackDir)
		return nil, err
	}
	wrapped := &unixPeerListener{
		inner:       ln,
		expectedUID: os.Geteuid(),
		validator:   cfg.PeerValidator,
	}
	return &platformListener{
		listener:  wrapped,
		transport: TransportUnix,
		address:   sockPath,
		cleanup: func() error {
			rmSock := removeIfExists(sockPath)
			rmDir := removeIfExists(fallbackDir)
			return errors.Join(rmSock, rmDir)
		},
	}, nil
}

func dialEndpoint(ctx context.Context, rec EndpointRecord, timeout time.Duration) (net.Conn, error) {
	if err := verifyUnixSocketTarget(rec); err != nil {
		return nil, err
	}
	var dialer net.Dialer
	dialer.Timeout = timeout
	conn, err := dialer.DialContext(ctx, "unix", rec.Address)
	if err != nil {
		return nil, ErrDaemonUnavailable
	}
	peer, err := peerCredentials(conn)
	if err != nil || peer.UID != os.Geteuid() || peer.PID <= 0 || peer.PID != rec.PID {
		_ = conn.Close()
		return nil, ErrPeerRejected
	}
	return conn, nil
}

func verifyUnixSocketTarget(rec EndpointRecord) error {
	if rec.Transport != TransportUnix || !filepath.IsAbs(rec.Address) || filepath.Clean(rec.Address) != rec.Address {
		return ErrPeerRejected
	}
	if err := verifyPrivateDir(filepath.Dir(rec.Address)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrDaemonUnavailable
		}
		return err
	}
	info, err := os.Lstat(rec.Address)
	if errors.Is(err, os.ErrNotExist) {
		return ErrDaemonUnavailable
	}
	if err != nil {
		return ErrPeerRejected
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0o077 != 0 || !statelock.PrivateToUser(rec.Address, info) {
		return ErrPeerRejected
	}
	return nil
}

func selectUnixSocketPath(runtimeDir string) (string, string, error) {
	preferred := filepath.Join(runtimeDir, unixSocketFileName)
	if len(preferred) <= maxUnixSocketPathBytes {
		return preferred, "", nil
	}
	fallbackDir, err := createShortPrivateFallbackDir()
	if err != nil {
		return "", "", err
	}
	return filepath.Join(fallbackDir, fallbackSocketFileName), fallbackDir, nil
}

func createShortPrivateFallbackDir() (string, error) {
	base, err := selectFallbackBaseDir()
	if err != nil {
		return "", err
	}
	for range maxFallbackCreateRetries {
		suffix, randErr := randomHex(fallbackRandomBytes)
		if randErr != nil {
			return "", randErr
		}
		candidate := filepath.Join(base, fallbackDirPrefix+suffix)
		mkErr := os.Mkdir(candidate, 0o700)
		if errors.Is(mkErr, os.ErrExist) {
			continue
		}
		if mkErr != nil {
			return "", fmt.Errorf("create short socket directory: %w", mkErr)
		}
		if chmodErr := os.Chmod(candidate, 0o700); chmodErr != nil { //nolint:gosec // G302: private directory requires owner execute bit 0700.
			_ = os.Remove(candidate)
			return "", fmt.Errorf("chmod short socket directory: %w", chmodErr)
		}
		if verifyErr := verifyPrivateDir(candidate); verifyErr != nil {
			_ = os.Remove(candidate)
			return "", verifyErr
		}
		return candidate, nil
	}
	return "", errors.New("owneripc: failed to allocate unique short socket directory")
}

func selectFallbackBaseDir() (string, error) {
	sampleLen := len(fallbackDirPrefix) + fallbackRandomBytes*2 + 1 + len(fallbackSocketFileName)
	candidates := []string{
		os.Getenv("XDG_RUNTIME_DIR"),
		os.TempDir(),
		"/tmp",
	}
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil || !filepath.IsAbs(resolved) {
			continue
		}
		resolved = filepath.Clean(resolved)
		if len(resolved)+1+sampleLen > maxUnixSocketPathBytes {
			continue
		}
		if trustedpath.TrustedDirectory(resolved) {
			return resolved, nil
		}
	}
	return "", errors.New("owneripc: no trusted short directory available for unix socket")
}

func prepareUnixSocketPath(sockPath string) error {
	if err := verifyPrivateDir(filepath.Dir(sockPath)); err != nil {
		return err
	}
	info, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ErrPeerRejected
	}
	if info.Mode()&os.ModeSocket == 0 || !statelock.PrivateToUser(sockPath, info) {
		return ErrPeerRejected
	}
	var probeDialer net.Dialer
	probeDialer.Timeout = staleProbeTimeout
	conn, dialErr := probeDialer.DialContext(context.Background(), "unix", sockPath)
	if dialErr == nil {
		_ = conn.Close()
		return ErrConflict
	}
	if rmErr := os.Remove(sockPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket: %w", rmErr)
	}
	return nil
}

func bindUnixSocket(sockPath string) (net.Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix socket: %w", err)
	}
	if chmodErr := os.Chmod(sockPath, 0o600); chmodErr != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod unix socket: %w", chmodErr)
	}
	info, statErr := os.Lstat(sockPath)
	if statErr != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 || !statelock.PrivateToUser(sockPath, info) {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, ErrPeerRejected
	}
	return ln, nil
}

func ensurePrivateDir(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ErrPeerRejected
	}
	if _, err := os.Lstat(dir); err == nil {
		return verifyPrivateDir(dir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrPeerRejected
	}
	missing, ancestor, err := findMissingDirSegments(dir)
	if err != nil {
		return err
	}
	if !trustedpath.TrustedDirectory(ancestor) {
		return ErrPeerRejected
	}
	cur := ancestor
	for _, segment := range slices.Backward(missing) {
		cur = filepath.Join(cur, segment)
		if mkErr := os.Mkdir(cur, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("create private directory: %w", mkErr)
		}
		if chmodErr := os.Chmod(cur, 0o700); chmodErr != nil { //nolint:gosec // G302: private directory requires owner execute bit 0700.
			return fmt.Errorf("chmod private directory: %w", chmodErr)
		}
	}
	return verifyPrivateDir(dir)
}

func findMissingDirSegments(dir string) ([]string, string, error) {
	var missing []string
	cur := dir
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			return missing, cur, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", ErrPeerRejected
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, "", ErrPeerRejected
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func verifyPrivateDir(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return ErrPeerRejected
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return os.ErrNotExist
	}
	if err != nil {
		return ErrPeerRejected
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || !trustedpath.TrustedOwnedDirectory(dir) || !statelock.PrivateToUser(dir, info) {
		return ErrPeerRejected
	}
	return nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func cleanupFallbackDir(dir string) {
	if dir != "" {
		_ = os.Remove(dir)
	}
}

func removeIfExists(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

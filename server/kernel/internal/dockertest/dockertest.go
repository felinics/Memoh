// Package dockertest provides shared Docker daemon probing and container port discovery helpers
// for kernel integration test packages.
package dockertest

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const dockerInfoTimeout = 5 * time.Second

// Available reports whether the local Docker daemon is reachable for launching test containers.
func Available() bool {
	ctx, cancel := context.WithTimeout(context.Background(), dockerInfoTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "docker", "info").Run() == nil
}

// IsHexContainerID reports whether id is a non-empty lowercase hexadecimal Docker container identifier.
func IsHexContainerID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// DiscoverPublishedPort resolves the loopback 127.0.0.1 host:port mapped to containerPort on containerID.
func DiscoverPublishedPort(ctx context.Context, containerID, containerPort string) (string, error) {
	if !IsHexContainerID(containerID) {
		return "", fmt.Errorf("dockertest: invalid container ID %q", containerID)
	}
	out, err := exec.CommandContext(ctx, "docker", "port", containerID, containerPort).CombinedOutput() //nolint:gosec // G204: containerID validated by IsHexContainerID.
	if err != nil {
		return "", fmt.Errorf("dockertest: docker port %s %s failed: %w (%s)", containerID, containerPort, err, strings.TrimSpace(string(out)))
	}
	return parseLoopbackHostPort(string(out))
}

func parseLoopbackHostPort(output string) (string, error) {
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "127.0.0.1:") {
			return trimmed, nil
		}
	}
	return "", fmt.Errorf("dockertest: could not parse 127.0.0.1 host:port from docker port output %q", output)
}

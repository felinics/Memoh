package seedlib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"uuid"

	"github.com/jackc/pgx/v5"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

const (
	// EnvPrefix is the environment variable prefix used by seed CLIs.
	EnvPrefix = "MEMOH_"
	// ProfileMinimal seeds the minimal runnable identity and credential set.
	ProfileMinimal = Profile("minimal")
	// ProfileRich seeds expanded multi-user, multi-tenant, and rich domain fixtures.
	ProfileRich = Profile("rich")
	// ProfileScale seeds large-volume multi-user and multi-tenant fixtures for pagination and load checks.
	ProfileScale = Profile("scale")

	// DefaultWebPortalURL is the default local customer Web Portal URL.
	DefaultWebPortalURL = "http://localhost:3000"
	// DefaultMailpitURL is the default local Mailpit web UI URL.
	DefaultMailpitURL = "http://127.0.0.1:18025"
	// DefaultS3ConsoleURL is the default local object storage console URL.
	DefaultS3ConsoleURL = "http://127.0.0.1:19001"
	// DefaultMockOIDCURL is the default local mock OIDC issuer URL.
	DefaultMockOIDCURL = "http://127.0.0.1:18095/default"
	// DefaultGrafanaURL is the default local observability dashboard URL.
	DefaultGrafanaURL = "http://127.0.0.1:13000"
)

var (
	// ErrNonDevRefused is returned when seed is invoked against a non-development environment.
	ErrNonDevRefused = errors.New("seed refused: seed may only run in dev, development, local, or test environments")
	// ErrInvalidProfile is returned when an unrecognized seed profile name is provided.
	ErrInvalidProfile = errors.New("seed: unsupported profile (want minimal, rich, or scale)")
)

// Profile selects the fixture volume seeded by a seed CLI.
type Profile string

// Conns holds the role-separated PostgreSQL connections required to seed RLS-scoped and admin tables.
type Conns struct {
	// App is the tenant-scoped application connection.
	App *pgx.Conn
	// AdminRW is the privileged admin read-write connection.
	AdminRW *pgx.Conn
	// Worker is the background worker role connection.
	Worker *pgx.Conn
}

// Close closes all distinct non-nil database connections in c.
func (c Conns) Close(ctx context.Context) {
	closeCtx := context.WithoutCancel(ctx)
	if c.Worker != nil && c.Worker != c.App && c.Worker != c.AdminRW {
		_ = c.Worker.Close(closeCtx)
	}
	if c.AdminRW != nil && c.AdminRW != c.App {
		_ = c.AdminRW.Close(closeCtx)
	}
	if c.App != nil {
		_ = c.App.Close(closeCtx)
	}
}

// ParseProfile validates and normalizes a seed profile flag value.
func ParseProfile(raw string) (Profile, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(ProfileMinimal):
		return ProfileMinimal, nil
	case string(ProfileRich):
		return ProfileRich, nil
	case string(ProfileScale):
		return ProfileScale, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidProfile, raw)
	}
}

// OpenConns opens app, admin_rw, and worker PostgreSQL connections with rollback cleanup on error.
func OpenConns(ctx context.Context, appDSN, adminDSN, workerDSN, fallbackDSN string) (Conns, error) {
	resolvedApp := FirstNonEmpty(appDSN, fallbackDSN)
	resolvedAdmin := FirstNonEmpty(adminDSN, fallbackDSN)
	resolvedWorker := FirstNonEmpty(workerDSN, fallbackDSN)
	return openRoleConns(ctx, resolvedApp, resolvedAdmin, resolvedWorker)
}

// OpenOptionalConns opens the required app PostgreSQL connection (falling back to fallbackDSN)
// and only opens admin_rw and worker connections when their DSNs are explicitly configured.
func OpenOptionalConns(ctx context.Context, appDSN, adminDSN, workerDSN, fallbackDSN string) (Conns, error) {
	resolvedApp := FirstNonEmpty(appDSN, fallbackDSN)
	return openRoleConns(ctx, resolvedApp, strings.TrimSpace(adminDSN), strings.TrimSpace(workerDSN))
}

func openRoleConns(ctx context.Context, appDSN, adminDSN, workerDSN string) (Conns, error) {
	appConn, err := pgx.Connect(ctx, appDSN)
	if err != nil {
		return Conns{}, fmt.Errorf("connect app db: %w", err)
	}
	var adminConn *pgx.Conn
	if adminDSN != "" {
		adminConn, err = pgx.Connect(ctx, adminDSN)
		if err != nil {
			_ = appConn.Close(context.WithoutCancel(ctx))
			return Conns{}, fmt.Errorf("connect admin_rw db: %w", err)
		}
	}
	var workerConn *pgx.Conn
	if workerDSN != "" {
		workerConn, err = pgx.Connect(ctx, workerDSN)
		if err != nil {
			if adminConn != nil {
				_ = adminConn.Close(context.WithoutCancel(ctx))
			}
			_ = appConn.Close(context.WithoutCancel(ctx))
			return Conns{}, fmt.Errorf("connect worker db: %w", err)
		}
	}
	return Conns{App: appConn, AdminRW: adminConn, Worker: workerConn}, nil
}

// BuildLogger builds a structured slog.Logger tagged with env and optional cell_id.
func BuildLogger(stderr io.Writer, telCfg telemetry.Config, env, cellID string) *slog.Logger {
	logOut := stderr
	if logOut == nil {
		logOut = os.Stderr
	}
	base := telemetry.NewLoggerFromConfig(logOut, telCfg)
	attrs := []any{slog.String("env", env)}
	if trimmed := strings.TrimSpace(cellID); trimmed != "" {
		attrs = append(attrs, slog.String("cell_id", trimmed))
	}
	return base.With(attrs...)
}

// FirstNonEmpty returns the first candidate with non-whitespace characters, or "".
func FirstNonEmpty(candidates ...string) string {
	for _, raw := range candidates {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// FormatListenURL normalizes a listen address into an HTTP URL, returning fallback when empty.
func FormatListenURL(addr, fallback string) string {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return fallback
	}
	if strings.HasPrefix(trimmed, ":") {
		return "http://127.0.0.1" + trimmed
	}
	if strings.Contains(trimmed, "://") {
		return trimmed
	}
	return "http://" + trimmed
}

// ResolveDevPortURL formats http://127.0.0.1:<port><suffix> when envVar contains a port override,
// returning fallback otherwise.
func ResolveDevPortURL(envVar, suffix, fallback string) string {
	if port := strings.TrimSpace(os.Getenv(envVar)); port != "" {
		return "http://127.0.0.1:" + port + suffix
	}
	return fallback
}

// ResolveWebPortalURL resolves the customer Web Portal origin from DEV_WEB_PORT, frontendBaseURL, or DefaultWebPortalURL.
func ResolveWebPortalURL(frontendBaseURL string) string {
	if port := strings.TrimSpace(os.Getenv("DEV_WEB_PORT")); port != "" {
		return "http://localhost:" + port
	}
	if raw := strings.TrimSpace(frontendBaseURL); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return DefaultWebPortalURL
}

// FormatSeedIDs converts founder user and dev tenant UUIDs into canonical TypeID strings.
func FormatSeedIDs(userID, tenantID uuid.UUID) (string, string) {
	return iampub.UserIDFromUUID(userID).String(), iampub.TenantIDFromUUID(tenantID).String()
}

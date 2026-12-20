// Package simlib provides shared Mailpit, authentication onboarding, email gallery auditing,
// bounded load generation, and safety validation helpers for development simulation CLIs.
package simlib

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	// DefaultOrigin is the default browser Origin header sent by local dev simulation requests.
	DefaultOrigin = "http://127.0.0.1:3000"
	// DefaultLocale is the default BCP-47 locale sent by dev simulation requests.
	DefaultLocale = "en-US"
	// OTPPollTimeout is the default maximum wait duration when polling Mailpit for OTP emails.
	OTPPollTimeout = 15 * time.Second
	// DefaultHTTPTimeout is the default HTTP client timeout for simulation RPC requests.
	DefaultHTTPTimeout = 15 * time.Second
	// UserDisplayName is the display name used when creating synthetic onboarding users.
	UserDisplayName = "DevSim Onboarding User"
)

// ErrRemoteTargetRefused is returned when a non-loopback endpoint is supplied without explicit opt-in.
var ErrRemoteTargetRefused = errors.New("devsim refused: non-loopback target requires explicit -allow-remote=true")

// StepTrace records timing, trace correlation, and notes for a single simulation step.
type StepTrace struct {
	// Name identifies the simulation step.
	Name string `json:"name"`
	// DurationMS is the elapsed duration of the step in milliseconds.
	DurationMS int64 `json:"duration_ms"`
	// TraceID is the optional response trace identifier returned by the server.
	TraceID string `json:"trace_id,omitzero"`
	// Note carries optional human-readable context about the step outcome.
	Note string `json:"note,omitzero"`
}

// ValidateTargetSafety verifies that all configured HTTP URLs and SMTP address resolve to loopback hosts unless allowRemote is true.
func ValidateTargetSafety(allowRemote bool, urls map[string]string, smtpAddr string) error {
	if allowRemote {
		return nil
	}
	for label, rawURL := range urls {
		trimmed := strings.TrimSpace(rawURL)
		if trimmed == "" {
			continue
		}
		u, err := url.Parse(trimmed)
		if err != nil || u.Hostname() == "" {
			return fmt.Errorf("devsim: invalid %s %q", label, rawURL)
		}
		if !httpclient.IsLoopbackHost(u.Hostname()) {
			return fmt.Errorf("%w: %s=%q", ErrRemoteTargetRefused, label, rawURL)
		}
	}
	if trimmedSMTP := strings.TrimSpace(smtpAddr); trimmedSMTP != "" {
		host, _, err := net.SplitHostPort(trimmedSMTP)
		if err != nil || host == "" {
			return fmt.Errorf("devsim: invalid smtp-addr %q", smtpAddr)
		}
		if !httpclient.IsLoopbackHost(host) {
			return fmt.Errorf("%w: smtp-addr=%q", ErrRemoteTargetRefused, smtpAddr)
		}
	}
	return nil
}

// WriteJSON marshals report as indented JSON followed by a newline.
func WriteJSON(w io.Writer, report any) error {
	raw, err := json.Marshal(report, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal devsim json: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}

// WriteStepTraces formats a slice of step traces into sb with a fixed column width for step names.
func WriteStepTraces(sb *strings.Builder, steps []StepTrace, nameWidth int) {
	if nameWidth <= 0 {
		nameWidth = 26
	}
	for _, st := range steps {
		fmt.Fprintf(sb, "  - %-*s %4dms trace=%s %s\n", nameWidth, st.Name, st.DurationMS, st.TraceID, st.Note)
	}
}

// ReadSeedJSONSource loads seed JSON bytes either directly from an inline JSON object or from a local file path.
func ReadSeedJSONSource(source string) ([]byte, error) {
	if strings.HasPrefix(source, "{") {
		return []byte(source), nil
	}
	clean := filepath.Clean(source)
	raw, err := os.ReadFile(clean)
	if err != nil {
		return nil, fmt.Errorf("read seed json %s: %w", clean, err)
	}
	return raw, nil
}

// RequireConnectCode asserts that err carries wantCode and (when non-empty) wantDetail error code.
func RequireConnectCode(err error, wantCode connect.Code, wantDetail, label string) error {
	if err == nil {
		return fmt.Errorf("security %s: expected error %v, got nil", label, wantCode)
	}
	if connect.CodeOf(err) != wantCode {
		return fmt.Errorf("security %s: Connect code = %v, want %v (%w)", label, connect.CodeOf(err), wantCode, err)
	}
	if wantDetail != "" {
		d, ok := rpckit.ExtractErrorDetail(err)
		if !ok || d.GetCode() != wantDetail {
			return fmt.Errorf("security %s: error detail = %q, want %q (%w)", label, d.GetCode(), wantDetail, err)
		}
	}
	return nil
}

// SetIsolatedTenantHeaders attaches the active tenant header and local simulation Origin header to hdr.
func SetIsolatedTenantHeaders(hdr *connect.Header, tenantID string) {
	hdr.Set(httpkit.DefaultTenantHeader, tenantID)
	hdr.Set(httpkit.HeaderOrigin, DefaultOrigin)
}

// SleepWithContext waits for duration d or returns early with ctx.Err() if ctx is canceled.
func SleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

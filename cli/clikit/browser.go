package clikit

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"runtime"
)

const pkceVerifierBytes = 32

// PKCE is an RFC 7636 code verifier and its S256 code challenge.
type PKCE struct {
	// Verifier is the high-entropy secret kept by the client.
	Verifier string
	// Challenge is BASE64URL(SHA256(Verifier)) sent with the authorization request.
	Challenge string
	// Method is always "S256".
	Method string
}

// BrowserOpener opens a URL in the user's browser.
type BrowserOpener func(ctx context.Context, target string) error

// NewPKCE generates a 43-character verifier from 32 random bytes and its S256 challenge.
func NewPKCE() (PKCE, error) {
	buf := make([]byte, pkceVerifierBytes)
	if _, err := rand.Read(buf); err != nil {
		return PKCE{}, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	return PKCE{Verifier: verifier, Challenge: PKCEChallenge(verifier), Method: "S256"}, nil
}

// PKCEChallenge returns the S256 code challenge for verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// OpenBrowser launches the platform URL handler (open, xdg-open, or rundll32) for an http(s) URL.
func OpenBrowser(ctx context.Context, target string) error {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS) {
		return fmt.Errorf("refusing to open non-http URL %q", target)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", u.String()) //nolint:gosec // G204: fixed launcher with a validated http(s) URL argument.
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", u.String()) //nolint:gosec // G204: fixed launcher with a validated http(s) URL argument.
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", u.String()) //nolint:gosec // G204: fixed launcher with a validated http(s) URL argument.
	}
	return cmd.Start()
}

// OpenOrPrint tries open (when enabled) and always prints the URL to w so users without a
// local browser can continue manually.
func OpenOrPrint(ctx context.Context, w io.Writer, open BrowserOpener, enabled bool, target string) {
	if enabled && open != nil {
		if err := open(ctx, target); err == nil {
			_, _ = fmt.Fprintf(w, "Opened your browser at:\n\n  %s\n\n", target)
			return
		}
	}
	_, _ = fmt.Fprintf(w, "Open this URL in a browser to continue:\n\n  %s\n\n", target)
}

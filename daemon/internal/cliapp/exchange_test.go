package cliapp

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTrustedExchangeStaysOnTheConfiguredOrigin(t *testing.T) {
	t.Parallel()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("credential reached another origin")
	}))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !r.Close || r.ProtoMajor != 1 {
			t.Error("expected a single nonpersistent HTTP/1 POST")
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	client := exchangeClient(origin.URL, newTransport)
	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, origin.URL}, {http.MethodPost, other.URL}, {http.MethodPost, origin.URL},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.target, strings.NewReader("fixture"))
		if err != nil {
			t.Fatal(err)
		}
		if tc.method != http.MethodPost || tc.target != origin.URL {
			body, writer := io.Pipe()
			_ = writer.Close()
			req.Body = body
			if unexpected, rejected := client.Do(req); rejected == nil {
				_ = unexpected.Body.Close()
				t.Fatal("unexpected exchange accepted")
			}
			if _, readErr := body.Read(make([]byte, 1)); !errors.Is(readErr, io.ErrClosedPipe) {
				t.Fatal("rejection did not close request body", readErr)
			}
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusTemporaryRedirect {
			t.Fatalf("unexpected exchange: %s %s returned %d", tc.method, tc.target, resp.StatusCode)
		}
	}
}

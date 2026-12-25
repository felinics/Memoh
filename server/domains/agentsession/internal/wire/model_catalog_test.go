package wire_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type catalogTransport func(*http.Request) (*http.Response, error)

func (f catalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestContextWindowSupplement(t *testing.T) {
	t.Parallel()

	const catalog = `{
		"other":{"models":{"exact":{"limit":{"context":999}}}},
		"source":{"models":{
			"exact":{"limit":{"context":8192}},
			"known":{"limit":{"context":999}},
			"short":{"limit":{"context":32}},
			"zero":{"limit":{"context":0}}
		}}
	}`
	var requests int
	client := &http.Client{Transport: catalogTransport(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodGet || req.URL.String() != "https://models.dev/api.json" ||
			req.Body != nil || len(req.Header) != 1 || req.Header.Get("Accept") != "application/json" {
			t.Error("expected only a public catalog GET without tenant data")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(catalog))}, nil
	})}
	exec := wire.NewExecutor(wire.Options{HTTPClient: client})
	models := []llm.ModelSpec{
		{ID: "known", ContextWindow: new(int64(4096))},
		{ID: "exact", MaxOutputTokens: new(int64(512))},
		{ID: "short", MaxOutputTokens: new(int64(256))},
		{ID: "zero"},
		{ID: "Exact"},
		{ID: "source/exact"},
	}
	if n, err := exec.FillContextWindows(t.Context(), "", models); err != nil || n != 0 || requests != 0 {
		t.Fatalf("plain refresh: count=%d, requests=%d, err=%v", n, requests, err)
	}
	if n, err := exec.FillContextWindows(t.Context(), "source", models); err != nil || n != 1 || requests != 1 {
		t.Fatalf("supplement: count=%d, requests=%d, err=%v", n, requests, err)
	}
	for i, want := range []int64{4096, 8192, 0, 0, 0, 0} {
		got := models[i].ContextWindow
		if (got == nil) != (want == 0) || (got != nil && *got != want) {
			t.Errorf("unexpected window for %q, want %d (0 means unknown)", models[i].ID, want)
		}
	}
	if n, err := exec.FillContextWindows(t.Context(), "source", models[:2]); err != nil || n != 0 || requests != 1 {
		t.Fatalf("complete catalog: count=%d, requests=%d, err=%v", n, requests, err)
	}
}

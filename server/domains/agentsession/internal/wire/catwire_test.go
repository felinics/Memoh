package wire_test

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type catalogReply struct {
	status int
	header http.Header
	body   string
}

func catalogExecutor(t *testing.T, replies ...catalogReply) *wire.Executor {
	t.Helper()
	t.Cleanup(func() {
		if len(replies) != 0 {
			t.Errorf("%d catalog pages not requested", len(replies))
		}
	})
	client := &http.Client{Transport: catalogTransport(func(*http.Request) (*http.Response, error) {
		if len(replies) == 0 {
			t.Fatal("unexpected catalog request")
		}
		page := replies[0]
		replies = replies[1:]
		return &http.Response{StatusCode: page.status, Header: page.header, Body: io.NopCloser(strings.NewReader(page.body))}, nil
	})}
	return wire.NewExecutor(wire.Options{HTTPClient: client})
}

func TestModelCatalogRequiresCompletePages(t *testing.T) {
	t.Parallel()
	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://catalog.invalid")
	first := catalogReply{status: http.StatusOK, body: `{"data":[{"id":"first"}],"next_cursor":"next"}`}
	partial := catalogReply{status: http.StatusPartialContent, body: `{"data":[{"id":"partial"}]}`}
	ranged := catalogReply{status: http.StatusOK, header: http.Header{"Content-Range": {"bytes 0-10/24"}}, body: `{"data":[]}`}
	for name, pages := range map[string][]catalogReply{
		"partial first": {partial},
		"partial last":  {first, partial},
		"ranged first":  {ranged},
		"ranged last":   {first, ranged},
	} {
		models, err := catalogExecutor(t, pages...).FetchModelCatalog(t.Context(), target)
		if err == nil || models != nil {
			t.Errorf("%s: got models=%v, err=%v, want no catalog and an error", name, models, err)
		}
	}
	empty := catalogReply{status: http.StatusOK, body: `{"data":[]}`}
	if models, err := catalogExecutor(t, empty).FetchModelCatalog(t.Context(), target); err != nil || models == nil || len(models) != 0 {
		t.Fatalf("explicit empty catalog: models=%v, err=%v", models, err)
	}
	models, err := catalogExecutor(t, first, empty).FetchModelCatalog(t.Context(), target)
	if err != nil || len(models) != 1 || models[0].ID != "first" {
		t.Fatalf("empty last page: models=%v, err=%v", models, err)
	}
}

func TestModelCatalogReasoningLevels(t *testing.T) {
	t.Parallel()
	const body = `{"models":[
		{"slug":"mixed","default_reasoning_level":"persistent","supported_reasoning_levels":[{"effort":"high"},{"effort":"persistent"},{"effort":"ultra"}]},
		{"slug":"unavailable","default_reasoning_level":"persistent"},
		{"slug":"automatic","default_reasoning_level":"auto"}
	]}`
	target := newResponsesTestTarget(llm.ResponsesConfig{}, "https://catalog.invalid")
	models, err := catalogExecutor(t, catalogReply{status: http.StatusOK, body: body}).FetchModelCatalog(t.Context(), target)
	if err != nil || len(models) != 3 {
		t.Fatalf("catalog: models=%v, err=%v", models, err)
	}
	for i, want := range []llm.ModelEffort{
		{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortHigh, llm.ReasoningEffortMax}},
		{},
		{SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortAuto}, DefaultLevel: llm.ReasoningEffortAuto},
	} {
		got := models[i].Effort
		if got == nil || got.DefaultLevel != want.DefaultLevel || !slices.Equal(got.SupportedLevels, want.SupportedLevels) {
			t.Errorf("%s: effort=%+v, want %+v", models[i].ID, got, want)
		}
	}
}

func TestContextWindowSourceSelection(t *testing.T) {
	t.Parallel()
	const body = `{"Source":{"models":[]},"source":{"models":{"m":{"limit":{"context":8192}}}},"other":{"models":false}}`
	page := catalogReply{status: http.StatusOK, body: body}
	exec := catalogExecutor(t, page, page)
	models := []llm.ModelSpec{{ID: "m"}}
	if n, err := exec.FillContextWindows(t.Context(), "SOURCE", models); err != nil || n != 0 || models[0].ContextWindow != nil {
		t.Fatalf("missing source: count=%d, models=%v, err=%v", n, models, err)
	}
	n, err := exec.FillContextWindows(t.Context(), "source", models)
	if err != nil || n != 1 || models[0].ContextWindow == nil || *models[0].ContextWindow != 8192 {
		t.Fatalf("selected source: count=%d, models=%v, err=%v", n, models, err)
	}
}

func TestContextWindowRejectsIncompleteCatalog(t *testing.T) {
	t.Parallel()
	const (
		entry = `"source":{"models":{"m":{"limit":{"context":8192}}}}`
		body  = `{` + entry + `}`
	)
	for name, page := range map[string]catalogReply{
		"partial":               {status: http.StatusPartialContent, body: body},
		"ranged":                {status: http.StatusOK, header: http.Header{"Content-Range": {"bytes 0-7/12"}}, body: body},
		"null":                  {status: http.StatusOK, body: `null`},
		"invalid selected":      {status: http.StatusOK, body: `{"source":{"models":false}}`},
		"invalid suffix":        {status: http.StatusOK, body: `{` + entry + `,"other":[}`},
		"duplicate source":      {status: http.StatusOK, body: `{` + entry + `,` + entry + `}`},
		"duplicate skipped key": {status: http.StatusOK, body: `{` + entry + `,"other":{"k":0,"k":1}}`},
		"trailing value":        {status: http.StatusOK, body: body + `{}`},
		"oversized":             {status: http.StatusOK, body: body + strings.Repeat(" ", 32<<20)},
	} {
		models := []llm.ModelSpec{{ID: "m"}}
		n, err := catalogExecutor(t, page).FillContextWindows(t.Context(), "source", models)
		if err == nil || n != 0 || models[0].ContextWindow != nil {
			t.Errorf("%s: count=%d, models=%v, err=%v, want no change and an error", name, n, models, err)
		}
	}
}

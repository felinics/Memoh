package application

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	"github.com/felinics/memoh/internal/job"
	"github.com/felinics/memoh/internal/models"
)

// A title call the provider answers with a server error is made again.
func TestGenerateTitleRetriesServerError(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"overloaded","type":"server_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"r","object":"chat.completion","created":0,"model":"m",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"Trip planning"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
	}))
	t.Cleanup(server.Close)

	svc := &Service{logger: slog.New(slog.DiscardHandler)}
	provider := sqlc.Provider{ClientType: "openai-completions", Config: []byte(`{"base_url":"` + server.URL + `","api_key":"k"}`)}
	title, err := svc.generateTitle(context.Background(), "user-1", models.GetResponse{ModelID: "m"}, provider, "help me plan a trip")
	if err != nil {
		t.Fatalf("generateTitle() error = %v, want the retried title", err)
	}
	if calls.Load() != 2 || title != "Trip planning" {
		t.Fatalf("generateTitle() = %q after %d calls, want the title after 2", title, calls.Load())
	}
}

func TestGenerateTitleRejectsEmptyCompletion(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, content string }{
		{"empty", ""},
		{"whitespace", " \n "},
		{"quoted whitespace", "\"  \""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			content, err := json.Marshal(tt.content)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"r","object":"chat.completion","created":0,"model":"m",` +
					`"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"private reasoning","content":` + string(content) + `},"finish_reason":"length"}],` +
					`"usage":{"prompt_tokens":508,"completion_tokens":2048,"total_tokens":2556}}`))
			}))
			t.Cleanup(server.Close)
			var logs bytes.Buffer
			svc := &Service{logger: slog.New(slog.NewJSONHandler(&logs, nil))}
			provider := sqlc.Provider{ClientType: "openai-completions", Config: []byte(`{"base_url":"` + server.URL + `","api_key":"private-key-fixture"}`)}
			var title string
			err = job.Run(t.Context(), svc.logger, "agent.title", job.Options{}, func(ctx context.Context) error {
				var callErr error
				title, callErr = svc.generateTitle(ctx, "user-1", models.GetResponse{ModelID: "m"}, provider, "private prompt")
				return callErr
			})
			for _, secret := range []string{"private prompt", "private reasoning", "private-key-fixture"} {
				if bytes.Contains(logs.Bytes(), []byte(secret)) {
					t.Fatal("title job logged sensitive request or response data")
				}
			}
			if err == nil || title != "" {
				t.Fatalf("expected empty title failure, got %q, %v", title, err)
			}
			var record struct {
				Level     string
				Fault     apperror.Fault
				Operation string
				Attrs     struct {
					Model  string `json:"model_id"`
					Finish string `json:"finish_reason"`
					Input  int    `json:"input_tokens"`
					Output int    `json:"output_tokens"`
				} `json:"error_attrs"`
			}
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("expected a single job record: %v", err)
			}
			if record.Level != "ERROR" || record.Fault != apperror.FaultDependency || record.Operation != "agent.title" {
				t.Fatalf("unexpected job outcome: %+v", record)
			}
			a := record.Attrs
			if a.Model != "m" || a.Finish != "length" || a.Input != 508 || a.Output != 2048 {
				t.Fatalf("missing title diagnostics: %+v", a)
			}
		})
	}
}

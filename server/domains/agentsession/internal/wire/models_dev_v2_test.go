package wire

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

var refSpaceChunk = bytes.Repeat([]byte{' '}, 32<<10)

type refRoundTripFunc func(*http.Request) (*http.Response, error)

type refUnreadBody struct {
	read bool
}

type refBlockingBody struct {
	done chan struct{}
}

// refPaddedReader streams prefix followed by exact space padding without
// materializing a 24 MiB buffer in memory.
type refPaddedReader struct {
	prefix []byte
	offset int
	spaces int64
}

func (f refRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func (b *refUnreadBody) Read([]byte) (int, error) {
	b.read = true
	return 0, errors.New("unexpected body read")
}

func (b *refUnreadBody) Close() error { return nil }

func (b *refBlockingBody) Read([]byte) (int, error) {
	<-b.done
	return 0, io.EOF
}

func (b *refBlockingBody) Close() error {
	select {
	case <-b.done:
	default:
		close(b.done)
	}
	return nil
}

func newPaddedJSONReader(doc string, totalBytes int64) *refPaddedReader {
	prefix := []byte(doc)
	return &refPaddedReader{
		prefix: prefix,
		spaces: totalBytes - int64(len(prefix)),
	}
}

func (r *refPaddedReader) Read(p []byte) (int, error) {
	if r.offset < len(r.prefix) {
		n := copy(p, r.prefix[r.offset:])
		r.offset += n
		return n, nil
	}
	if r.spaces <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.spaces {
		n = int(r.spaces)
	}
	if n > len(refSpaceChunk) {
		n = len(refSpaceChunk)
	}
	copy(p[:n], refSpaceChunk[:n])
	r.spaces -= int64(n)
	return n, nil
}

func wantSet(ids ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

func v2Catalog(openai, google, deepseek, anthropic, others string) string {
	return `{"openai":{"models":{` + openai + `}},` +
		`"google":{"models":{` + google + `}},` +
		`"deepseek":{"models":{` + deepseek + `}},` +
		`"anthropic":{"models":{` + anthropic + `}}` + others + `}`
}

func v2Reasoning(fields string) string {
	return `{"capabilities":{"reasoning":{` + fields + `}}}`
}

func decodeRef(t *testing.T, doc, source string, ids ...string) domain.ReferenceResult {
	t.Helper()
	res, err := decodeModelsDevV2(strings.NewReader(doc), wantSet(ids...), source)
	if err != nil {
		t.Fatalf("decodeModelsDevV2 failed: %v", err)
	}
	return res
}

func assertRefStr(t *testing.T, label string, got *string, want string) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %q", label, got, want)
	}
}

func assertRefInt64(t *testing.T, label string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %d", label, got, want)
	}
}

func assertRefBool(t *testing.T, label string, got *bool, want bool) {
	t.Helper()
	if got == nil || *got != want {
		t.Errorf("%s = %v, want %t", label, got, want)
	}
}

func assertRefEfforts(t *testing.T, label string, got *[]string, want []string) {
	t.Helper()
	if got == nil || !slices.Equal(*got, want) {
		t.Errorf("%s = %v, want %v", label, got, want)
	}
}

func TestFetchModelReferenceTransportAndSecurity(t *testing.T) {
	t.Parallel()

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	u, _ := url.Parse(modelsDevV2CatalogURL)
	jar.SetCookies(u, []*http.Cookie{{Name: "sid", Value: "secret-cookie", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}})

	validDoc := v2Catalog(`"gpt-5":{"limit":{"context":400000,"input":272000,"output":128000}}`, "", "", "", "")
	var requests int
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			t.Fatal("injected CheckRedirect must not run")
			return nil
		},
		Transport: refRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			if req.Method != http.MethodGet ||
				req.URL.String() != modelsDevV2CatalogURL ||
				req.URL.RawQuery != "" ||
				req.Body != nil ||
				len(req.Header) != 1 ||
				req.Header.Get("Accept") != "application/json" ||
				req.Header.Get("Cookie") != "" ||
				req.Header.Get("Authorization") != "" ||
				req.Header.Get("If-None-Match") != "" ||
				req.Header.Get("If-Modified-Since") != "" {
				t.Errorf("unexpected outbound request: method=%s url=%s headers=%v", req.Method, req.URL.String(), req.Header)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Set-Cookie": {"tracker=1"}},
				Body:       io.NopCloser(strings.NewReader(validDoc)),
			}, nil
		}),
	}
	exec := NewExecutor(Options{HTTPClient: client})

	// Empty wanted set makes zero outbound requests.
	emptyRes, err := exec.FetchModelReference(t.Context(), nil, "")
	if err != nil || emptyRes == nil || len(emptyRes) != 0 || requests != 0 {
		t.Fatalf("empty wanted: res=%v, requests=%d, err=%v", emptyRes, requests, err)
	}

	res, err := exec.FetchModelReference(t.Context(), wantSet("gpt-5"), "")
	if err != nil || requests != 1 {
		t.Fatalf("FetchModelReference: requests=%d, err=%v", requests, err)
	}
	if client.Jar != jar {
		t.Error("caller HTTPClient.Jar was mutated")
	}
	got := res["gpt-5"]
	if got == nil {
		t.Fatalf("expected non-nil ReferenceFields for gpt-5, got %v", res)
	}
	assertRefInt64(t, "gpt-5 context", got.ContextWindow, 400000)
	assertRefInt64(t, "gpt-5 input", got.InputTokenLimit, 272000)
	assertRefInt64(t, "gpt-5 output", got.MaxOutputTokens, 128000)

	// Non-200 statuses and Content-Range must fail without retries, redirects, or body leakage.
	for name, reply := range map[string]struct {
		status int
		header http.Header
		body   string
	}{
		"201 created":    {status: http.StatusCreated, body: validDoc},
		"204 empty":      {status: http.StatusNoContent, body: ""},
		"206 partial":    {status: http.StatusPartialContent, body: validDoc},
		"302 redirect":   {status: http.StatusFound, header: http.Header{"Location": {"https://evil.invalid/api.json"}}, body: "redirect-secret"},
		"304 unmodified": {status: http.StatusNotModified, body: ""},
		"404 not found":  {status: http.StatusNotFound, body: "notfound-secret"},
		"429 rate":       {status: http.StatusTooManyRequests, body: "ratelimit-secret"},
		"500 internal":   {status: http.StatusInternalServerError, body: "internal-secret"},
		"content-range":  {status: http.StatusOK, header: http.Header{"Content-Range": {"bytes 0-10/20"}}, body: validDoc},
	} {
		var attempts int
		badExec := NewExecutor(Options{HTTPClient: &http.Client{Transport: refRoundTripFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: reply.status,
				Header:     reply.header,
				Body:       io.NopCloser(strings.NewReader(reply.body)),
			}, nil
		})}})
		badRes, badErr := badExec.FetchModelReference(t.Context(), wantSet("gpt-5"), "")
		if badErr == nil || badRes != nil || attempts != 1 {
			t.Errorf("%s: res=%v attempts=%d err=%v, want single-attempt error", name, badRes, attempts, badErr)
		}
		if badErr != nil && strings.Contains(badErr.Error(), "secret") {
			t.Errorf("%s: error leaked upstream body: %v", name, badErr)
		}
	}

	// Declared Content-Length exceeding 24 MiB fails before reading response body.
	unread := &refUnreadBody{}
	bigHeaderExec := NewExecutor(Options{HTTPClient: &http.Client{Transport: refRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: modelsDevV2MaxBytes + 1,
			Body:          unread,
		}, nil
	})}})
	if bigRes, bigErr := bigHeaderExec.FetchModelReference(t.Context(), wantSet("gpt-5"), ""); bigErr == nil || bigRes != nil || unread.read {
		t.Fatalf("oversized Content-Length: res=%v read=%t err=%v", bigRes, unread.read, bigErr)
	}

	// Real HTTP server redirect check via injectable endpoint helper.
	var targetHits, redirectHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			redirectHits.Add(1)
			http.Redirect(w, r, "/target", http.StatusFound)
		case "/target":
			targetHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, validDoc)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	srvExec := NewExecutor(Options{HTTPClient: srv.Client()})
	if rRes, rErr := srvExec.fetchModelReference(t.Context(), srv.URL+"/redirect", wantSet("gpt-5"), ""); rErr == nil || rRes != nil || redirectHits.Load() != 1 || targetHits.Load() != 0 {
		t.Fatalf("httptest redirect: res=%v redirectHits=%d targetHits=%d err=%v", rRes, redirectHits.Load(), targetHits.Load(), rErr)
	}
	okRes, okErr := srvExec.fetchModelReference(t.Context(), srv.URL+"/target", wantSet("gpt-5"), "")
	if okErr != nil || okRes["gpt-5"] == nil || targetHits.Load() != 1 {
		t.Fatalf("httptest direct: res=%v targetHits=%d err=%v", okRes, targetHits.Load(), okErr)
	}
}

func TestFetchModelReferenceSizeLimitsAndEOF(t *testing.T) {
	t.Parallel()

	baseDoc := v2Catalog(`"m":{"limit":{"context":8192}}`, "", "", "", "")
	if modelsDevV2MaxBytes != 24<<20 {
		t.Fatalf("modelsDevV2MaxBytes=%d, want %d", modelsDevV2MaxBytes, 24<<20)
	}

	// Declared Content-Length above the production 24 MiB cap fails immediately without reading body.
	unread := &refUnreadBody{}
	clExec := NewExecutor(Options{HTTPClient: &http.Client{Transport: refRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: modelsDevV2MaxBytes + 1,
			Body:          unread,
		}, nil
	})}})
	if clRes, clErr := clExec.FetchModelReference(t.Context(), wantSet("m"), ""); clErr == nil || clRes != nil || unread.read {
		t.Fatalf("24 MiB + 1 B Content-Length: res=%v err=%v read=%t, want error without body read", clRes, clErr, unread.read)
	}

	// Unknown-length body at exact limit passes; +1 B fails (bounded cap keeps -race fast).
	const streamLimit int64 = 256 << 10
	runStreamSize := func(totalBytes int64) (domain.ReferenceResult, error) {
		exec := NewExecutor(Options{HTTPClient: &http.Client{Transport: refRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Body:          io.NopCloser(newPaddedJSONReader(baseDoc, totalBytes)),
			}, nil
		})}})
		return exec.fetchModelReferenceWithLimit(t.Context(), modelsDevV2CatalogURL, streamLimit, wantSet("m"), "")
	}

	exactRes, exactErr := runStreamSize(streamLimit)
	if exactErr != nil || exactRes["m"] == nil {
		t.Fatalf("exact limit stream: res=%v err=%v", exactRes, exactErr)
	}
	assertRefInt64(t, "exact limit context", exactRes["m"].ContextWindow, 8192)

	overRes, overErr := runStreamSize(streamLimit + 1)
	if overErr == nil || overRes != nil {
		t.Fatalf("limit + 1 B stream: res=%v err=%v, want error", overRes, overErr)
	}

	// Gzipped HTTP response enforces the ceiling on decompressed bytes.
	compressPadded := func(totalBytes int64) []byte {
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			t.Fatalf("gzip writer: %v", err)
		}
		if _, err := io.Copy(gz, newPaddedJSONReader(baseDoc, totalBytes)); err != nil {
			t.Fatalf("gzip copy: %v", err)
		}
		if err := gz.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}
		return buf.Bytes()
	}
	gzExact := compressPadded(streamLimit)
	gzOver := compressPadded(streamLimit + 1)
	gzSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := gzExact
		if r.URL.Path == "/over" {
			payload = gzOver
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer gzSrv.Close()

	gzExec := NewExecutor(Options{HTTPClient: gzSrv.Client()})
	if gzRes, gzErr := gzExec.fetchModelReferenceWithLimit(t.Context(), gzSrv.URL+"/exact", streamLimit, wantSet("m"), ""); gzErr != nil || gzRes["m"] == nil {
		t.Fatalf("gzip exact limit decompressed: res=%v err=%v", gzRes, gzErr)
	}
	if gzRes, gzErr := gzExec.fetchModelReferenceWithLimit(t.Context(), gzSrv.URL+"/over", streamLimit, wantSet("m"), ""); gzErr == nil || gzRes != nil {
		t.Fatalf("gzip limit + 1 B decompressed: res=%v err=%v, want error", gzRes, gzErr)
	}

	// Trailing second document, trailing garbage, or invalid UTF-8 must fail.
	for name, badDoc := range map[string]string{
		"trailing object":       baseDoc + ` {}`,
		"trailing null":         baseDoc + ` null`,
		"trailing garbage":      baseDoc + ` garbage`,
		"trailing invalid utf8": baseDoc + "\xff",
		"non-object root":       `[]`,
		"null root":             `null`,
	} {
		if res, err := decodeModelsDevV2(strings.NewReader(badDoc), wantSet("m"), ""); err == nil || res != nil {
			t.Errorf("%s: res=%v err=%v, want error", name, res, err)
		}
	}
}

func TestFetchModelReferenceTimeoutsAndCancellation(t *testing.T) {
	t.Parallel()

	okDoc := v2Catalog("", "", "", "", "")

	// Default executor caps reference deadline at <= 20s even with 60s default RequestTimeout.
	var gotDeadline time.Time
	var hasDeadline bool
	probeExec := NewExecutor(Options{HTTPClient: &http.Client{Transport: refRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotDeadline, hasDeadline = req.Context().Deadline()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(okDoc))}, nil
	})}})
	if _, err := probeExec.FetchModelReference(t.Context(), wantSet("m"), ""); err != nil {
		t.Fatalf("deadline probe: %v", err)
	}
	if !hasDeadline || time.Until(gotDeadline) > modelsDevV2Timeout+time.Second {
		t.Fatalf("expected deadline <= 20s, has=%t remaining=%s", hasDeadline, time.Until(gotDeadline))
	}

	// Shorter parent deadline is preserved rather than extended to 20s.
	shortParent, shortCancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer shortCancel()
	if _, err := probeExec.FetchModelReference(shortParent, wantSet("m"), ""); err != nil {
		t.Fatalf("short parent probe: %v", err)
	}
	if !hasDeadline || time.Until(gotDeadline) > 350*time.Millisecond {
		t.Fatalf("parent deadline was extended: remaining=%s", time.Until(gotDeadline))
	}

	// Own timeout (header stall) returns DeadlineExceeded without canceling parent.
	hdrExec := NewExecutor(Options{
		RequestTimeout: 40 * time.Millisecond,
		HTTPClient: &http.Client{Transport: refRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})},
	})
	if res, err := hdrExec.FetchModelReference(t.Context(), wantSet("m"), ""); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("header timeout: res=%v err=%v", res, err)
	}

	// Own timeout (body stall) returns DeadlineExceeded.
	bodyExec := NewExecutor(Options{
		StreamIdleTimeout: 40 * time.Millisecond,
		HTTPClient: &http.Client{Transport: refRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: &refBlockingBody{done: make(chan struct{})}}, nil
		})},
	})
	if res, err := bodyExec.FetchModelReference(t.Context(), wantSet("m"), ""); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || res != nil {
		t.Fatalf("body timeout: res=%v err=%v", res, err)
	}

	// Shorter injected HTTPClient.Timeout is honored without mutating caller client.
	shortClient := &http.Client{
		Timeout: 40 * time.Millisecond,
		Transport: refRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}),
	}
	shortClientExec := NewExecutor(Options{HTTPClient: shortClient})
	if res, err := shortClientExec.FetchModelReference(t.Context(), wantSet("m"), ""); !errors.Is(err, context.DeadlineExceeded) || res != nil {
		t.Fatalf("client timeout: res=%v err=%v", res, err)
	}
	if shortClient.Timeout != 40*time.Millisecond {
		t.Errorf("caller HTTPClient.Timeout mutated to %s", shortClient.Timeout)
	}

	// Parent cancellation propagates parent error both before and during the request.
	sentinel := errors.New("caller aborted")
	preCanceled, preCancel := context.WithCancelCause(t.Context())
	preCancel(sentinel)
	if res, err := probeExec.FetchModelReference(preCanceled, wantSet("m"), ""); !errors.Is(err, context.Canceled) || !errors.Is(err, sentinel) || res != nil {
		t.Fatalf("pre-canceled parent: res=%v err=%v", res, err)
	}

	midCtx, midCancel := context.WithCancelCause(t.Context())
	midExec := NewExecutor(Options{HTTPClient: &http.Client{Transport: refRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		midCancel(sentinel)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}})
	if res, err := midExec.FetchModelReference(midCtx, wantSet("m"), ""); !errors.Is(err, context.Canceled) || !errors.Is(err, sentinel) || res != nil {
		t.Fatalf("mid-flight parent cancel: res=%v err=%v", res, err)
	}
}

func TestModelsDevV2FieldMappingAndModelLevelEffort(t *testing.T) {
	t.Parallel()

	// Model-level fields win over contradictory api.* and legacy reasoning_options;
	// service_tiers is never read; limit.input stays separate from limit.context.
	fullRow := `{
		"name": "  GPT-5 Pro  ",
		"limit": {"context": 400000, "input": 272000, "output": 128000},
		"modalities": {"input": ["text", "image/jpeg", "application/pdf"], "output": ["text"]},
		"service_tiers": [{"id": "priority"}],
		"reasoning_options": [{"type": "effort", "values": ["medium"]}],
		"api": {"responses": {"capabilities": {"reasoning": {"supported": true, "effort": ["low"], "default": {"type": "effort", "value": "low"}}}}},
		"capabilities": {
			"tools": {"supported": true, "updates": ["add"]},
			"reasoning": {
				"effort": ["high", "new", "high", " new ", "new"],
				"default": {"value": "high", "type": "effort"},
				"supported": true
			}
		}
	}`
	noVisionRow := `{
		"name": "Text Only",
		"modalities": {"input": ["text", "application/pdf"]},
		"capabilities": {
			"tools": {"supported": false},
			"reasoning": {"supported": false, "default": null}
		}
	}`
	genericImgRow := `{
		"modalities": {"input": ["text", "image"]},
		"capabilities": {
			"reasoning": {"supported": true, "budget": {"min": 1024}, "default": {"value": 4096, "type": "budget"}}
		}
	}`
	wildcardImgRow := `{
		"modalities": {"input": ["image/*"]},
		"capabilities": {
			"reasoning": {"supported": true, "effort": ["low", "medium"], "default": {"type": "effort", "value": "high"}}
		}
	}`
	emptyEffortRow := `{
		"modalities": {"input": []},
		"capabilities": {
			"reasoning": {"supported": true, "effort": [], "default": {"type": "toggle", "value": true}}
		}
	}`
	badNameRow := `{
		"name": "   ",
		"limit": {"input": 100000}
	}`

	doc := v2Catalog(
		`"full":`+fullRow+`,"novision":`+noVisionRow+`,"genimg":`+genericImgRow+`,"wildimg":`+wildcardImgRow+`,"empty-eff":`+emptyEffortRow+`,"blank-name":`+badNameRow,
		"", "", "", "",
	)
	res := decodeRef(t, doc, "", "full", "novision", "genimg", "wildimg", "empty-eff", "blank-name")

	full := res["full"]
	if full == nil {
		t.Fatalf("full row missing or failed: %+v", res)
	}
	assertRefStr(t, "full display name", full.DisplayName, "GPT-5 Pro")
	assertRefInt64(t, "full context", full.ContextWindow, 400000)
	assertRefInt64(t, "full input", full.InputTokenLimit, 272000)
	assertRefInt64(t, "full output", full.MaxOutputTokens, 128000)
	assertRefBool(t, "full tools", full.SupportsTools, true)
	assertRefBool(t, "full reasoning", full.SupportsReasoning, true)
	assertRefBool(t, "full vision", full.SupportsVision, true)
	assertRefEfforts(t, "full efforts", full.EffortLevels, []string{"high", "new", " new "})
	assertRefStr(t, "full default effort", full.DefaultEffort, "high")

	noVision := res["novision"]
	if noVision == nil {
		t.Fatalf("novision row missing or failed")
	}
	assertRefBool(t, "novision tools", noVision.SupportsTools, false)
	assertRefBool(t, "novision reasoning", noVision.SupportsReasoning, false)
	assertRefBool(t, "novision vision", noVision.SupportsVision, false)
	if noVision.EffortLevels != nil || noVision.DefaultEffort != nil {
		t.Errorf("supported=false must leave effort absent (nil), got levels=%v default=%v", noVision.EffortLevels, noVision.DefaultEffort)
	}

	genImg := res["genimg"]
	if genImg == nil {
		t.Fatalf("genimg row missing or failed")
	}
	assertRefBool(t, "genimg vision", genImg.SupportsVision, true)
	assertRefBool(t, "genimg reasoning", genImg.SupportsReasoning, true)
	if genImg.EffortLevels != nil || genImg.DefaultEffort != nil {
		t.Errorf("budget-only reasoning must leave effort absent, got levels=%v default=%v", genImg.EffortLevels, genImg.DefaultEffort)
	}

	wildImg := res["wildimg"]
	if wildImg == nil {
		t.Fatalf("wildimg row missing or failed")
	}
	assertRefBool(t, "wildimg vision", wildImg.SupportsVision, true)
	assertRefEfforts(t, "wildimg efforts", wildImg.EffortLevels, []string{"low", "medium"})
	if wildImg.DefaultEffort != nil {
		t.Errorf("default effort outside effort list must be dropped, got %q", *wildImg.DefaultEffort)
	}

	emptyEff := res["empty-eff"]
	if emptyEff == nil {
		t.Fatalf("empty-eff row missing or failed")
	}
	assertRefBool(t, "empty-eff vision", emptyEff.SupportsVision, false)
	if emptyEff.EffortLevels == nil || len(*emptyEff.EffortLevels) != 0 {
		t.Errorf("explicit empty effort must preserve non-nil empty slice, got %v", emptyEff.EffortLevels)
	}
	if emptyEff.DefaultEffort != nil {
		t.Errorf("toggle default must not set DefaultEffort, got %q", *emptyEff.DefaultEffort)
	}

	blankName := res["blank-name"]
	if blankName == nil {
		t.Fatalf("blank-name row should keep valid limits")
	}
	if blankName.DisplayName != nil || blankName.ContextWindow != nil {
		t.Errorf("blank-name unexpected fields: %+v", blankName)
	}
	assertRefInt64(t, "blank-name input", blankName.InputTokenLimit, 100000)
}

func TestModelsDevV2OfficialPriorityAndFieldConflict(t *testing.T) {
	t.Parallel()

	// Missing or duplicate official vendor (any of the 4) aborts the entire fetch.
	for name, doc := range map[string]string{
		"missing openai":     `{"google":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}}}`,
		"missing google":     `{"openai":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}}}`,
		"missing deepseek":   `{"openai":{"models":{}},"google":{"models":{}},"anthropic":{"models":{}}}`,
		"missing anthropic":  `{"openai":{"models":{}},"google":{"models":{}},"deepseek":{"models":{}}}`,
		"dup anthropic":      v2Catalog("", "", "", "", `,"anthropic":{"models":{}}`),
		"dup openai":         v2Catalog("", "", "", "", `,"openai":{"models":{}}`),
		"official non-obj":   `{"openai":null,"google":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}}}`,
		"official no models": `{"openai":{},"google":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}}}`,
		"official bad mods":  `{"openai":{"models":[]},"google":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}}}`,
		"official dup field": `{"openai":{"name":"a","name":"b","models":{}},"google":{"models":{}},"deepseek":{"models":{}},"anthropic":{"models":{}}}`,
	} {
		if res, err := decodeModelsDevV2(strings.NewReader(doc), wantSet("a"), ""); err == nil || res != nil {
			t.Errorf("%s: res=%v err=%v, want error", name, res, err)
		}
	}

	// Absent effort does not vote against another vendor, whereas explicit [] conflicts.
	peer := `"a":` + v2Reasoning(`"supported":true,"effort":["high"]`)
	for _, absentRow := range []string{
		`{}`,
		`{"capabilities":{}}`,
		v2Reasoning(`"supported":false`),
		v2Reasoning(`"supported":true`),
		v2Reasoning(`"budget":{},"toggle":null,"supported":true`),
	} {
		hit := decodeRef(t, v2Catalog(`"a":`+absentRow, "", peer, "", ""), "", "a")["a"]
		if hit == nil {
			t.Fatalf("absent row %s unexpectedly failed", absentRow)
		}
		assertRefEfforts(t, "absent row "+absentRow, hit.EffortLevels, []string{"high"})
	}
	emptyRow := v2Reasoning(`"supported":true,"effort":[]`)
	emptyConflict := decodeRef(t, v2Catalog(`"a":`+emptyRow, "", peer, "", ""), "", "a")["a"]
	if emptyConflict == nil || emptyConflict.EffortLevels != nil {
		t.Fatalf("explicit [] vs [high] should conflict to nil, got %+v", emptyConflict)
	}

	// Same raw effort set across official vendors picks lexicographically smallest contributing vendor's order;
	// single-field conflict drops only the conflicting field; anthropic official hit ignores conflicting fallbacks.
	vendorRow := func(levels, alias, defEffort string, ctx int64) string {
		return `"same":{"capabilities":{"reasoning":{"supported":true,"effort":` + levels + `,"default":{"type":"effort","value":"high"}}}},` +
			`"alias":{"name":"Shared","limit":{"context":400000,"input":272000,"output":128000},"capabilities":{"tools":{"supported":true},"reasoning":{"supported":true,"effort":["` + alias + `"],"default":{"type":"effort","value":"` + alias + `"}}}},` +
			`"def-conflict":{"capabilities":{"reasoning":{"supported":true,"effort":["low","high"],"default":{"type":"effort","value":"` + defEffort + `"}}}},` +
			`"ctx-conflict":{"limit":{"context":` + strconv.FormatInt(ctx, 10) + `,"output":8192}}`
	}
	doc := v2Catalog(
		vendorRow(`["low","medium","high"]`, "ultra", "low", 100000),
		vendorRow(`["high","low","medium"]`, "ultra", "low", 200000),
		vendorRow(`["medium","high","low"]`, "max", "high", 100000),
		`"claude-sonnet-4-6":{"name":"Claude Sonnet 4.6","limit":{"context":200000,"output":64000},"capabilities":{"reasoning":{"supported":true,"effort":["low","high"],"default":{"type":"effort","value":"high"}}}}`,
		`,"openrouter":{"models":{"claude-sonnet-4-6":{"limit":{"context":1000000,"output":128000},"capabilities":{"reasoning":{"supported":true,"effort":["medium"]}}},"fallback-only":{"limit":{"context":65536,"output":4096}}}}`,
	)
	res := decodeRef(t, doc, "", "same", "alias", "def-conflict", "ctx-conflict", "claude-sonnet-4-6", "fallback-only")

	// Contributing vendors for "same" are openai, google, deepseek (anthropic omitted) -> "deepseek" wins order.
	assertRefEfforts(t, "same effort order", res["same"].EffortLevels, []string{"medium", "high", "low"})
	assertRefStr(t, "same default effort", res["same"].DefaultEffort, "high")

	// "alias": ultra vs max conflicts on effort (dropping effort & default) while keeping agreed limits/name/tools.
	alias := res["alias"]
	if alias == nil || alias.EffortLevels != nil || alias.DefaultEffort != nil {
		t.Fatalf("alias effort should conflict to nil: %+v", alias)
	}
	assertRefStr(t, "alias name", alias.DisplayName, "Shared")
	assertRefInt64(t, "alias context", alias.ContextWindow, 400000)
	assertRefInt64(t, "alias input", alias.InputTokenLimit, 272000)
	assertRefInt64(t, "alias output", alias.MaxOutputTokens, 128000)
	assertRefBool(t, "alias tools", alias.SupportsTools, true)

	// "def-conflict": effort list agrees, default conflicts -> keeps EffortLevels, clears DefaultEffort.
	assertRefEfforts(t, "def-conflict levels", res["def-conflict"].EffortLevels, []string{"low", "high"})
	if res["def-conflict"].DefaultEffort != nil {
		t.Errorf("def-conflict DefaultEffort = %q, want nil", *res["def-conflict"].DefaultEffort)
	}

	// "ctx-conflict": context conflicts, output agrees -> clears ContextWindow, keeps MaxOutputTokens.
	if res["ctx-conflict"].ContextWindow != nil {
		t.Errorf("ctx-conflict ContextWindow = %d, want nil", *res["ctx-conflict"].ContextWindow)
	}
	assertRefInt64(t, "ctx-conflict output", res["ctx-conflict"].MaxOutputTokens, 8192)

	// "claude-sonnet-4-6" hits official anthropic, ignoring conflicting openrouter fallback.
	claude := res["claude-sonnet-4-6"]
	assertRefStr(t, "claude name", claude.DisplayName, "Claude Sonnet 4.6")
	assertRefInt64(t, "claude context", claude.ContextWindow, 200000)
	assertRefInt64(t, "claude output", claude.MaxOutputTokens, 64000)
	assertRefEfforts(t, "claude efforts", claude.EffortLevels, []string{"low", "high"})
	assertRefStr(t, "claude default", claude.DefaultEffort, "high")

	// "fallback-only" is absent from all 4 official vendors -> resolved from openrouter.
	assertRefInt64(t, "fallback-only context", res["fallback-only"].ContextWindow, 65536)
	assertRefInt64(t, "fallback-only output", res["fallback-only"].MaxOutputTokens, 4096)

	// Official empty/bad/duplicate hits never fall back; exact case-sensitive keys only.
	officialEdge := `"v/a":{"id":"a"},"bad":null,"dup":{},"dup":{},"ok":{"limit":{"output":7}}`
	otherEdge := `,"other":{"models":{"v/a":{"limit":{"context":1}},"bad":{},"ok":null,"x":{"limit":{"output":2}}}}`
	edgeRes := decodeRef(t, v2Catalog(officialEdge, "", "", "", otherEdge), "", "v/a", "a", "V/a", "bad", "dup", "ok", "x")
	va, hasVA := edgeRes["v/a"]
	if !hasVA || va == nil || va.ContextWindow != nil || va.MaxOutputTokens != nil || va.EffortLevels != nil {
		t.Fatalf("official empty hit v/a should stay non-nil empty without fallback: has=%t val=%+v", hasVA, va)
	}
	if _, hasInnerID := edgeRes["a"]; hasInnerID {
		t.Error("inner id field must not match")
	}
	if _, hasCaseMismatch := edgeRes["V/a"]; hasCaseMismatch {
		t.Error("case-mismatched slug must not match")
	}
	for _, failedID := range []string{"bad", "dup"} {
		v, ok := edgeRes[failedID]
		if !ok || v != nil {
			t.Errorf("official failed %q: ok=%t val=%+v, want present nil", failedID, ok, v)
		}
	}
	assertRefInt64(t, "ok output", edgeRes["ok"].MaxOutputTokens, 7)
	assertRefInt64(t, "x fallback output", edgeRes["x"].MaxOutputTokens, 2)
}

func TestModelsDevV2ScopedDuplicateKeysAndMalformedRows(t *testing.T) {
	t.Parallel()

	staticInvalidRows := []string{
		`null`,
		`[]`,
		`{"name":null}`,
		`{"name":123}`,
		`{"name":"a","name":"b"}`,
		`{"limit":null}`,
		`{"limit":{"context":2,"context":2}}`,
		`{"limit":{"input":1,"context":92233720368547759}}`,
		`{"limit":{"input":92233720368547759}}`,
		`{"capabilities":null}`,
		`{"capabilities":{},"capabilities":{}}`,
		`{"capabilities":{"tools":{}}}`,
		`{"capabilities":{"tools":{"supported":"true"}}}`,
		`{"capabilities":{"tools":{"supported":true,"supported":true}}}`,
		`{"capabilities":{"reasoning":[]}}`,
		`{"capabilities":{"reasoning":{"supported":true},"reasoning":{"supported":false}}}`,
		v2Reasoning(``),
		v2Reasoning(`"effort":["high"]`),
		v2Reasoning(`"supported":"true"`),
		v2Reasoning(`"supported":null`),
		v2Reasoning(`"supported":true,"supported":true`),
		v2Reasoning(`"supported":false,"effort":[]`),
		v2Reasoning(`"effort":[],"supported":false`),
		v2Reasoning(`"supported":false,"effort":["high"]`),
		v2Reasoning(`"supported":false,"default":{"type":"effort","value":"low"}`),
		v2Reasoning(`"supported":true,"effort":null`),
		v2Reasoning(`"supported":true,"effort":{}`),
		v2Reasoning(`"supported":true,"effort":[],"effort":[]`),
		v2Reasoning(`"supported":true,"effort":[" "]`),
		v2Reasoning(`"effort":[{},1,"ok"],"supported":true`),
		v2Reasoning(`"supported":true,"effort":["low"],"default":"low"`),
		v2Reasoning(`"supported":true,"effort":["low"],"default":{"value":"low"}`),
		v2Reasoning(`"supported":true,"effort":["low"],"default":{"type":"effort"}`),
		v2Reasoning(`"supported":true,"effort":["low"],"default":{"type":"effort","value":1}`),
		v2Reasoning(`"supported":true,"effort":["low"],"default":{"type":"effort","value":"  "}`),
		v2Reasoning(`"supported":true,"effort":["low"],"default":{"type":"effort","value":"low","value":"low"}`),
		`{"modalities":null}`,
		`{"modalities":{"input":null}}`,
		`{"modalities":{"input":["text",1]}}`,
		`{"modalities":{"input":["text"," "]}}`,
		`{"modalities":{"input":["text"],"input":["image"]}}`,
	}
	badNums := []string{"0", "-1", "null", `"1"`, "1.2", "1e3", "9223372036854775808"}
	invalidRows := make([]string, 0, len(staticInvalidRows)+3*len(badNums))
	invalidRows = append(invalidRows, staticInvalidRows...)
	for _, badNum := range badNums {
		invalidRows = append(invalidRows,
			`{"limit":{"input":`+badNum+`}}`,
			`{"limit":{"input":2,"context":`+badNum+`}}`,
			`{"limit":{"output":`+badNum+`}}`,
		)
	}

	for _, row := range invalidRows {
		doc := v2Catalog(`"bad":`+row+`,"next":{"limit":{"output":9}}`, "", "", "", "")
		res := decodeRef(t, doc, "", "bad", "next")
		badVal, hasBad := res["bad"]
		if !hasBad || badVal != nil {
			t.Errorf("row %s: hasBad=%t badVal=%+v, want present nil", row, hasBad, badVal)
		}
		if res["next"] == nil || res["next"].MaxOutputTokens == nil || *res["next"].MaxOutputTokens != 9 {
			t.Errorf("row %s corrupted sibling next: %+v", row, res["next"])
		}
	}

	// Duplicate keys inside skipped subtrees (unwanted model or api.*) do not fail the fetch or valid rows.
	skippedDupDoc := v2Catalog(
		`"unwanted":{"dup":1,"dup":2},"ok":{"api":{"k":1,"k":2},"limit":{"context":16384}}`,
		"", "", "", "",
	)
	skippedRes := decodeRef(t, skippedDupDoc, "", "ok")
	assertRefInt64(t, "ok after skipped dup", skippedRes["ok"].ContextWindow, 16384)

	// Broken or duplicate non-official vendor fails ONLY fallback-resolved IDs, leaving official hits intact.
	for name, brokenFallback := range map[string]string{
		"missing models":       `,"broken":{}`,
		"non-object vendor":    `,"broken":null`,
		"non-object models":    `,"broken":{"models":[]}`,
		"duplicate field":      `,"broken":{"a":1,"a":2,"models":{}}`,
		"duplicate other name": `,"other":{"models":{}}`,
	} {
		doc := v2Catalog(
			`"ok":{"limit":{"output":7}}`, "", "", "",
			`,"other":{"models":{"x":{"limit":{"output":2}}}}`+brokenFallback,
		)
		res := decodeRef(t, doc, "", "ok", "x")
		assertRefInt64(t, name+" official ok", res["ok"].MaxOutputTokens, 7)
		xVal, hasX := res["x"]
		if !hasX || xVal != nil {
			t.Errorf("%s: fallback x has=%t val=%+v, want present nil", name, hasX, xVal)
		}
	}

	// Syntax error inside an unwanted model or already-failed fallback still aborts the whole fetch.
	for name, brokenSyntax := range map[string]string{
		"syntax in unwanted":        v2Catalog(`"ok":{"limit":{"context":8192}},"unwanted":[}`, "", "", "", ""),
		"syntax in failed fallback": v2Catalog(`"ok":{"limit":{"context":8192}}`, "", "", "", `,"broken":{},"after":[}`),
	} {
		if res, err := decodeModelsDevV2(strings.NewReader(brokenSyntax), wantSet("ok"), ""); err == nil || res != nil {
			t.Errorf("%s: res=%v err=%v, want error", name, res, err)
		}
	}
}

func TestModelsDevV2ExplicitSourceFiltering(t *testing.T) {
	t.Parallel()

	doc := v2Catalog(
		`"shared":{"limit":{"context":400000}}`, "", "", "",
		`,"openrouter":{"models":{"shared":{"limit":{"context":128000,"output":16000}},"bad":{"limit":{"context":0}},"good":{"limit":{"context":64000}}}},"broken":{"models":false}`,
	)

	// Explicit source matches strictly that vendor locally, ignoring official vendors and broken other vendors.
	res := decodeRef(t, doc, "openrouter", "shared", "bad", "good", "missing")
	assertRefInt64(t, "openrouter shared context", res["shared"].ContextWindow, 128000)
	assertRefInt64(t, "openrouter shared output", res["shared"].MaxOutputTokens, 16000)
	assertRefInt64(t, "openrouter good context", res["good"].ContextWindow, 64000)
	if badVal, ok := res["bad"]; !ok || badVal != nil {
		t.Errorf("openrouter bad row: ok=%t val=%+v, want present nil", ok, badVal)
	}
	if _, ok := res["missing"]; ok {
		t.Error("absent model should not appear in result map")
	}

	// Case-mismatched or absent explicit source succeeds with empty map.
	missRes := decodeRef(t, doc, "OpenRouter", "shared")
	if len(missRes) != 0 {
		t.Errorf("missing explicit source should yield empty map, got %+v", missRes)
	}

	// Malformed or duplicate explicit source fails the whole fetch.
	if r, err := decodeModelsDevV2(strings.NewReader(doc), wantSet("shared"), "broken"); err == nil || r != nil {
		t.Errorf("broken selected source: res=%v err=%v, want error", r, err)
	}
	dupDoc := `{"custom":{"models":{"a":{"limit":{"context":100}}}},"custom":{"models":{}}}`
	if r, err := decodeModelsDevV2(strings.NewReader(dupDoc), wantSet("a"), "custom"); err == nil || r != nil {
		t.Errorf("duplicate selected source: res=%v err=%v, want error", r, err)
	}
}

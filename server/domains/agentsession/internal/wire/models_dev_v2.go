package wire

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

const (
	modelsDevV2CatalogURL = "https://models.dev/experimental/v2.0/api.json"
	modelsDevV2MaxBytes   = 24 << 20
	modelsDevV2Timeout    = 20 * time.Second
)

// FetchModelReference performs a single anonymous GET against the fixed
// models.dev v2 catalog and resolves exact model reference facts locally.
// When source is non-empty, matching is restricted locally to that exact vendor key.
func (e *Executor) FetchModelReference(
	ctx context.Context,
	wanted map[string]struct{},
	source string,
) (domain.ReferenceResult, error) {
	return e.fetchModelReference(ctx, modelsDevV2CatalogURL, wanted, source)
}

func (e *Executor) fetchModelReference(
	parent context.Context,
	endpoint string,
	wanted map[string]struct{},
	source string,
) (domain.ReferenceResult, error) {
	return e.fetchModelReferenceWithLimit(parent, endpoint, modelsDevV2MaxBytes, wanted, source)
}

func (e *Executor) fetchModelReferenceWithLimit(
	parent context.Context,
	endpoint string,
	maxBytes int64,
	wanted map[string]struct{},
	source string,
) (domain.ReferenceResult, error) {
	if err := parent.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, parentCancelError(parent)
		}
		return nil, &windowCatalogError{message: "model reference catalog request timed out", cause: err}
	}
	if len(wanted) == 0 {
		return make(domain.ReferenceResult), nil
	}
	ctx, cancel, req, client, idleTimeout, err := e.newModelReferenceRequest(parent, endpoint)
	if err != nil {
		return nil, err
	}
	defer cancel()
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(parent.Err(), context.Canceled) {
			return nil, parentCancelError(parent)
		}
		return nil, &windowCatalogError{
			message: "model reference catalog request failed",
			cause:   joinReferenceTimeout(errors.Join(err, ctx.Err(), parent.Err())),
		}
	}
	body := newIdleTimeoutReader(resp.Body, idleTimeout)
	resp.Body = body
	defer func() { _ = resp.Body.Close() }()
	if !completeCatalogResponse(resp) {
		if errors.Is(parent.Err(), context.Canceled) {
			return nil, parentCancelError(parent)
		}
		return nil, &windowCatalogError{
			message: "model reference catalog request rejected",
			cause:   errors.Join(ctx.Err(), parent.Err()),
		}
	}
	if resp.ContentLength > maxBytes {
		return nil, &windowCatalogError{
			message: "model reference catalog response size limit exceeded",
			cause:   errors.Join(ctx.Err(), parent.Err()),
		}
	}
	return decodeModelReferenceStream(parent, ctx, body, maxBytes, wanted, source)
}

func (e *Executor) modelReferenceTimeouts() (time.Duration, time.Duration) {
	timeout := modelsDevV2Timeout
	if e.requestTimeout > 0 && e.requestTimeout < timeout {
		timeout = e.requestTimeout
	}
	idleTimeout := timeout
	if e.streamIdleTimeout > 0 && e.streamIdleTimeout < idleTimeout {
		idleTimeout = e.streamIdleTimeout
	}
	return timeout, idleTimeout
}

func (e *Executor) newModelReferenceRequest(
	parent context.Context,
	endpoint string,
) (context.Context, context.CancelFunc, *http.Request, *http.Client, time.Duration, error) {
	timeout, idleTimeout := e.modelReferenceTimeouts()
	ctx, cancel := context.WithTimeout(parent, timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		cancel()
		return nil, nil, nil, nil, 0, errors.New("invalid model reference catalog request")
	}
	req.Header.Set("Accept", "application/json")
	// Keep the fixed external transport, but never send cookies, follow
	// redirects, or exceed the reference budget even with an injected client.
	client := *e.httpClient(false)
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout <= 0 || client.Timeout > timeout {
		client.Timeout = timeout
	}
	return ctx, cancel, req, &client, idleTimeout, nil
}

func decodeModelReferenceStream(
	parent, ctx context.Context,
	body *idleTimeoutReader,
	limit int64,
	wanted map[string]struct{},
	source string,
) (domain.ReferenceResult, error) {
	reader := new(catalogReader)
	reader.R, reader.N = body, limit+1
	result, decodeErr := decodeModelsDevV2(reader, wanted, source)
	if body.timedOut.Load() {
		reader.err = errors.Join(reader.err, context.DeadlineExceeded)
	}
	if errors.Is(parent.Err(), context.Canceled) {
		return nil, parentCancelError(parent)
	}
	remaining := reader.N - 1
	readErr := joinReferenceTimeout(errors.Join(reader.err, ctx.Err(), parent.Err()))
	switch {
	case errors.Is(readErr, context.Canceled), domain.IsTimeout(readErr):
		return nil, &windowCatalogError{message: "model reference catalog read interrupted", cause: readErr}
	case remaining < 0:
		return nil, &windowCatalogError{message: "model reference catalog response size limit exceeded", cause: readErr}
	case readErr != nil || decodeErr != nil:
		return nil, &windowCatalogError{message: "invalid model reference catalog response", cause: errors.Join(readErr, decodeErr)}
	}
	return result, nil
}

func parentCancelError(parent context.Context) error {
	if cause := context.Cause(parent); cause != nil && !errors.Is(cause, parent.Err()) {
		return errors.Join(parent.Err(), cause)
	}
	return parent.Err()
}

func joinReferenceTimeout(err error) error {
	if domain.IsTimeout(err) && !errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(err, context.DeadlineExceeded)
	}
	return err
}

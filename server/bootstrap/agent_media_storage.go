package bootstrap

import (
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/storage"
)

func storeCleanup(closers ...func() error) func() error {
	return func() error {
		var err error
		for _, closeStore := range closers {
			if closeStore != nil {
				err = errors.Join(err, closeStore())
			}
		}
		return err
	}
}

func validateAgentMediaStorage(cfg storage.StoreConfig, env string, security SecurityConfig) error {
	if cfg.PublicBaseURL != "" {
		return errors.New("agent_media_storage.public_base_url is not allowed for private attachments")
	}
	if err := cfg.Resolve().ValidateEnvWithTransport(IsDevEnv(env), security.IsPrivateNetwork()); err != nil {
		return fmt.Errorf("agent_media_storage: %w", err)
	}
	return nil
}

func resolveAgentMediaStorage(cfg storage.StoreConfig, env string, security SecurityConfig, injected storage.Store, mp metric.MeterProvider, tp trace.TracerProvider) (storage.Store, func() error, error) {
	if err := validateAgentMediaStorage(cfg, env, security); err != nil {
		return nil, nil, err
	}
	if injected != nil {
		return injected, nil, nil
	}
	var opts []storage.Option
	if mp != nil {
		opts = append(opts, storage.WithMeterProvider(mp))
	}
	if tp != nil {
		opts = append(opts, storage.WithTracerProvider(tp))
	}
	store, closeStore, err := storage.NewOptionalStore(cfg, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("bootstrap: init agent_media_storage: %w", err)
	}
	return store, closeStore, nil
}

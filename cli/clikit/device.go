package clikit

import (
	"context"
	"errors"
	"strings"
	"time"
)

const (
	// DevicePollPending indicates that device authorization is still awaiting user approval.
	DevicePollPending = "pending"
	// DevicePollSlowDown indicates that the server requested a longer polling interval.
	DevicePollSlowDown = "slow_down"

	devicePollAuthorizationPending = "authorization_pending"
	defaultDevicePollInterval      = 5 * time.Second
	defaultDeviceSlowDownIncrement = 5 * time.Second
	defaultDeviceExpiresIn         = 60 * time.Second
	defaultDeviceTimeoutMessage    = "device authorization timed out"
	defaultDeviceTimeoutHint       = "restart the sign-in flow to obtain a new verification code"
)

// ErrDevicePollTimeout reports that device authorization polling exceeded its expiration deadline.
var ErrDevicePollTimeout = errors.New(defaultDeviceTimeoutMessage)

type devicePollTimeoutError struct {
	cfg *ConfigError
}

// DevicePollConfig configures RFC 8628 device authorization polling.
type DevicePollConfig struct {
	// Interval is the initial wait between poll attempts; non-positive defaults to 5s.
	Interval time.Duration
	// SlowDownIncrement is added to Interval when the server returns slow_down; non-positive defaults to 5s.
	SlowDownIncrement time.Duration
	// FixedInterval keeps Interval unchanged on slow_down responses (useful in tests).
	FixedInterval bool
	// ExpiresIn bounds total polling time from start; non-positive defaults to 60s.
	ExpiresIn time.Duration
	// TimeoutMessage overrides the ConfigError message returned when ExpiresIn elapses.
	TimeoutMessage string
}

// NewDevicePollTimeoutError constructs a ConfigError-backed timeout error that
// matches ErrDevicePollTimeout via errors.Is and ExitConfig via ExitCode.
func NewDevicePollTimeoutError(message string) error {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = defaultDeviceTimeoutMessage
	}
	return &devicePollTimeoutError{
		cfg: &ConfigError{
			Message: msg,
			Hint:    defaultDeviceTimeoutHint,
		},
	}
}

func (e *devicePollTimeoutError) Error() string { return e.cfg.Error() }

func (e *devicePollTimeoutError) Unwrap() []error { return []error{e.cfg, ErrDevicePollTimeout} }

// PollDeviceToken repeatedly invokes poll until it succeeds, returns a terminal error, ctx is
// canceled, or cfg.ExpiresIn elapses. The poll callback returns (result, status, err): when
// status is DevicePollPending ("pending" or "authorization_pending") polling continues; when
// status is DevicePollSlowDown ("slow_down") the interval increases before retrying; any other
// non-nil err terminates immediately.
func PollDeviceToken[T any](
	ctx context.Context,
	cfg DevicePollConfig,
	poll func(context.Context) (T, string, error),
) (T, error) {
	var zero T
	interval, bump, expiresIn, timeoutMsg := normalizeDevicePollConfig(cfg)
	deadline := time.Now().Add(expiresIn)

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return zero, NewDevicePollTimeoutError(timeoutMsg)
		}
		wait := min(interval, remaining)
		if err := sleepContext(ctx, wait); err != nil {
			return zero, err
		}
		if !time.Now().Before(deadline) {
			return zero, NewDevicePollTimeoutError(timeoutMsg)
		}
		res, status, err := poll(ctx)
		switch strings.ToLower(strings.TrimSpace(status)) {
		case DevicePollPending, devicePollAuthorizationPending:
			continue
		case DevicePollSlowDown:
			if !cfg.FixedInterval {
				interval += bump
			}
			continue
		case "":
			if err != nil {
				return zero, err
			}
			return res, nil
		default:
			if err != nil {
				return zero, err
			}
			return zero, Configf("device authorization failed: %s", status)
		}
	}
}

func normalizeDevicePollConfig(cfg DevicePollConfig) (time.Duration, time.Duration, time.Duration, string) {
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultDevicePollInterval
	}
	bump := cfg.SlowDownIncrement
	if bump <= 0 {
		bump = defaultDeviceSlowDownIncrement
	}
	expiresIn := cfg.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = defaultDeviceExpiresIn
	}
	timeoutMsg := strings.TrimSpace(cfg.TimeoutMessage)
	if timeoutMsg == "" {
		timeoutMsg = defaultDeviceTimeoutMessage
	}
	return interval, bump, expiresIn, timeoutMsg
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

package clikit

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
)

// Process exit codes follow the BSD sysexits.h conventions.
const (
	// ExitOK reports success.
	ExitOK = 0
	// ExitFailure reports an unclassified failure.
	ExitFailure = 1
	// ExitUsage reports a command line usage error (EX_USAGE).
	ExitUsage = 64
	// ExitDataErr reports invalid input data or a rejected precondition (EX_DATAERR).
	ExitDataErr = 65
	// ExitUnavailable reports an unavailable or failing remote service (EX_UNAVAILABLE).
	ExitUnavailable = 69
	// ExitTempFail reports a temporary failure worth retrying later (EX_TEMPFAIL).
	ExitTempFail = 75
	// ExitNoPerm reports missing or rejected credentials and permissions (EX_NOPERM).
	ExitNoPerm = 77
	// ExitConfig reports a local configuration problem such as a missing sign-in (EX_CONFIG).
	ExitConfig = 78
)

// UsageError reports invalid command line usage and maps to ExitUsage.
type UsageError struct {
	// Message describes the usage problem.
	Message string
}

// ConfigError reports a local configuration problem and maps to ExitConfig.
type ConfigError struct {
	// Message describes the configuration problem.
	Message string
}

// ExitError attaches an explicit exit code to an error.
type ExitError struct {
	// Code is the process exit code.
	Code int
	// Err is the underlying error.
	Err error
}

// Error implements error.
func (e *UsageError) Error() string { return e.Message }

// Error implements error.
func (e *ConfigError) Error() string { return e.Message }

// Error implements error.
func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return e.Err.Error()
}

// Unwrap returns the underlying error.
func (e *ExitError) Unwrap() error { return e.Err }

// Usagef formats a UsageError.
func Usagef(format string, args ...any) error {
	return &UsageError{Message: fmt.Sprintf(format, args...)}
}

// Configf formats a ConfigError.
func Configf(format string, args ...any) error {
	return &ConfigError{Message: fmt.Sprintf(format, args...)}
}

// ExitCode maps err to a sysexits-style process exit code.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	if ee, ok := errors.AsType[*ExitError](err); ok {
		return ee.Code
	}
	if _, ok := errors.AsType[*UsageError](err); ok {
		return ExitUsage
	}
	if _, ok := errors.AsType[*ConfigError](err); ok {
		return ExitConfig
	}
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		return ConnectExitCode(ce.Code())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ExitTempFail
	}
	return ExitFailure
}

// ConnectExitCode maps a ConnectRPC status code to a sysexits-style exit code.
func ConnectExitCode(code connect.Code) int {
	switch code {
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodeAlreadyExists,
		connect.CodeOutOfRange, connect.CodeNotFound:
		return ExitDataErr
	case connect.CodeResourceExhausted, connect.CodeAborted, connect.CodeDeadlineExceeded:
		return ExitTempFail
	case connect.CodeUnauthenticated, connect.CodePermissionDenied:
		return ExitNoPerm
	case connect.CodeUnavailable, connect.CodeInternal, connect.CodeUnknown, connect.CodeDataLoss,
		connect.CodeUnimplemented:
		return ExitUnavailable
	case connect.CodeCanceled:
		return ExitFailure
	default:
		return ExitFailure
	}
}

// HTTPStatusExitCode maps a plain HTTP response status to a sysexits-style exit code.
func HTTPStatusExitCode(status int) int {
	switch {
	case status < 400:
		return ExitOK
	case status == 401 || status == 403:
		return ExitNoPerm
	case status == 408 || status == 429:
		return ExitTempFail
	case status < 500:
		return ExitDataErr
	default:
		return ExitUnavailable
	}
}

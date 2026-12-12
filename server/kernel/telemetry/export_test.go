package telemetry

import "github.com/getsentry/sentry-go"

// WithSentryTransport injects a custom sentry.Transport for white-box error-tracking unit tests.
func WithSentryTransport(tr sentry.Transport) SetupOption {
	return func(o *setupOptions) {
		if tr != nil {
			o.sentryTransport = tr
		}
	}
}

// NormalizeFirstPartyPrefixes exposes first-party module prefix normalization for white-box unit tests.
func NormalizeFirstPartyPrefixes(extra ...string) []string {
	return normalizeFirstPartyPrefixes(extra)
}

// IsFirstPartyPackage exposes package InApp classification for white-box unit tests.
func IsFirstPartyPackage(module string, prefixes []string) bool {
	return isFirstPartyPackage(module, prefixes)
}

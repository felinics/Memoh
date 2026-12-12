package httpclient

var (
	ErrBlockedIPForTest              = errBlockedIP
	ErrRedirectBlockedForTest        = errRedirectBlocked
	NewTrustedBaseTransportForTest   = newTrustedBaseTransport
	NewUntrustedBaseTransportForTest = newUntrustedBaseTransport
	WrapUntrustedTransportForTest    = wrapUntrustedTransport
	WrapTLSObservabilityForTest      = wrapTLSObservability
)

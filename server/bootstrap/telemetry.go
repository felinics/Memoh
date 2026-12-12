package bootstrap

import "github.com/felinics/memoh/v2/server/kernel/telemetry"

// TelemetryOptions returns OSS domain OpenTelemetry histogram bucket bindings so kernel/telemetry
// remains free of domain-specific instrument names.
func TelemetryOptions() []telemetry.SetupOption {
	return []telemetry.SetupOption{
		telemetry.WithExtraExtendedLatencyInstruments(
			"iam.oauth.provider.duration",
			"iam.access_resolve.duration",
			"notifications.provider.send.duration",
		),
	}
}

package public

import "github.com/felinics/memoh/v2/server/kernel/flags"

const (
	// FlagTeamCreationPaused is a global operational kill switch that pauses new team creation.
	FlagTeamCreationPaused = "iam.team_creation.paused"
)

// KillSwitchDefinitions returns all compile-time registered IAM operational kill-switch definitions.
// Default descriptions remain empty so runtime storage holds only operator custom overrides and UIs localize by key.
func KillSwitchDefinitions() []flags.KillSwitchDefinition {
	return []flags.KillSwitchDefinition{
		{
			Key:             FlagTeamCreationPaused,
			DefaultActive:   false,
			AllowExemptions: false,
			ClientVisible:   true,
		},
	}
}

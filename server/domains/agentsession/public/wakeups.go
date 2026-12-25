package public

// Isolated River schema, queue, and job kind identifiers for AgentCore session wakeups.
const (
	// DefaultWakeupRiverSchema is the dedicated PostgreSQL schema isolating AgentCore River tables from public.river_*.
	DefaultWakeupRiverSchema = "agentcore_jobs"
	// WakeupQueueName is the River queue name dedicated to lightweight session wakeup signals.
	WakeupQueueName = "agentcore_wakeups"
	// WakeupJobKind is the River job kind string for session wakeup jobs.
	WakeupJobKind = "agentcore.session.wakeup"
	// DefaultWakeupMaxAttempts is the canonical retry budget declared on WakeupJobArgs.InsertPolicy().
	DefaultWakeupMaxAttempts = 5
)

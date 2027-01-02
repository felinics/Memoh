package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"uuid"

	"google.golang.org/protobuf/reflect/protoreflect"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/llmrequests/v1/llmrequestsv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	cliGroupAgent       = "agent"
	cliGroupSession     = "session"
	cliGroupAsk         = "ask"
	cliGroupEvent       = "event"
	cliGroupSchedule    = "schedule"
	cliGroupProvider    = "provider"
	cliGroupACP         = "acp"
	cliGroupMCP         = "mcp"
	cliGroupEnvironment = "environment"
	cliGroupWorkspace   = "workspace"
	cliGroupScript      = "script"
	cliGroupTool        = "tool"
	cliGroupTeam        = "team"
	cliGroupToken       = "token"
	cliGroupTeamKey     = "team-key"
	cliGroupInbox       = "inbox"
	cliGroupSite        = "site"

	clientSurfaceCustomerCLIV2 = "customer_cli_v2"

	featureMultiTenant   = "iam.multi_tenant"
	featureWorkspace     = "workspace"
	featureNotifications = "notifications.in_app"

	subCmdList          = "list"
	subCmdGet           = "get"
	subCmdCreate        = "create"
	subCmdUpdate        = "update"
	subCmdDelete        = "delete"
	subCmdRemove        = "remove"
	subCmdAdd           = "add"
	subCmdSpawn         = "spawn"
	subCmdDelegate      = "delegate"
	subCmdSend          = "send"
	subCmdResume        = "resume"
	subCmdCompact       = "compact"
	subCmdUsage         = "usage"
	subCmdStatus        = "status"
	subCmdRead          = "read"
	subCmdRename        = "rename"
	subCmdRevoke        = "revoke"
	subCmdTransferScope = "transfer-scope"
	subCmdConfig        = "config"
	subCmdClient        = "client"
	subCmdInvite        = "invite"
	subCmdCall          = "call"
	subCmdHelp          = "help"
	subCmdInspect       = "inspect"
)

var (
	mountableMCPNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

	reservedMCPServerNames = map[string]bool{
		"acp": true, "agent": true, "ask": true, "auth": true, subCmdCall: true,
		"completion": true, subCmdConfig: true, "daemon": true, cliGroupEnvironment: true,
		"event": true, subCmdHelp: true, cliGroupInbox: true, subCmdInspect: true, "launcher": true,
		subCmdList: true, "login": true, "logout": true, "mcp": true, "profile": true,
		"provider": true, "schedule": true, "schema": true, "script": true, "session": true,
		"setup": true, cliGroupSite: true, cliGroupTeam: true, cliGroupTeamKey: true,
		"terminal": true, cliGroupToken: true, cliGroupTool: true, "unpair": true,
		"version": true, cliGroupWorkspace: true,
	}

	reservedNestedToolSubcommands = map[string]bool{
		subCmdCall:    true,
		subCmdHelp:    true,
		subCmdInspect: true,
		subCmdList:    true,
	}

	cliAgentSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupAgent, subCmdList},
			group:      cliGroupAgent,
			summary:    "List conversations or direct child subagents",
			forms:      []string{"memoh agent list [--parent ID] [--include-archived] [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists conversations in the active team, or direct child subagents when --parent is specified.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceListConversationsProcedure},
		},
		{
			path:       []string{cliGroupAgent, subCmdSpawn},
			group:      cliGroupAgent,
			summary:    "Spawn a direct child subagent under a parent conversation",
			forms:      []string{"memoh agent spawn --parent ID --name NAME (--message TEXT | --file PATH) [--role ROLE] [--agent ID] [--message-id ID] [--provider ID | --acp-client ID] [--model MODEL] [--acp-config KEY=VALUE]... [--reasoning-effort LEVEL] [--service-tier TIER] [--workspace ID] [--workdir DIR]"},
			detail:     "Creates and starts a direct child subagent conversation with an initial delegated prompt.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSpawnSubagentProcedure},
		},
		{
			path:       []string{cliGroupAgent, subCmdStatus},
			group:      cliGroupAgent,
			summary:    "Show conversation state, turn clock, and settings",
			forms:      []string{"memoh agent status --agent ID [--compact-command ID | --revert-command ID] [--revert-clock N]"},
			detail:     "Inspects live conversation state, turn clocks, completion events, or a compaction/revert command receipt.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationStateProcedure},
		},
		{
			path:    []string{cliGroupAgent, subCmdRead},
			group:   cliGroupAgent,
			summary: "Read or count conversation history records",
			forms:   []string{"memoh agent read --agent ID [--revert-clock N] [--body COMMIT|NEXT_BODY | [--from INDEX] [--to INDEX] [--types TYPE,...] [--first N | --last N | --count]]"},
			detail:  "Reads persisted conversation commits, visible text for a single commit via --body, or counts matching records via --count.",
			procedures: []string{
				agentsessionv1connect.AgentObservationServiceGetConversationHistoryProcedure,
				agentsessionv1connect.AgentObservationServiceCountConversationHistoryProcedure,
			},
		},
		{
			path:       []string{cliGroupAgent, "index"},
			group:      cliGroupAgent,
			summary:    "Read conversation anchor index",
			forms:      []string{"memoh agent index --agent ID [--revert-clock N] [--limit N]"},
			detail:     "Returns conversation index anchors for navigating persisted history.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationIndexProcedure},
		},
		{
			path:       []string{cliGroupAgent, "usage"},
			group:      cliGroupAgent,
			summary:    "Show aggregated token usage for a conversation",
			forms:      []string{"memoh agent usage --agent ID [--revert-clock N] [--from INDEX] [--to INDEX]"},
			detail:     "Aggregates request count and input, output, cached, reasoning, and total tokens for a conversation range.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationUsageProcedure},
		},
		{
			path:       []string{cliGroupAgent, "sql"},
			group:      cliGroupAgent,
			summary:    "Query your own sessions (choose --schema, --query or --file)",
			forms:      []string{"memoh agent sql (--query SQL | --file PATH | --schema)"},
			detail:     "Runs one read-only SELECT query over your persisted session views or prints the public SQL schema and examples.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceQuerySessionSQLProcedure},
		},
		{
			path:       []string{cliGroupAgent, subCmdConfig, subCmdGet},
			group:      cliGroupAgent,
			summary:    "Show current conversation model settings",
			forms:      []string{"memoh agent config get --agent ID [--command-id ID] [--revert-clock N]"},
			detail:     "Displays active provider, model, reasoning, workspace binding, and ACP config overrides, or looks up a config command receipt.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationStateProcedure},
		},
		{
			path:       []string{cliGroupAgent, subCmdConfig, "set"},
			group:      cliGroupAgent,
			summary:    "Update conversation model settings",
			forms:      []string{"memoh agent config set --agent ID [--message-id ID] [--expected-turn-clock N] [--resume true|false] [--provider ID | --acp-client ID] [--model MODEL] [--acp-config KEY=VALUE]... [--replace-acp-config] [--reasoning-effort LEVEL] [--thinking-budget-tokens N] [--service-tier TIER] [--workspace ID] [--workdir DIR] [--clear-workspace]"},
			detail:     "Updates provider, model, reasoning, or workspace configuration on a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupAgent, subCmdRename},
			group:      cliGroupAgent,
			summary:    "Rename a conversation",
			forms:      []string{"memoh agent rename --agent ID --name TEXT"},
			detail:     "Updates the display title of an existing conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceRenameConversationProcedure},
		},
		{
			path:       []string{cliGroupAgent, "submit"},
			group:      cliGroupAgent,
			summary:    "Submit a message to an existing conversation",
			forms:      []string{"memoh agent submit --agent ID (--message TEXT | --file PATH) [--message-id ID] [--expected-turn-clock N]"},
			detail:     "Appends a new user message to an existing conversation and triggers inference.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupAgent, "commit"},
			group:      cliGroupAgent,
			summary:    "Record a progress note on a conversation",
			forms:      []string{"memoh agent commit --agent ID (--message TEXT | --file PATH) [--message-id ID] [--expected-turn-clock N]"},
			detail:     "Appends a structured progress commit note to the conversation timeline.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupAgent, "resume"},
			group:      cliGroupAgent,
			summary:    "Resume a paused conversation",
			forms:      []string{"memoh agent resume --agent ID [--message-id ID] [--expected-turn-clock N]"},
			detail:     "Resumes inference on a paused conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupAgent, "stop"},
			group:      cliGroupAgent,
			summary:    "Stop an active turn in a conversation",
			forms:      []string{"memoh agent stop --agent ID [--message-id ID] [--failure-message TEXT]"},
			detail:     "Requests cancellation of the currently running turn in a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceStopTurnProcedure},
		},
		{
			path:       []string{cliGroupAgent, "throw"},
			group:      cliGroupAgent,
			summary:    "Fail an active turn explicitly with a failure reason",
			forms:      []string{"memoh agent throw --agent ID (--message TEXT | --file PATH)"},
			detail:     "Terminates the active turn with an explicit failure message.",
			procedures: []string{agentsessionv1connect.AgentChatServiceStopTurnProcedure},
		},
		{
			path:       []string{cliGroupAgent, "compact"},
			group:      cliGroupAgent,
			summary:    "Compact conversation history",
			forms:      []string{"memoh agent compact --agent ID [--message-id ID] [--expected-turn-clock N] [--resume true|false]"},
			detail:     "Requests context compaction for a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupAgent, "revert"},
			group:      cliGroupAgent,
			summary:    "Rewind an idle conversation to a commit index",
			forms:      []string{"memoh agent revert --agent ID --until-exclusive INDEX --resume true|false [--message-id ID] [--expected-revert-clock N]"},
			detail:     "Rewinds an idle conversation to keep only commits strictly before --until-exclusive.",
			procedures: []string{agentsessionv1connect.AgentChatServiceRevertConversationProcedure},
		},
		{
			path:       []string{cliGroupAgent, "fork"},
			group:      cliGroupAgent,
			summary:    "Fork an idle conversation into a new independent conversation",
			forms:      []string{"memoh agent fork --agent ID [--target ID] [--expected-revert-clock N] [--commit-index INDEX]"},
			detail:     "Creates an independent conversation forked from an existing conversation's history.",
			procedures: []string{agentsessionv1connect.AgentChatServiceForkConversationProcedure},
		},
	}

	cliSessionSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupSession, subCmdList},
			group:      cliGroupSession,
			summary:    "List your conversations in the active team",
			forms:      []string{"memoh session list [--parent UUID] [--include-archived] [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists conversations in the active team with optional parent and archive filters.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceListConversationsProcedure},
		},
		{
			path:       []string{cliGroupSession, "sql"},
			group:      cliGroupSession,
			summary:    "Query your own sessions (choose --schema, --query or --file)",
			forms:      []string{"memoh session sql (--query SQL | --file PATH | --schema)"},
			detail:     "Runs one read-only SELECT query over your persisted session views or prints the public SQL schema and examples.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceQuerySessionSQLProcedure},
		},
		{
			path:       []string{cliGroupSession, subCmdSpawn},
			group:      cliGroupSession,
			summary:    "Start a new conversation session",
			forms:      []string{"memoh session spawn (--provider ID | --acp-client ID) (--message TEXT | --file PATH) [--agent ID] [--message-id ID] [--model MODEL] [--acp-config KEY=VALUE]... [--reasoning-effort LEVEL] [--service-tier TIER] [--workspace ID] [--workdir DIR]"},
			detail:     "Starts a new top-level conversation session with an opening prompt and provider configuration.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupSession, "new"},
			group:      cliGroupSession,
			summary:    "Start a new independent conversation",
			forms:      []string{"memoh session new (--provider ID | --acp-client ID) (--message TEXT | --file PATH) [--message-id UUID] [--model MODEL] [--acp-config KEY=VALUE]... [--reasoning-effort LEVEL] [--service-tier TIER] [--workspace ID] [--workdir DIR]"},
			detail:     "Reuse the opening message UUID and the same input to retry. Require an ACP provider with --acp-client, including on retries.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:    []string{cliGroupSession, "stop"},
			group:   cliGroupSession,
			summary: "Request cancellation of a conversation's current turn",
			forms:   []string{"memoh session stop <uuid>"},
			detail:  "Targets the observed turn only. Check session status to confirm the result.",
			procedures: []string{
				agentsessionv1connect.AgentObservationServiceGetConversationStateProcedure,
				agentsessionv1connect.AgentChatServiceStopTurnProcedure,
			},
		},
		{
			path:       []string{cliGroupSession, subCmdRename},
			group:      cliGroupSession,
			summary:    "Rename a conversation",
			forms:      []string{"memoh session rename --agent ID --name TEXT"},
			formsV2:    []string{"memoh session rename (<uuid> | --agent ID) --name TEXT"},
			detail:     "Updates the display title of a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceRenameConversationProcedure},
		},
		{
			path:       []string{cliGroupSession, "archive"},
			group:      cliGroupSession,
			summary:    "Archive a conversation",
			forms:      []string{"memoh session archive --agent ID"},
			formsV2:    []string{"memoh session archive (<uuid> | --agent ID)"},
			detail:     "Archives a conversation so it is excluded from default listings.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSetConversationArchivedProcedure},
		},
		{
			path:       []string{cliGroupSession, "unarchive"},
			group:      cliGroupSession,
			summary:    "Restore an archived conversation",
			forms:      []string{"memoh session unarchive --agent ID"},
			formsV2:    []string{"memoh session unarchive (<uuid> | --agent ID)"},
			detail:     "Restores a previously archived conversation to active listings.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSetConversationArchivedProcedure},
		},
		{
			path:       []string{cliGroupSession, subCmdDelete},
			group:      cliGroupSession,
			summary:    "Delete a conversation permanently",
			forms:      []string{"memoh session delete --agent ID"},
			detail:     "Permanently deletes a conversation and its persisted records.",
			procedures: []string{agentsessionv1connect.AgentChatServiceDeleteConversationProcedure},
		},
		{
			path:       []string{cliGroupSession, subCmdDelegate},
			group:      cliGroupSession,
			summary:    "Spawn a direct child subagent under a parent conversation",
			forms:      []string{"memoh session delegate --parent ID --name NAME (--message TEXT | --file PATH) [--role ROLE] [--agent ID] [--message-id ID] [--provider ID | --acp-client ID] [--model MODEL] [--acp-config KEY=VALUE]... [--reasoning-effort LEVEL] [--service-tier TIER] [--workspace ID] [--workdir DIR]"},
			detail:     "Creates and starts a direct child subagent conversation with an initial delegated prompt.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSpawnSubagentProcedure},
			v2Only:     true,
		},
		{
			path:       []string{cliGroupSession, subCmdSend},
			group:      cliGroupSession,
			summary:    "Send a text message to an existing conversation",
			forms:      []string{"memoh session send <uuid> (--message TEXT | --file PATH) [--message-id ID] [--expected-turn-clock N]"},
			detail:     "Appends a new text user message to an existing conversation and triggers inference.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
			v2Only:     true,
		},
		{
			path:       []string{cliGroupSession, subCmdResume},
			group:      cliGroupSession,
			summary:    "Resume a paused conversation",
			forms:      []string{"memoh session resume <uuid> [--message-id ID] [--expected-turn-clock N]"},
			detail:     "Resumes inference on a paused conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
			v2Only:     true,
		},
		{
			path:       []string{cliGroupSession, subCmdCompact},
			group:      cliGroupSession,
			summary:    "Compact conversation history",
			forms:      []string{"memoh session compact <uuid> [--message-id ID] [--expected-turn-clock N] [--resume true|false]"},
			detail:     "Requests context compaction for a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
			v2Only:     true,
		},
		{
			path:       []string{cliGroupSession, subCmdStatus},
			group:      cliGroupSession,
			summary:    "Show conversation state, turn clock, and settings",
			forms:      []string{"memoh session status <uuid> [--compact-command ID | --revert-command ID] [--revert-clock N]"},
			detail:     "Inspects live state, stage, phase, turn clocks, or control receipts for a conversation UUID.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationStateProcedure},
		},
		{
			path:    []string{cliGroupSession, "history"},
			group:   cliGroupSession,
			summary: "Read or count conversation history records",
			forms:   []string{"memoh session history <uuid> [--revert-clock N] [--body COMMIT|NEXT_BODY | [--from INDEX] [--to INDEX] [--types TYPE,...] [--first N | --last N | --count]]"},
			detail:  "Reads persisted history commits, visible text for a single commit, or counts matching records for a conversation UUID.",
			procedures: []string{
				agentsessionv1connect.AgentObservationServiceGetConversationHistoryProcedure,
				agentsessionv1connect.AgentObservationServiceCountConversationHistoryProcedure,
			},
		},
		{
			path:       []string{cliGroupSession, subCmdUsage},
			group:      cliGroupSession,
			summary:    "Show aggregated token usage for a conversation",
			forms:      []string{"memoh session usage <uuid> [--revert-clock N] [--from INDEX] [--to INDEX]"},
			detail:     "Aggregates request count and input, output, cached, reasoning, and total tokens for a conversation range.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationUsageProcedure},
			v2Only:     true,
		},
		{
			path:       []string{cliGroupSession, subCmdConfig, subCmdGet},
			group:      cliGroupSession,
			summary:    "Show current conversation model settings",
			forms:      []string{"memoh session config get <uuid> [--command-id ID] [--revert-clock N]"},
			detail:     "Displays active model and workspace settings for a conversation UUID.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceGetConversationStateProcedure},
		},
		{
			path:       []string{cliGroupSession, subCmdConfig, "set"},
			group:      cliGroupSession,
			summary:    "Update conversation model settings",
			forms:      []string{"memoh session config set <uuid> [--message-id ID] [--expected-turn-clock N] [--resume true|false] [--provider ID | --acp-client ID] [--model MODEL] [--acp-config KEY=VALUE]... [--replace-acp-config] [--reasoning-effort LEVEL] [--thinking-budget-tokens N] [--service-tier TIER] [--workspace ID] [--workdir DIR] [--clear-workspace]"},
			detail:     "Updates provider, model, reasoning, or workspace configuration on a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
			v2Only:     true,
		},
	}

	cliAskEventScheduleSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupAsk, subCmdList},
			group:      cliGroupAsk,
			summary:    "List pending questions for a conversation",
			forms:      []string{"memoh ask list --agent ID"},
			formsV2:    []string{"memoh ask list (--agent ID | --session ID)"},
			detail:     "Lists pending user-question forms awaiting answers on a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceGetConversationProcedure},
		},
		{
			path:       []string{cliGroupAsk, "answer"},
			group:      cliGroupAsk,
			summary:    "Submit answers to a pending ask form",
			forms:      []string{"memoh ask answer <ask-id> --agent ID (--answers JSON | --file PATH) [--message-id ID] [--expected-turn-clock N] [--expected-revert-clock N]"},
			formsV2:    []string{"memoh ask answer (<ask-id> (--agent ID | --session ID) | <uuid>:<ask-id>) (--answers JSON | --file PATH) [--message-id ID] [--expected-turn-clock N] [--expected-revert-clock N]"},
			detail:     "Submits structured JSON answers for a pending ask form on a conversation.",
			procedures: []string{agentsessionv1connect.AgentChatServiceSubmitControlProcedure},
		},
		{
			path:       []string{cliGroupEvent, "await"},
			group:      cliGroupEvent,
			summary:    "Wait for any named event or a timer",
			forms:      []string{"memoh event await ((--event EVENT_ID)... [--timeout SEC] | --timeout SEC) [--agent ID]"},
			detail:     "Blocks until any listed canonical event fires or the timeout elapses.",
			procedures: []string{agentsessionv1connect.AgentObservationServiceAwaitEventProcedure},
		},
		{
			path:       []string{cliGroupSchedule, subCmdList},
			group:      cliGroupSchedule,
			summary:    "List active schedules",
			forms:      []string{"memoh schedule list [--all] [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists scheduled prompts configured in the active team.",
			procedures: []string{agentsessionv1connect.AgentScheduleServiceListSchedulesProcedure},
		},
		{
			path:       []string{cliGroupSchedule, subCmdCreate},
			group:      cliGroupSchedule,
			summary:    "Create a scheduled prompt for a conversation",
			forms:      []string{"memoh schedule create --agent ID --description TEXT (--message TEXT | --file PATH) (--delay-seconds N | --at INSTANT | --cron EXPR) [--request-id ID]"},
			formsV2:    []string{"memoh schedule create (--agent ID | --session ID) --description TEXT (--message TEXT | --file PATH) (--delay-seconds N | --at INSTANT | --cron EXPR) [--request-id ID]"},
			detail:     "Creates a one-shot or recurring cron schedule targeting a conversation.",
			procedures: []string{agentsessionv1connect.AgentScheduleServiceChangeScheduleProcedure},
		},
		{
			path:       []string{cliGroupSchedule, subCmdUpdate},
			group:      cliGroupSchedule,
			summary:    "Update an existing schedule",
			forms:      []string{"memoh schedule update <schedule-id> --agent ID [--description TEXT] [--message TEXT | --file PATH] [--enabled true|false] [--delay-seconds N | --at INSTANT | --cron EXPR] [--request-id ID]"},
			formsV2:    []string{"memoh schedule update <schedule-id> (--agent ID | --session ID) [--description TEXT] [--message TEXT | --file PATH] [--enabled true|false] [--delay-seconds N | --at INSTANT | --cron EXPR] [--request-id ID]"},
			detail:     "Updates description, payload, enabled state, or trigger for an existing schedule.",
			procedures: []string{agentsessionv1connect.AgentScheduleServiceChangeScheduleProcedure},
		},
		{
			path:       []string{cliGroupSchedule, subCmdDelete},
			group:      cliGroupSchedule,
			summary:    "Delete an existing schedule",
			forms:      []string{"memoh schedule delete <schedule-id> --agent ID [--request-id ID]"},
			formsV2:    []string{"memoh schedule delete <schedule-id> (--agent ID | --session ID) [--request-id ID]"},
			detail:     "Deletes a scheduled prompt from a conversation.",
			procedures: []string{agentsessionv1connect.AgentScheduleServiceChangeScheduleProcedure},
		},
	}

	cliProviderSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupProvider, subCmdList},
			group:      cliGroupProvider,
			summary:    "List configured LLM providers",
			forms:      []string{"memoh provider list [--protocol PROTOCOL] [--owner-scope user|tenant] [--enabled true|false] [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists configured LLM providers visible in the active team.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceListProvidersProcedure},
		},
		{
			path:       []string{cliGroupProvider, subCmdGet},
			group:      cliGroupProvider,
			summary:    "Show details for an LLM provider",
			forms:      []string{"memoh provider get <provider_id>"},
			detail:     "Displays configuration metadata and model settings for one LLM provider.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceGetProviderProcedure},
		},
		{
			path:       []string{cliGroupProvider, "test"},
			group:      cliGroupProvider,
			summary:    "Probe connectivity and model health for a provider",
			forms:      []string{"memoh provider test <provider_id> [--model MODEL]"},
			detail:     "Performs a live health probe against a configured LLM provider.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceProbeProviderProcedure},
		},
		{
			path:       []string{cliGroupProvider, subCmdTransferScope},
			group:      cliGroupProvider,
			summary:    "Transfer provider ownership between user and tenant scope",
			forms:      []string{"memoh provider transfer-scope <provider_id> --target-scope user|tenant"},
			detail:     "Moves an LLM provider between personal user scope and shared team tenant scope.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceTransferProviderScopeProcedure},
		},
		{
			path:       []string{cliGroupProvider, subCmdDelete},
			group:      cliGroupProvider,
			summary:    "Delete an LLM provider",
			forms:      []string{"memoh provider delete <provider_id>"},
			detail:     "Permanently removes a configured LLM provider.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceDeleteProviderProcedure},
		},
		{
			path:       []string{cliGroupProvider, "models", subCmdList},
			group:      cliGroupProvider,
			summary:    "List models for a provider",
			forms:      []string{"memoh provider models list <provider_id>"},
			detail:     "Displays the cached model catalog for a provider.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceGetModelCatalogProcedure},
		},
		{
			path:       []string{cliGroupProvider, "models", "refresh"},
			group:      cliGroupProvider,
			summary:    "Refresh cached model catalog for a provider",
			forms:      []string{"memoh provider models refresh <provider_id>"},
			detail:     "Fetches fresh model metadata from the provider upstream and updates the cache.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceRefreshModelCatalogProcedure},
		},
	}

	cliACPSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupACP, "envs"},
			group:      cliGroupACP,
			summary:    "List workspaces eligible to host ACP clients",
			forms:      []string{"memoh acp envs"},
			detail:     "Lists workspaces visible to the caller along with online and ACP capability status.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceListAcpEnvironmentsProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, subCmdList},
			group:      cliGroupACP,
			summary:    "List configured ACP clients",
			forms:      []string{"memoh acp client list [--enabled true|false] [--scope user|tenant] [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists external ACP client providers registered in the active team.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceListProvidersProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, subCmdGet},
			group:      cliGroupACP,
			summary:    "Show details for an ACP client",
			forms:      []string{"memoh acp client get (<id> | --id ID)"},
			detail:     "Displays configuration, workspace binding, and last probe status for an ACP client.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceGetProviderProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, subCmdAdd},
			group:      cliGroupACP,
			summary:    "Register a new ACP client bound to a workspace",
			forms:      []string{"memoh acp client add --name NAME --env WKS --command CMD [--arg ARG]... [--model MODEL] [--default KEY=VALUE]... [--probe [--cwd DIR]] [--scope user|tenant] [--disabled]"},
			detail:     "Registers a workspace-hosted external ACP client provider and optionally probes its capabilities.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceCreateProviderProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, subCmdUpdate},
			group:      cliGroupACP,
			summary:    "Update an existing ACP client configuration",
			forms:      []string{"memoh acp client update (<id> | --id ID) [--name NAME] [--command CMD] [--arg ARG... | --clear-args] [--default KEY=VALUE]... [--clear-defaults] [--enabled true|false]"},
			detail:     "Updates display name, command, arguments, default overrides, or enabled status of an ACP client.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceUpdateProviderProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, "probe"},
			group:      cliGroupACP,
			summary:    "Probe an ACP client on its bound workspace and cache discovered options",
			forms:      []string{"memoh acp client probe (<id> | --id ID) [--cwd DIR]"},
			detail:     "Runs an ACP probe handshake on the bound workspace and caches discovered config options.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceProbeAcpProviderProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, "usage"},
			group:      cliGroupACP,
			summary:    "Inspect cached or refreshed usage statistics for an ACP client",
			forms:      []string{"memoh acp client usage (<id> | --id ID) [--cached | --max-age SECONDS]"},
			detail:     "Returns usage statistics for an ACP client from cache or after refreshing.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceGetAcpClientUsageProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, subCmdDelete},
			group:      cliGroupACP,
			summary:    "Delete an ACP client configuration",
			forms:      []string{"memoh acp client delete (<id> | --id ID)"},
			detail:     "Permanently removes a registered ACP client provider.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceDeleteProviderProcedure},
		},
		{
			path:       []string{cliGroupACP, subCmdClient, subCmdTransferScope},
			group:      cliGroupACP,
			summary:    "Transfer an ACP client between personal user scope and team tenant scope",
			forms:      []string{"memoh acp client transfer-scope (<id> | --id ID) --target-scope user|tenant"},
			detail:     "Transfers ownership of an ACP client between user scope and shared team scope.",
			procedures: []string{llmrequestsv1connect.LlmProviderServiceTransferProviderScopeProcedure},
		},
	}

	cliMCPSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupMCP, subCmdList},
			group:      cliGroupMCP,
			summary:    "List visible MCP servers",
			forms:      []string{"memoh mcp list [--scope user|tenant] [--enabled true|false]"},
			detail:     "Lists personal and team-shared MCP servers visible in the active team.",
			procedures: []string{agentsessionv1connect.McpServiceListMcpServersProcedure},
		},
		{
			path:       []string{cliGroupMCP, subCmdStatus},
			group:      cliGroupMCP,
			summary:    "Show status and discovered tools for an MCP server",
			forms:      []string{"memoh mcp status <server> [--scope user|tenant]"},
			detail:     "Displays connection health and cached discovered tools for an MCP server.",
			procedures: []string{agentsessionv1connect.McpServiceGetMcpServerProcedure},
		},
		{
			path:              []string{cliGroupMCP, subCmdAdd},
			group:             cliGroupMCP,
			summary:           "Register a Streamable HTTP or Workspace Stdio MCP server",
			forms:             []string{"memoh mcp add <server> (--url URL [--bearer TOKEN] [--header KEY=VALUE]... | --env WKS --command CMD [--arg ARG]... [--cwd DIR] [--env-var KEY=VALUE]...) [--description TEXT] [--disabled] [--scope user|tenant]"},
			detail:            "Registers a new Streamable HTTP or workspace-hosted stdio MCP server.",
			procedures:        []string{agentsessionv1connect.McpServiceCreateMcpServerProcedure},
			requireUserOrPerm: sessionpub.PermProvidersWrite,
		},
		{
			path:              []string{cliGroupMCP, subCmdRemove},
			group:             cliGroupMCP,
			summary:           "Remove a configured MCP server",
			forms:             []string{"memoh mcp remove <server> [--scope user|tenant]"},
			detail:            "Permanently deletes a configured MCP server (aliases: delete, rm).",
			procedures:        []string{agentsessionv1connect.McpServiceDeleteMcpServerProcedure},
			requireUserOrPerm: sessionpub.PermProvidersWrite,
		},
		{
			path:              []string{cliGroupMCP, "enable"},
			group:             cliGroupMCP,
			summary:           "Enable an MCP server",
			forms:             []string{"memoh mcp enable <server> [--scope user|tenant]"},
			detail:            "Enables a disabled MCP server.",
			procedures:        []string{agentsessionv1connect.McpServiceSetMcpServerEnabledProcedure},
			requireUserOrPerm: sessionpub.PermProvidersWrite,
		},
		{
			path:              []string{cliGroupMCP, "disable"},
			group:             cliGroupMCP,
			summary:           "Disable an MCP server",
			forms:             []string{"memoh mcp disable <server> [--scope user|tenant]"},
			detail:            "Disables an MCP server without removing its configuration.",
			procedures:        []string{agentsessionv1connect.McpServiceSetMcpServerEnabledProcedure},
			requireUserOrPerm: sessionpub.PermProvidersWrite,
		},
		{
			path:              []string{cliGroupMCP, "reconnect"},
			group:             cliGroupMCP,
			summary:           "Reconnect to an MCP server and refresh its cached tool catalog",
			forms:             []string{"memoh mcp reconnect <server> [--scope user|tenant]"},
			detail:            "Performs a live handshake with an MCP server and refreshes its cached tools.",
			procedures:        []string{agentsessionv1connect.McpServiceReconnectMcpServerProcedure},
			requireUserOrPerm: sessionpub.PermProvidersWrite,
		},
		{
			path:         []string{cliGroupMCP, subCmdTransferScope},
			group:        cliGroupMCP,
			summary:      "Transfer an MCP server between personal (user) and shared team (tenant) scope",
			forms:        []string{"memoh mcp transfer-scope <server> --target-scope user|tenant [--scope user|tenant]"},
			detail:       "Moves an MCP server between personal user scope and shared team tenant scope.",
			procedures:   []string{agentsessionv1connect.McpServiceTransferMcpServerScopeProcedure},
			requirePerms: []authctx.Permission{sessionpub.PermProvidersWrite},
		},
	}

	cliEnvironmentSpecs = []cliCommandSpec{
		{
			path:             []string{cliGroupEnvironment, subCmdList},
			group:            cliGroupEnvironment,
			summary:          "List your private and team-shared workspaces",
			forms:            []string{"memoh environment list [--page-size N] [--page-token TOKEN]"},
			detail:           "Lists registered workspaces visible in the active team (group alias: workspace).",
			procedures:       []string{workspacev1connect.WorkspaceServiceListWorkspacesProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, subCmdGet},
			group:            cliGroupEnvironment,
			summary:          "Show details of a workspace",
			forms:            []string{"memoh environment get <workspace_id>"},
			detail:           "Displays registration metadata and availability status for a workspace.",
			procedures:       []string{workspacev1connect.WorkspaceServiceGetWorkspaceProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, "connect"},
			group:            cliGroupEnvironment,
			summary:          "Show native client setup instructions or issue a one-time connection code (private by default)",
			forms:            []string{"memoh environment connect [--name NAME] [--workdir DIR] [--scope user|tenant] [--powershell] [--for-setup]"},
			detail:           "Prints native installer and setup instructions, and in an interactive terminal or with --for-setup issues a one-time connection code.",
			procedures:       []string{workspacev1connect.WorkspacePairingServiceCreateConnectTokenProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, subCmdRename},
			group:            cliGroupEnvironment,
			summary:          "Rename a workspace",
			forms:            []string{"memoh environment rename <workspace_id> <name>"},
			detail:           "Updates the display name of a registered workspace.",
			procedures:       []string{workspacev1connect.WorkspaceServiceRenameWorkspaceProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, "enable"},
			group:            cliGroupEnvironment,
			summary:          "Enable a disabled workspace",
			forms:            []string{"memoh environment enable <workspace_id>"},
			detail:           "Re-enables a previously disabled workspace.",
			procedures:       []string{workspacev1connect.WorkspaceServiceEnableWorkspaceProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, "disable"},
			group:            cliGroupEnvironment,
			summary:          "Disable a workspace",
			forms:            []string{"memoh environment disable <workspace_id>"},
			detail:           "Disables a workspace without deleting its registration.",
			procedures:       []string{workspacev1connect.WorkspaceServiceDisableWorkspaceProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, subCmdRemove},
			group:            cliGroupEnvironment,
			summary:          "Delete a workspace",
			forms:            []string{"memoh environment remove <workspace_id>"},
			detail:           "Permanently removes a workspace registration (alias: delete).",
			procedures:       []string{workspacev1connect.WorkspaceServiceDeleteWorkspaceProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, "register"},
			group:            cliGroupEnvironment,
			summary:          "Register a machine (private by default)",
			forms:            []string{"memoh environment register <name> [--scope user|tenant]"},
			detail:           "Registers a machine workspace under user or tenant ownership scope.",
			procedures:       []string{workspacev1connect.WorkspaceServiceRegisterMachineProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupEnvironment, subCmdTransferScope},
			group:            cliGroupEnvironment,
			summary:          "Change ownership to user (yourself) or tenant (shared)",
			forms:            []string{"memoh environment transfer-scope <workspace_id> --target-scope user|tenant"},
			detail:           "Transfers workspace ownership between personal user scope and shared team scope.",
			procedures:       []string{workspacev1connect.WorkspaceServiceTransferWorkspaceScopeProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
	}

	cliScriptSpecs = []cliCommandSpec{
		{
			path:             []string{cliGroupScript, subCmdSpawn},
			group:            cliGroupScript,
			summary:          "Run a shell script on a workspace",
			forms:            []string{"memoh script spawn (--env WKS | --workspace WKS) (<script> | --file PATH) [--cwd DIR] [--executor NAME] [--tty] [--name LABEL] [--timeout SEC] [--max-output-tokens N]"},
			detail:           "Starts a process on a connected workspace and waits up to --timeout seconds for initial output (group alias: terminal).",
			procedures:       []string{workspacev1connect.ProcessControlServiceSpawnProcessProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, subCmdList},
			group:            cliGroupScript,
			summary:          "List detected builtin script executors and registered custom scripts for a workspace",
			forms:            []string{"memoh script list (--env WKS | --workspace WKS)"},
			detail:           "Lists available built-in interpreters and custom wrapper scripts configured on a workspace.",
			procedures:       []string{workspacev1connect.WorkspaceServiceListWorkspaceScriptsProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, subCmdAdd},
			group:            cliGroupScript,
			summary:          "Register a derived custom script (receives user script in MEMOH_CMD)",
			forms:            []string{"memoh script add <name> (--env WKS | --workspace WKS) --base EXECUTOR (--script TEXT | --file PATH) [--description TEXT]"},
			detail:           "Registers a named custom wrapper script derived from an available built-in executor.",
			procedures:       []string{workspacev1connect.WorkspaceServiceUpsertWorkspaceScriptProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, subCmdUpdate},
			group:            cliGroupScript,
			summary:          "Update an existing custom script for a workspace",
			forms:            []string{"memoh script update <name> (--env WKS | --workspace WKS) [--base EXECUTOR] [--script TEXT | --file PATH] [--description TEXT]"},
			detail:           "Updates the base executor, body, or description of an existing custom script.",
			procedures:       []string{workspacev1connect.WorkspaceServiceUpsertWorkspaceScriptProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, subCmdRemove},
			group:            cliGroupScript,
			summary:          "Remove a custom script from a workspace",
			forms:            []string{"memoh script remove <name> (--env WKS | --workspace WKS)"},
			detail:           "Deletes a registered custom script from a workspace.",
			procedures:       []string{workspacev1connect.WorkspaceServiceDeleteWorkspaceScriptProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, "refresh"},
			group:            cliGroupScript,
			summary:          "Re-probe builtin script executors on an online workspace daemon",
			forms:            []string{"memoh script refresh (--env WKS | --workspace WKS)"},
			detail:           "Re-probes installed built-in interpreters on an online workspace.",
			procedures:       []string{workspacev1connect.WorkspaceServiceRefreshWorkspaceExecutorsProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, "runs"},
			group:            cliGroupScript,
			summary:          "List recent executions for a workspace",
			forms:            []string{"memoh script runs <workspace_id> [--page-size N] [--page-token TOKEN]"},
			detail:           "Lists recent process executions recorded for a workspace.",
			procedures:       []string{workspacev1connect.ExecutionServiceListExecutionsProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, "details"},
			group:            cliGroupScript,
			summary:          "Inspect execution and process status",
			forms:            []string{"memoh script details <workspace_id> <execution_id>"},
			formsV2:          []string{"memoh script details (<workspace_id> <execution_id> | <workspace_id>:<execution_id>)"},
			detail:           "Displays live or historical process execution status and exit metadata.",
			procedures:       []string{workspacev1connect.ProcessControlServiceGetProcessProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, subCmdRead},
			group:            cliGroupScript,
			summary:          "Read output bytes from a running or recent execution",
			forms:            []string{"memoh script read (--env WKS | --workspace WKS) --run EXEC [--offset BYTES] [--limit BYTES | --follow]"},
			formsV2:          []string{"memoh script read (<workspace_id>:<execution_id> | (--env WKS | --workspace WKS) --run EXEC) [--offset BYTES] [--limit BYTES | --follow]"},
			detail:           "Reads output bytes from an execution starting at --offset, or streams JSON lines with --follow.",
			procedures:       []string{workspacev1connect.ProcessControlServiceReadOutputProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, "write"},
			group:            cliGroupScript,
			summary:          "Send input bytes to a running execution or close its input",
			forms:            []string{"memoh script write (--env WKS | --workspace WKS) --run EXEC ([<chars> | --file PATH] [--eof | --close-stdin])"},
			formsV2:          []string{"memoh script write (<workspace_id>:<execution_id> | (--env WKS | --workspace WKS) --run EXEC) ([<chars> | --file PATH] [--eof | --close-stdin])"},
			detail:           "Writes input bytes to a running execution and optionally sends PTY EOF or closes pipe stdin.",
			procedures:       []string{workspacev1connect.ProcessControlServiceSendInputProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
		{
			path:             []string{cliGroupScript, "kill"},
			group:            cliGroupScript,
			summary:          "Terminate a running process",
			forms:            []string{"memoh script kill <workspace_id> <execution_id>"},
			formsV2:          []string{"memoh script kill (<workspace_id> <execution_id> | <workspace_id>:<execution_id>)"},
			detail:           "Terminates a running execution on the target workspace.",
			procedures:       []string{workspacev1connect.ProcessControlServiceKillProcessProcedure},
			requiredFeatures: []string{featureWorkspace},
		},
	}

	cliToolSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupTool, subCmdList},
			group:      cliGroupTool,
			summary:    "List available top-level command groups and enabled MCP servers",
			forms:      []string{"memoh tool list"},
			detail:     "Lists top-level CLI groups alongside enabled mountable MCP server names.",
			procedures: []string{agentsessionv1connect.McpServiceListMcpServersProcedure},
		},
		{
			path:       []string{cliGroupTool, subCmdHelp},
			group:      cliGroupTool,
			summary:    "Show usage for a command group",
			forms:      []string{"memoh tool help [command...]"},
			detail:     "Displays help for a CLI command path or an enabled dynamic MCP server.",
			procedures: []string{agentsessionv1connect.McpServiceListMcpServersProcedure},
		},
		{
			path:       []string{cliGroupTool, subCmdInspect},
			group:      cliGroupTool,
			summary:    "Inspect discovered tools or a tool schema on an MCP server",
			forms:      []string{"memoh tool inspect <server> [tool] [--scope user|tenant]"},
			detail:     "Displays cached discovered tools or the JSON input/output schema for one tool on an MCP server.",
			procedures: []string{agentsessionv1connect.McpServiceGetMcpServerProcedure},
		},
		{
			path:       []string{cliGroupTool, subCmdCall},
			group:      cliGroupTool,
			summary:    "Invoke an MCP tool on demand",
			forms:      []string{"memoh tool call <server> <tool> [--args JSON | --file PATH] [--scope user|tenant]"},
			detail:     "Calls an enabled MCP tool with a JSON object payload.",
			procedures: []string{agentsessionv1connect.McpServiceCallMcpToolProcedure},
		},
	}

	cliTeamSpecs = []cliCommandSpec{
		{
			path:             []string{cliGroupTeam, subCmdList},
			group:            cliGroupTeam,
			summary:          "List teams you belong to",
			forms:            []string{"memoh team list [--page-size N] [--page-token TOKEN]"},
			detail:           "Lists team tenant memberships for the signed-in user.",
			procedures:       []string{iamv1connect.TenantServiceListMyTenantsProcedure},
			requireUserActor: true,
		},
		{
			path:       []string{cliGroupTeam, subCmdGet},
			group:      cliGroupTeam,
			summary:    "Show the active team",
			forms:      []string{"memoh team get"},
			detail:     "Shows details for the active team tenant (alias: current).",
			procedures: []string{iamv1connect.TenantServiceGetCurrentTenantProcedure},
		},
		{
			path:             []string{cliGroupTeam, "switch"},
			group:            cliGroupTeam,
			summary:          "Select the active team by ID or slug",
			forms:            []string{"memoh team switch <team_id|slug>"},
			detail:           "Resolves a team membership by tenant ID or slug and saves it on the active local profile.",
			procedures:       []string{iamv1connect.TenantServiceListMyTenantsProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupTeam, subCmdCreate},
			group:            cliGroupTeam,
			summary:          "Create a new team",
			forms:            []string{"memoh team create <display_name> [slug]"},
			detail:           "Creates a new team tenant when multi-tenant mode is enabled.",
			procedures:       []string{iamv1connect.TenantServiceCreateTenantProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureMultiTenant},
		},
		{
			path:       []string{cliGroupTeam, subCmdUpdate},
			group:      cliGroupTeam,
			summary:    "Update active team settings",
			forms:      []string{"memoh team update [--display-name TEXT] [--slug SLUG]"},
			detail:     "Updates display name or slug settings for the active team.",
			procedures: []string{iamv1connect.TenantServiceUpdateTenantProcedure},
		},
		{
			path:       []string{cliGroupTeam, "members"},
			group:      cliGroupTeam,
			summary:    "List members of the active team",
			forms:      []string{"memoh team members [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists active members and roles in the active team.",
			procedures: []string{iamv1connect.TenantServiceListTenantMembersProcedure},
		},
		{
			path:       []string{cliGroupTeam, "member-role"},
			group:      cliGroupTeam,
			summary:    "Update a team member's role",
			forms:      []string{"memoh team member-role <user_id> <role>"},
			detail:     "Updates a team member's role in the active team (alias: set-member-role).",
			procedures: []string{iamv1connect.TenantServiceUpdateTenantMemberRoleProcedure},
		},
		{
			path:       []string{cliGroupTeam, "member-remove"},
			group:      cliGroupTeam,
			summary:    "Remove a member from the active team",
			forms:      []string{"memoh team member-remove <user_id>"},
			detail:     "Removes a member from the active team (alias: remove-member).",
			procedures: []string{iamv1connect.TenantServiceRemoveTenantMemberProcedure},
		},
		{
			path:       []string{cliGroupTeam, subCmdInvite, subCmdCreate},
			group:      cliGroupTeam,
			summary:    "Invite a user to the active team",
			forms:      []string{"memoh team invite create <email> [--role ROLE]"},
			detail:     "Creates a pending invitation for a user to join the active team.",
			procedures: []string{iamv1connect.TenantServiceCreateTenantInvitationProcedure},
		},
		{
			path:       []string{cliGroupTeam, subCmdInvite, subCmdList},
			group:      cliGroupTeam,
			summary:    "List invitations for the active team",
			forms:      []string{"memoh team invite list [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists pending and historical invitations for the active team.",
			procedures: []string{iamv1connect.TenantServiceListTenantInvitationsProcedure},
		},
		{
			path:       []string{cliGroupTeam, subCmdInvite, "resend"},
			group:      cliGroupTeam,
			summary:    "Resend a pending team invitation",
			forms:      []string{"memoh team invite resend <invitation_id>"},
			detail:     "Resends a pending team invitation.",
			procedures: []string{iamv1connect.TenantServiceResendTenantInvitationProcedure},
		},
		{
			path:       []string{cliGroupTeam, subCmdInvite, subCmdRevoke},
			group:      cliGroupTeam,
			summary:    "Revoke a pending team invitation",
			forms:      []string{"memoh team invite revoke <invitation_id>"},
			detail:     "Revokes a pending team invitation so it can no longer be accepted.",
			procedures: []string{iamv1connect.TenantServiceRevokeTenantInvitationProcedure},
		},
		{
			path:             []string{cliGroupTeam, subCmdInvite, "accept"},
			group:            cliGroupTeam,
			summary:          "Accept a team invitation token",
			forms:            []string{"memoh team invite accept <token>"},
			detail:           "Accepts a team invitation token for the signed-in account.",
			procedures:       []string{iamv1connect.TenantServiceAcceptTenantInvitationProcedure},
			requireUserActor: true,
		},
	}

	cliCredentialSpecs = []cliCommandSpec{
		{
			path:             []string{cliGroupToken, subCmdList},
			group:            cliGroupToken,
			summary:          "List personal access tokens",
			forms:            []string{"memoh token list [--page-size N] [--page-token TOKEN]"},
			detail:           "Lists personal access tokens owned by the signed-in user.",
			procedures:       []string{iamv1connect.CredentialServiceListPersonalAccessTokensProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupToken, subCmdCreate},
			group:            cliGroupToken,
			summary:          "Create a personal access token",
			forms:            []string{"memoh token create <name> [--scopes SCOPE,...] [--expires-at TIME] [--scoped-tenant-id ID]"},
			detail:           "Mints a new personal access token for the signed-in user.",
			procedures:       []string{iamv1connect.CredentialServiceCreatePersonalAccessTokenProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupToken, "rotate"},
			group:            cliGroupToken,
			summary:          "Rotate a personal access token",
			forms:            []string{"memoh token rotate <token_id> [--grace-period DURATION]"},
			detail:           "Rotates a personal access token and issues a replacement secret.",
			procedures:       []string{iamv1connect.CredentialServiceRotatePersonalAccessTokenProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupToken, subCmdRevoke},
			group:            cliGroupToken,
			summary:          "Revoke a personal access token",
			forms:            []string{"memoh token revoke <token_id>"},
			detail:           "Revokes a personal access token immediately.",
			procedures:       []string{iamv1connect.CredentialServiceRevokePersonalAccessTokenProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupToken, "scopes"},
			group:            cliGroupToken,
			summary:          "List grantable scopes for personal access tokens",
			forms:            []string{"memoh token scopes [--scoped-tenant-id ID]"},
			detail:           "Lists scopes eligible to be granted when minting a personal access token.",
			procedures:       []string{iamv1connect.CredentialServiceGetGrantableScopesProcedure},
			requireUserActor: true,
		},
		{
			path:       []string{cliGroupTeamKey, subCmdList},
			group:      cliGroupTeamKey,
			summary:    "List team API keys",
			forms:      []string{"memoh team-key list [--page-size N] [--page-token TOKEN]"},
			detail:     "Lists team-scoped API keys in the active team.",
			procedures: []string{iamv1connect.CredentialServiceListTenantAPIKeysProcedure},
		},
		{
			path:             []string{cliGroupTeamKey, subCmdCreate},
			group:            cliGroupTeamKey,
			summary:          "Create a team API key",
			forms:            []string{"memoh team-key create <name> [--scopes SCOPE,...] [--expires-at TIME]"},
			detail:           "Creates a new team-scoped API key in the active team.",
			procedures:       []string{iamv1connect.CredentialServiceCreateTenantAPIKeyProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupTeamKey, "rotate"},
			group:            cliGroupTeamKey,
			summary:          "Rotate a team API key",
			forms:            []string{"memoh team-key rotate <key_id> [--grace-period DURATION]"},
			detail:           "Rotates a team-scoped API key and issues a replacement secret.",
			procedures:       []string{iamv1connect.CredentialServiceRotateTenantAPIKeyProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupTeamKey, subCmdRevoke},
			group:            cliGroupTeamKey,
			summary:          "Revoke a team API key",
			forms:            []string{"memoh team-key revoke <key_id>"},
			detail:           "Revokes a team-scoped API key immediately.",
			procedures:       []string{iamv1connect.CredentialServiceRevokeTenantAPIKeyProcedure},
			requireUserActor: true,
		},
		{
			path:             []string{cliGroupTeamKey, "scopes"},
			group:            cliGroupTeamKey,
			summary:          "List grantable scopes for team API keys",
			forms:            []string{"memoh team-key scopes"},
			detail:           "Lists scopes eligible to be granted when minting a team API key.",
			procedures:       []string{iamv1connect.CredentialServiceGetGrantableScopesProcedure},
			requireUserActor: true,
		},
	}

	cliInboxSpecs = []cliCommandSpec{
		{
			path:             []string{cliGroupInbox, subCmdList},
			group:            cliGroupInbox,
			summary:          "List inbox items",
			forms:            []string{"memoh inbox list [--unread-only] [--page-size N] [--page-token TOKEN]"},
			detail:           "Lists personal in-app notification items.",
			procedures:       []string{notificationsv1connect.NotificationServiceListInboxItemsProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, "unread"},
			group:            cliGroupInbox,
			summary:          "Show unread notification count",
			forms:            []string{"memoh inbox unread"},
			detail:           "Displays the unread in-app notification count (alias: unread-count).",
			procedures:       []string{notificationsv1connect.NotificationServiceGetUnreadCountProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, subCmdRead},
			group:            cliGroupInbox,
			summary:          "Mark an inbox item as read",
			forms:            []string{"memoh inbox read <item_id>"},
			detail:           "Marks a single personal inbox item as read.",
			procedures:       []string{notificationsv1connect.NotificationServiceMarkInboxItemReadProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, "read-all"},
			group:            cliGroupInbox,
			summary:          "Mark all inbox items as read",
			forms:            []string{"memoh inbox read-all"},
			detail:           "Marks all unread personal inbox items as read.",
			procedures:       []string{notificationsv1connect.NotificationServiceMarkAllInboxReadProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, subCmdDelete},
			group:            cliGroupInbox,
			summary:          "Delete an inbox item",
			forms:            []string{"memoh inbox delete <item_id>"},
			detail:           "Deletes a personal inbox item.",
			procedures:       []string{notificationsv1connect.NotificationServiceDeleteInboxItemProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, "prefs"},
			group:            cliGroupInbox,
			summary:          "Show notification preferences",
			forms:            []string{"memoh inbox prefs"},
			detail:           "Displays personal notification channel preferences.",
			procedures:       []string{notificationsv1connect.NotificationServiceGetPreferencesProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, "prefs-set"},
			group:            cliGroupInbox,
			summary:          "Update notification preferences",
			forms:            []string{"memoh inbox prefs-set [--category CATEGORY] [--channel CHANNEL] [--enabled true|false]"},
			detail:           "Updates personal notification channel preferences (alias: set-prefs).",
			procedures:       []string{notificationsv1connect.NotificationServiceUpdatePreferencesProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
		{
			path:             []string{cliGroupInbox, "prefs-reset"},
			group:            cliGroupInbox,
			summary:          "Reset notification preference overrides",
			forms:            []string{"memoh inbox prefs-reset [category]"},
			detail:           "Resets personal notification preference overrides to defaults (alias: reset-prefs).",
			procedures:       []string{notificationsv1connect.NotificationServiceResetPreferencesProcedure},
			requireUserActor: true,
			requiredFeatures: []string{featureNotifications},
		},
	}

	cliSiteSpecs = []cliCommandSpec{
		{
			path:       []string{cliGroupSite, "meta"},
			group:      cliGroupSite,
			summary:    "Fetch site metadata",
			forms:      []string{"memoh site meta"},
			detail:     "Fetches deployment edition, capabilities, authentication methods, and locale metadata.",
			procedures: []string{sitev1connect.SiteServiceGetSiteMetaProcedure},
		},
	}
)

type procedureRuleLookup interface {
	RuleForProcedure(procedure string) (rpckit.MethodRule, bool)
}

type delegatedProcedureRuleLookup struct {
	primary   procedureRuleLookup
	delegated map[string]rpckit.MethodRule
}

type cliCatalogDeps struct {
	publicReg procedureRuleLookup
	features  []string
	mcpSvc    mcppub.Service
}

type cliCommandSpec struct {
	path              []string
	group             string
	summary           string
	forms             []string
	formsV2           []string
	detail            string
	procedures        []string
	requireUserActor  bool
	requirePerms      []authctx.Permission
	requireUserOrPerm authctx.Permission
	requiredFeatures  []string
	v2Only            bool
}

// cliCatalogResolver projects only procedures reachable via publicReg (plus connector-hosted customer
// procedures when a split RoleBusinessAPI host carries a validated outbound mTLS connector forwarding
// inventory) and authorized for the caller.
// On split RoleBusinessAPI hosts without trusted connector forwarding peers, connector-hosted customer
// procedures (ProcessControlService and McpService) remain omitted fail-closed instead of fabricating
// routes.
type cliCatalogResolver struct {
	publicReg procedureRuleLookup
	features  map[string]struct{}
	mcpSvc    mcppub.Service
	specs     []cliCommandSpec
}

func newCliCatalogResolver(deps cliCatalogDeps) *cliCatalogResolver {
	featSet := make(map[string]struct{}, len(deps.features))
	for _, raw := range deps.features {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			featSet[trimmed] = struct{}{}
		}
	}
	return &cliCatalogResolver{
		publicReg: deps.publicReg,
		features:  featSet,
		mcpSvc:    deps.mcpSvc,
		specs:     buildCliCatalogSpecs(),
	}
}

func (r *cliCatalogResolver) resolve(
	ctx context.Context,
	req sitepub.CliCatalogRequest,
) (sitepub.CliCatalogResponse, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return sitepub.CliCatalogResponse{}, err
	}
	if ac.CredentialKind == authctx.CredentialMachine {
		return sitepub.CliCatalogResponse{}, apperr.New(
			apperr.KindPermissionDenied,
			authctx.CodeForbidden,
			"machine credential cannot query customer CLI catalog",
		)
	}

	supportsV2 := slices.Contains(req.ClientSurfaces, clientSurfaceCustomerCLIV2)
	prefix := normalizeCliCatalogPath(req.Path, supportsV2)
	entries := make([]sitepub.CliCatalogEntry, 0, len(r.specs))
	for _, spec := range r.specs {
		if spec.v2Only && !supportsV2 {
			continue
		}
		projected := projectSpecForSurface(spec, supportsV2)
		if !matchesPathPrefix(projected.path, prefix) {
			continue
		}
		if !r.isCommandAuthorized(ctx, ac, spec) {
			continue
		}
		entries = append(entries, sitepub.CliCatalogEntry{
			Path:    slices.Clone(projected.path),
			Group:   projected.group,
			Kind:    sitepub.CliCommandKindLeaf,
			Summary: projected.summary,
			Forms:   slices.Clone(projected.forms),
			Detail:  projected.detail,
		})
	}

	if shouldQueryDynamicMCP(prefix) {
		mcpEntries, mcpErr := r.resolveDynamicMCPEntries(ctx, ac, prefix)
		if mcpErr != nil {
			return sitepub.CliCatalogResponse{}, mcpErr
		}
		entries = append(entries, mcpEntries...)
	}
	return sitepub.CliCatalogResponse{Entries: entries}, nil
}

func (r *cliCatalogResolver) isCommandAuthorized(
	ctx context.Context,
	ac authctx.AuthContext,
	spec cliCommandSpec,
) bool {
	if !r.hasFeatures(spec.requiredFeatures) {
		return false
	}
	if spec.requireUserActor && !ac.IsCustomerActor() {
		return false
	}
	if spec.requireUserOrPerm != "" && !ac.IsCustomerActor() && !slices.Contains(ac.Permissions, spec.requireUserOrPerm) {
		return false
	}
	for _, perm := range spec.requirePerms {
		if !slices.Contains(ac.Permissions, perm) {
			return false
		}
	}
	if len(spec.procedures) == 0 {
		return false
	}
	for _, proc := range spec.procedures {
		if !canAuthorizeProcedure(ctx, r.publicReg, proc) {
			return false
		}
	}
	return true
}

func (r *cliCatalogResolver) hasFeatures(required []string) bool {
	for _, feat := range required {
		if _, ok := r.features[feat]; !ok {
			return false
		}
	}
	return true
}

func (r *cliCatalogResolver) resolveDynamicMCPEntries(
	ctx context.Context,
	ac authctx.AuthContext,
	prefix []string,
) ([]sitepub.CliCatalogEntry, error) {
	if r.mcpSvc == nil {
		return nil, nil
	}
	if !canAuthorizeProcedure(ctx, r.publicReg, agentsessionv1connect.McpServiceListMcpServersProcedure) {
		return nil, nil
	}
	canCall := canAuthorizeProcedure(ctx, r.publicReg, agentsessionv1connect.McpServiceCallMcpToolProcedure)
	canInspect := canAuthorizeProcedure(ctx, r.publicReg, agentsessionv1connect.McpServiceGetMcpServerProcedure)
	if !canCall && !canInspect {
		return nil, nil
	}
	actor := mcpCatalogActor(ac)
	// List both enabled and disabled visible servers so a disabled personal server shadows
	// a same-named tenant server consistently with case-insensitive execution resolution.
	servers, err := r.mcpSvc.ListServers(ctx, mcppub.ListParams{
		Actor: actor,
	})
	if err != nil {
		return nil, err
	}
	if len(prefix) <= 1 {
		mountable := selectDynamicMCPServers(servers, isMountableMCPServerName)
		if len(mountable) == 0 {
			return nil, nil
		}
		return buildMCPServerCatalogEntries(mountable, canCall), nil
	}
	nested := selectDynamicMCPServers(servers, isNestedMCPServerName)
	if len(nested) == 0 {
		return nil, nil
	}
	return r.resolveTargetedMCPEntries(ctx, actor, nested, prefix, canCall, canInspect)
}

func (r *cliCatalogResolver) resolveTargetedMCPEntries(
	ctx context.Context,
	actor mcppub.Actor,
	mountable []mcppub.Server,
	prefix []string,
	canCall bool,
	canInspect bool,
) ([]sitepub.CliCatalogEntry, error) {
	targetServerName := prefix[1]
	srv, found := findMountableMCPServer(mountable, targetServerName)
	if !found {
		return nil, nil
	}
	if !canInspect {
		if len(prefix) == 2 {
			return []sitepub.CliCatalogEntry{buildMCPServerEntry(srv, canCall)}, nil
		}
		return nil, nil
	}
	detail, err := r.mcpSvc.GetServer(ctx, actor, mcppub.Target{ServerID: srv.ID})
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
			return nil, nil
		}
		return nil, err
	}
	return buildTargetedMCPCatalogEntries(detail, prefix, canCall), nil
}

func (l delegatedProcedureRuleLookup) RuleForProcedure(procedure string) (rpckit.MethodRule, bool) {
	if l.primary != nil {
		if rule, ok := l.primary.RuleForProcedure(procedure); ok {
			return rule, true
		}
	}
	rule, ok := l.delegated[procedure]
	return rule, ok
}

// hasTrustedConnectorRouting reports whether a split RoleBusinessAPI host carries a validated
// outbound-only mTLS forwarding inventory targeting at least one pinned client-connector holder.
func hasTrustedConnectorRouting(ext Extension) bool {
	if ext.Role != app.RoleBusinessAPI || ext.WorkspaceForwarding == nil || ext.WorkspaceForwarding.Listener != nil {
		return false
	}
	for _, peer := range ext.WorkspaceForwarding.Peers {
		if peer.Address.IsValid() && len(peer.Certificate) > 0 {
			return true
		}
	}
	return false
}

// buildConnectorCatalogRuleLookup keeps publicReg untouched (no connector routes are mounted on
// RoleBusinessAPI) while projecting proto-validated customer rules for connector-hosted services
// when and only when the split business host has a trusted connector forwarding inventory.
func buildConnectorCatalogRuleLookup(
	publicReg procedureRuleLookup,
	ext Extension,
	hasWorkspace bool,
	hasAgentSession bool,
) (procedureRuleLookup, error) {
	if !hasTrustedConnectorRouting(ext) {
		return publicReg, nil
	}
	var descriptors []protoreflect.ServiceDescriptor
	if hasWorkspace {
		descriptors = append(descriptors, workspacev1.File_memoh_workspace_v1_process_proto.Services().ByName("ProcessControlService"))
	}
	if hasAgentSession {
		descriptors = append(descriptors, agentsessionv1.File_memoh_agentsession_v1_mcp_proto.Services().ByName("McpService"))
	}
	if len(descriptors) == 0 {
		return publicReg, nil
	}
	delegated, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_CUSTOMER, descriptors...)
	if err != nil {
		return nil, fmt.Errorf("bootstrap: extract connector CLI catalog rules: %w", err)
	}
	return delegatedProcedureRuleLookup{primary: publicReg, delegated: delegated}, nil
}

func buildSiteCliCatalogResolver(
	publicReg procedureRuleLookup,
	features []string,
	mcpSvc mcppub.Service,
) func(context.Context, sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
	resolver := newCliCatalogResolver(cliCatalogDeps{
		publicReg: publicReg,
		features:  features,
		mcpSvc:    mcpSvc,
	})
	return resolver.resolve
}

func canAuthorizeProcedure(ctx context.Context, reg procedureRuleLookup, proc string) bool {
	if reg == nil {
		return false
	}
	rule, ok := reg.RuleForProcedure(proc)
	if !ok || rule.Plane != commonv1.Plane_PLANE_CUSTOMER {
		return false
	}
	switch rule.Auth {
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC:
		return true
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED:
		switch rule.Scope {
		case commonv1.AuthScope_AUTH_SCOPE_ACCOUNT:
			return authctx.AuthorizeAccount(ctx, rule.AllowMachine, rule.Permission) == nil
		case commonv1.AuthScope_AUTH_SCOPE_TENANT:
			return authctx.AuthorizeTenant(ctx, rule.AllowMachine, rule.Permission) == nil
		default:
			return false
		}
	default:
		return false
	}
}

func mcpCatalogActor(ac authctx.AuthContext) mcppub.Actor {
	var userID uuid.UUID
	if ac.IsUserPrincipal() {
		userID = ac.ActorID
	}
	return mcppub.Actor{
		TenantID:       ac.TenantID,
		UserID:         userID,
		CanWriteTenant: slices.Contains(ac.Permissions, sessionpub.PermProvidersWrite),
	}
}

func shouldQueryDynamicMCP(prefix []string) bool {
	return len(prefix) == 0 || prefix[0] == cliGroupTool
}

func isMountableMCPServerName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || !mountableMCPNameRE.MatchString(trimmed) {
		return false
	}
	return !reservedMCPServerNames[strings.ToLower(trimmed)]
}

func isNestedMCPServerName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || !mountableMCPNameRE.MatchString(trimmed) {
		return false
	}
	return !reservedNestedToolSubcommands[strings.ToLower(trimmed)]
}

// selectDynamicMCPServers mirrors execution-time case-insensitive name resolution:
// a personal server always shadows a tenant server of the same case-insensitive name,
// even when disabled, so disabled personal entries never project an unaddressable tenant server.
func selectDynamicMCPServers(servers []mcppub.Server, allowName func(string) bool) []mcppub.Server {
	winnerByKey := make(map[string]mcppub.Server, len(servers))
	for _, srv := range servers {
		if !allowName(srv.Name) {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(srv.Name))
		prev, exists := winnerByKey[key]
		if !exists || (prev.OwnerScope != mcppub.OwnerScopeUser && srv.OwnerScope == mcppub.OwnerScopeUser) {
			winnerByKey[key] = srv
		}
	}
	out := make([]mcppub.Server, 0, len(winnerByKey))
	for _, srv := range winnerByKey {
		if srv.Enabled {
			out = append(out, srv)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b mcppub.Server) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func findMountableMCPServer(servers []mcppub.Server, name string) (mcppub.Server, bool) {
	for _, srv := range servers {
		if strings.EqualFold(srv.Name, name) {
			return srv, true
		}
	}
	return mcppub.Server{}, false
}

func buildMCPServerCatalogEntries(servers []mcppub.Server, canCall bool) []sitepub.CliCatalogEntry {
	out := make([]sitepub.CliCatalogEntry, 0, len(servers))
	for _, srv := range servers {
		out = append(out, buildMCPServerEntry(srv, canCall))
	}
	return out
}

func buildMCPServerEntry(srv mcppub.Server, canCall bool) sitepub.CliCatalogEntry {
	summary := firstNonEmptyLine(srv.Description)
	if summary == "" {
		summary = "Dynamic MCP server"
	}
	detail := fmt.Sprintf(
		"Scope: %s\nTransport: %s\nStatus: %s\nCached tools: %d",
		srv.OwnerScope,
		srv.Transport,
		srv.Status,
		srv.ToolCount,
	)
	form := fmt.Sprintf("memoh tool %s --help", srv.Name)
	if canCall {
		form = fmt.Sprintf("memoh tool %s [<tool> [--args JSON | --file PATH]]", srv.Name)
	}
	return sitepub.CliCatalogEntry{
		Path:    []string{cliGroupTool, srv.Name},
		Group:   cliGroupTool,
		Kind:    sitepub.CliCommandKindMCPServer,
		Summary: summary,
		Forms:   []string{form},
		Detail:  detail,
	}
}

func buildTargetedMCPCatalogEntries(detail mcppub.ServerDetail, prefix []string, canCall bool) []sitepub.CliCatalogEntry {
	tools := slices.Clone(detail.Tools)
	slices.SortFunc(tools, func(a, b mcppub.Tool) int {
		return strings.Compare(a.Name, b.Name)
	})
	if len(prefix) >= 3 {
		if len(prefix) > 3 {
			return nil
		}
		targetTool := prefix[2]
		for _, tool := range tools {
			if tool.Name == targetTool {
				return []sitepub.CliCatalogEntry{buildMCPToolEntry(detail.Server.Name, tool, canCall)}
			}
		}
		return nil
	}
	entries := make([]sitepub.CliCatalogEntry, 0, len(tools)+1)
	entries = append(entries, buildMCPServerEntry(detail.Server, canCall))
	for _, tool := range tools {
		entries = append(entries, buildMCPToolEntry(detail.Server.Name, tool, canCall))
	}
	return entries
}

func buildMCPToolEntry(serverName string, tool mcppub.Tool, canCall bool) sitepub.CliCatalogEntry {
	summary := firstNonEmptyLine(tool.Description)
	if summary == "" {
		if canCall {
			summary = "Invoke MCP tool " + tool.Name
		} else {
			summary = "Inspect MCP tool " + tool.Name
		}
	}
	var detail strings.Builder
	if desc := strings.TrimSpace(tool.Description); desc != "" {
		detail.WriteString(desc)
	}
	if len(tool.InputSchema) > 0 {
		if detail.Len() > 0 {
			detail.WriteString("\n\n")
		}
		detail.WriteString("Input schema:\n")
		detail.Write(tool.InputSchema)
	}
	if len(tool.OutputSchema) > 0 {
		if detail.Len() > 0 {
			detail.WriteString("\n\n")
		}
		detail.WriteString("Output schema:\n")
		detail.Write(tool.OutputSchema)
	}
	form := fmt.Sprintf("memoh tool %s %s --help", serverName, tool.Name)
	if canCall {
		form = fmt.Sprintf("memoh tool %s %s [--args JSON | --file PATH]", serverName, tool.Name)
	}
	return sitepub.CliCatalogEntry{
		Path:    []string{cliGroupTool, serverName, tool.Name},
		Group:   cliGroupTool,
		Kind:    sitepub.CliCommandKindMCPTool,
		Summary: summary,
		Forms:   []string{form},
		Detail:  detail.String(),
	}
}

func firstNonEmptyLine(raw string) string {
	for line := range strings.SplitSeq(raw, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func projectSpecForSurface(spec cliCommandSpec, supportsV2 bool) cliCommandSpec {
	if !supportsV2 {
		return spec
	}
	if len(spec.formsV2) > 0 {
		spec.forms = spec.formsV2
	}
	if spec.group == cliGroupEnvironment {
		spec.group = cliGroupWorkspace
		spec.path = slices.Clone(spec.path)
		if len(spec.path) > 0 && spec.path[0] == cliGroupEnvironment {
			spec.path[0] = cliGroupWorkspace
		}
		forms := make([]string, len(spec.forms))
		for i, form := range spec.forms {
			forms[i] = strings.Replace(form, "memoh environment ", "memoh workspace ", 1)
		}
		spec.forms = forms
		spec.detail = strings.Replace(spec.detail, "(group alias: workspace)", "(group alias: environment)", 1)
	}
	return spec
}

func normalizeCliCatalogPath(path []string, supportsV2 bool) []string {
	if len(path) == 0 {
		return nil
	}
	out := slices.Clone(path)
	switch out[0] {
	case cliGroupWorkspace:
		if !supportsV2 {
			out[0] = cliGroupEnvironment
		}
	case cliGroupEnvironment:
		if supportsV2 {
			out[0] = cliGroupWorkspace
		}
	case "terminal":
		out[0] = cliGroupScript
	}
	if len(out) < 2 {
		return out
	}
	normalizeCliCatalogSubcommand(out)
	return out
}

func normalizeCliCatalogSubcommand(path []string) {
	switch path[0] {
	case cliGroupMCP:
		if path[1] == subCmdDelete || path[1] == "rm" {
			path[1] = subCmdRemove
		}
	case cliGroupEnvironment, cliGroupWorkspace:
		if path[1] == subCmdDelete {
			path[1] = subCmdRemove
		}
	case cliGroupTeam:
		switch path[1] {
		case "current":
			path[1] = subCmdGet
		case "set-member-role":
			path[1] = "member-role"
		case "remove-member":
			path[1] = "member-remove"
		}
	case cliGroupInbox:
		switch path[1] {
		case "unread-count":
			path[1] = "unread"
		case "set-prefs":
			path[1] = "prefs-set"
		case "reset-prefs":
			path[1] = "prefs-reset"
		}
	}
}

func matchesPathPrefix(candidate, prefix []string) bool {
	return len(candidate) >= len(prefix) && slices.Equal(candidate[:len(prefix)], prefix)
}

func buildCliCatalogSpecs() []cliCommandSpec {
	return slices.Concat(
		cliAgentSpecs,
		cliSessionSpecs,
		cliAskEventScheduleSpecs,
		cliProviderSpecs,
		cliACPSpecs,
		cliMCPSpecs,
		cliEnvironmentSpecs,
		cliScriptSpecs,
		cliToolSpecs,
		cliTeamSpecs,
		cliCredentialSpecs,
		cliInboxSpecs,
		cliSiteSpecs,
	)
}

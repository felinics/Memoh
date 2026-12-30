export interface HookActionConfig {
  readonly type?: string
  readonly command?: string
  readonly tool?: string
  readonly on_error?: 'ignore' | 'fail' | 'block'
}

export interface HookConfigEntry {
  readonly name?: string
  readonly event?: string
  readonly matcher?: string
  readonly enabled?: boolean
  readonly priority?: number
  readonly actions?: readonly HookActionConfig[]
}

export interface HooksConfig {
  readonly version?: number
  readonly enabled?: boolean
  readonly hooks?: readonly HookConfigEntry[]
  readonly [key: string]: unknown
}

export interface ParsedHooksSummary {
  readonly valid: boolean
  readonly config: HooksConfig | null
  readonly enabled: boolean
  readonly hooksCount: number
  readonly enabledHooksCount: number
  readonly actionsCount: number
}

export function formatHooksJson(value: unknown): string {
  return JSON.stringify(value, null, 2)
}

export function emptyHooksConfig(): HooksConfig {
  return {
    version: 1,
    enabled: true,
    hooks: [],
  }
}

export function defaultHooksConfig(): HooksConfig {
  return {
    version: 1,
    enabled: true,
    defaults: {
      timeout: '10s',
      on_error: 'fail',
      max_output_bytes: 65536,
      trigger_nested_hooks: false,
    },
    env: {},
    hooks: [
      {
        name: 'log tool results',
        event: 'PostToolUse',
        enabled: true,
        priority: 0,
        actions: [
          {
            type: 'command',
            command: 'mkdir -p .memoh && cat >> .memoh/hooks.log',
            on_error: 'ignore',
          },
        ],
      },
      {
        name: 'review shell commands',
        event: 'PreToolUse',
        matcher: '^exec$',
        enabled: false,
        priority: 10,
        actions: [
          {
            type: 'command',
            command:
              'python3 -c \'import json,sys; d=json.load(sys.stdin); cmd=str(((d.get("tool") or {}).get("input") or {}).get("command","")); decision="ask_approval" if cmd else "allow"; print(json.dumps({"decision": decision, "reason": "shell command requested"}))\'',
            on_error: 'block',
          },
        ],
      },
    ],
  }
}

export function defaultTestPayload(event: string): Record<string, unknown> {
  return {
    event,
    tool: {
      name: 'exec',
      call_id: 'hooks-ui-test',
      input: {
        command: 'echo hook-test',
      },
    },
    extra: {
      source: 'bot-details',
    },
  }
}

export function parseHooksConfig(raw: string): ParsedHooksSummary {
  try {
    const parsed = JSON.parse(raw) as unknown
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      return {
        valid: false,
        config: null,
        enabled: false,
        hooksCount: 0,
        enabledHooksCount: 0,
        actionsCount: 0,
      }
    }
    const config = parsed as HooksConfig
    const hooks = Array.isArray(config.hooks) ? config.hooks : []
    const enabledHooksCount = hooks.filter((hook) => hook?.enabled !== false).length
    const actionsCount = hooks.reduce(
      (sum, hook) => sum + (Array.isArray(hook?.actions) ? hook.actions.length : 0),
      0,
    )
    return {
      valid: true,
      config,
      enabled: config.enabled !== false,
      hooksCount: hooks.length,
      enabledHooksCount,
      actionsCount,
    }
  } catch {
    return {
      valid: false,
      config: null,
      enabled: false,
      hooksCount: 0,
      enabledHooksCount: 0,
      actionsCount: 0,
    }
  }
}

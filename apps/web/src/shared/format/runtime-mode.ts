import type { SessionRuntimeMode as RuntimeMode } from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'

// --- Runtime controls presentation (static Paraglide mapping) ---

function lookupRuntimeModeCopy(
  i18nKey: string | undefined,
  field: 'name' | 'description',
  m: Messages,
): string | undefined {
  if (!i18nKey) return undefined
  switch (i18nKey) {
    case 'runtime.claudeCode.modes.inherit':
      return field === 'name'
        ? m.runtime_claudeCode_modes_inherit_name()
        : m.runtime_claudeCode_modes_inherit_description()
    case 'runtime.claudeCode.modes.default':
      return field === 'name'
        ? m.runtime_claudeCode_modes_default_name()
        : m.runtime_claudeCode_modes_default_description()
    case 'runtime.claudeCode.modes.acceptEdits':
      return field === 'name'
        ? m.runtime_claudeCode_modes_acceptEdits_name()
        : m.runtime_claudeCode_modes_acceptEdits_description()
    case 'runtime.claudeCode.modes.auto':
      return field === 'name'
        ? m.runtime_claudeCode_modes_auto_name()
        : m.runtime_claudeCode_modes_auto_description()
    case 'runtime.claudeCode.modes.bypassPermissions':
      return field === 'name'
        ? m.runtime_claudeCode_modes_bypassPermissions_name()
        : m.runtime_claudeCode_modes_bypassPermissions_description()
    case 'runtime.codex.modes.strict':
      return field === 'name'
        ? m.runtime_codex_modes_strict_name()
        : m.runtime_codex_modes_strict_description()
    case 'runtime.codex.modes.policy':
      return field === 'name'
        ? m.runtime_codex_modes_policy_name()
        : m.runtime_codex_modes_policy_description()
    case 'runtime.codex.modes.yolo':
      return field === 'name'
        ? m.runtime_codex_modes_yolo_name()
        : m.runtime_codex_modes_yolo_description()
    case 'runtime.grokBuild.modes.ask':
      return field === 'name'
        ? m.runtime_grokBuild_modes_ask_name()
        : m.runtime_grokBuild_modes_ask_description()
    case 'runtime.grokBuild.modes.auto':
      return field === 'name'
        ? m.runtime_grokBuild_modes_auto_name()
        : m.runtime_grokBuild_modes_auto_description()
    case 'runtime.grokBuild.modes.alwaysApprove':
      return field === 'name'
        ? m.runtime_grokBuild_modes_alwaysApprove_name()
        : m.runtime_grokBuild_modes_alwaysApprove_description()
    case 'runtime.planModes.default':
      return field === 'name' ? m.runtime_planModes_default_name() : undefined
    case 'runtime.planModes.plan':
      return field === 'name' ? m.runtime_planModes_plan_name() : undefined
    default:
      return undefined
  }
}

export function localizeRuntimeMode(
  mode: RuntimeMode,
  m: Messages = getMessages(),
): RuntimeMode {
  return {
    ...mode,
    name: mode.name || lookupRuntimeModeCopy(mode.i18n_key, 'name', m) || mode.id || '',
    description: mode.description || lookupRuntimeModeCopy(mode.i18n_key, 'description', m) || '',
  }
}

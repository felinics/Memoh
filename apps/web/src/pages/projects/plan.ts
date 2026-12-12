import type { BotsBot, ProjectsAssignment, ProjectsPlan, ProjectsProposal } from '@memohai/sdk'
import type { ProjectPreset } from '@/store/project-drafts'
import { hasBotPermission } from '@/utils/bot-permissions'
import { randomUUID } from '@/utils/uuid'

export const MAX_TASKS = 6

export type Computer = BotsBot & { id: string }

export function readyComputers(bots: BotsBot[]): Computer[] {
  return bots.filter((bot): bot is Computer => Boolean(bot.id && bot.is_active && bot.status === 'ready'
    && hasBotPermission(bot.current_user_permissions, 'chat')
    && hasBotPermission(bot.current_user_permissions, 'workspace_write')
    && hasBotPermission(bot.current_user_permissions, 'workspace_exec')))
}

export function botLabel(bot: BotsBot) {
  return bot.display_name || bot.name || bot.id || ''
}

export function validOutputName(filename: string) {
  return /^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}$/.test(filename)
    && !filename.endsWith('.') && !/^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\.|$)/i.test(filename)
}

export function freshPlan(
  preset: ProjectPreset,
  computers: Computer[],
  t: (key: string) => string,
): ProjectsPlan {
  const includeThird = computers.length >= 3
  const base = `projects.templates.${preset}`
  function task(index: number, kind: string, filename: string): ProjectsAssignment {
    return {
      bot_id: computers[index]?.id ?? '',
      title: t(`${base}.${kind}.title`),
      instruction: t(`${base}.${kind}.instruction`),
      filename,
    }
  }
  const tasks: ProjectsAssignment[] = []
  if (preset === 'web') {
    tasks.push(task(0, includeThird ? 'markup' : 'page', 'index.html'), task(1, 'logic', 'app.js'))
    if (includeThird) tasks.push(task(2, 'style', 'style.css'))
  } else if (preset === 'module') {
    tasks.push(task(0, 'code', 'index.mjs'), task(1, 'tests', 'index.test.mjs'))
    if (includeThird) tasks.push(task(2, 'docs', 'README.md'))
  } else if (preset === 'patch') {
    tasks.push(task(0, 'code', '01-source.patch'), task(1, 'tests', '02-tests.patch'))
    if (includeThird) tasks.push(task(2, 'docs', '03-docs.patch'))
    for (const item of tasks) item.instruction += ' ' + t('projects.templates.patch.check')
  } else {
    tasks.push(task(0, 'build', 'main.py'), task(1, 'check', 'test_main.py'))
  }
  return {
    request_id: randomUUID(),
    title: preset === 'custom' ? '' : t(`${base}.title`),
    goal: preset === 'custom' || preset === 'patch' ? '' : t(`${base}.goal`),
    tasks,
  }
}

export function canAssign(tasks: ProjectsAssignment[], computers: Computer[]) {
  return tasks.length >= 2 && tasks.length <= MAX_TASKS
    && new Set(tasks.map(task => task.bot_id)).size === tasks.length
    && new Set(tasks.map(task => task.filename.toLowerCase())).size === tasks.length
    && tasks.every(task => computers.some(bot => bot.id === task.bot_id)
      && task.title.trim() && task.instruction.trim() && validOutputName(task.filename))
}

// Only a user action can change which machine runs a task. Model output is
// explicitly projected onto the three editable text fields.
export function applyProposal(tasks: ProjectsAssignment[], proposal: ProjectsProposal) {
  if (tasks.length !== proposal.tasks.length) return tasks
  return tasks.map((task, i) => {
    const { title, instruction, filename } = proposal.tasks[i]!
    return { ...task, title, instruction, filename }
  })
}

// When every computer already has a task, choosing a peer swaps machines.
// An agent belongs to its computer, so it must travel with the computer.
export function assignComputer(tasks: ProjectsAssignment[], index: number, next: ProjectsAssignment) {
  const previous = tasks[index]
  const other = tasks.find(item => item.bot_id === next.bot_id)
  if (previous && other && other !== previous) {
    other.bot_id = previous.bot_id
    other.bot_agent_id = previous.bot_agent_id
  }
  tasks.splice(index, 1, next)
}

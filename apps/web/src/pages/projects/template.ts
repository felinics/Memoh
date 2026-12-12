import { z } from 'zod'
import type { ProjectsPlan, ProjectsProject } from '@memohai/sdk'
import { randomUUID } from '@/utils/uuid'
import { MAX_TASKS, validOutputName, type Computer } from './plan'

const text = (max: number) => z.string().trim().min(1).max(max).refine(value => !value.includes('\0'))
const task = z.object({
  filename: z.string().trim().refine(validOutputName),
  title: text(80),
  instruction: text(4000),
}).strict()

const schema = z.object({
  format: z.literal('memoh.project/v1'),
  title: text(100),
  goal: text(8000),
  tasks: z.array(task).min(2).max(MAX_TASKS),
}).strict().refine(({ tasks }) => new Set(tasks.map(item => item.filename.toLowerCase())).size === tasks.length)

export type ProjectTemplate = z.infer<typeof schema>
const maxBytes = 256 * 1024

// A portable brief never carries machine or agent selections, session history,
// file contents or execution options. Project text itself can still be private.
export function toTemplate(source: ProjectsPlan | ProjectsProject): ProjectTemplate {
  return {
    format: 'memoh.project/v1',
    title: source.title,
    goal: source.goal,
    tasks: source.tasks.map(({ filename, title, instruction }) => ({ filename, title, instruction })),
  }
}

export async function readTemplate(file: Pick<File, 'size' | 'text'>) {
  if (!file.size || file.size > maxBytes) throw new Error('Invalid project template size')
  return schema.parse(JSON.parse(await file.text()))
}

export function templateDraft(template: ProjectTemplate, computers: Computer[]): ProjectsPlan {
  return {
    request_id: randomUUID(),
    title: template.title,
    goal: template.goal,
    tasks: template.tasks.map((item, index) => ({ ...item, bot_id: computers[index]?.id ?? '' })),
  }
}

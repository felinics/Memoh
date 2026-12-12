import type { ProjectsOutput, ProjectsTask } from '@memohai/sdk'
import { validOutputName } from './plan'

export type ReviewedFile = ProjectsOutput & { content: string, sha256: string }

export interface DeliveryDestination {
  name: string
  sessionId: string
  botId: string
}

// If a new turn starts in chat, an older snapshot is no longer evidence for
// the current assignment. Never replace a failed read with a previous file.
export function currentOutputs(tasks: ProjectsTask[], outputs: ProjectsOutput[], approved?: ReadonlySet<string>) {
  return tasks.flatMap((task) => {
    const file = outputs.find(entry => entry.filename === task.filename && entry.run_id === task.run_id)
    if (task.state !== 'completed' || !file) return []
    const candidate = replyFile(file)
    return [candidate && approved?.has(replyKey(candidate)) ? candidate : file]
  })
}

// Only approval for this exact run and text can promote a suggested block.
// The reply field stays on the reviewed file so its origin remains visible.
export function replyFile(file: ProjectsOutput): ReviewedFile | undefined {
  if (file.error_code !== 'workspace_file.not_found' || !file.reply) return
  const candidate = { ...file, ...file.reply, error_code: undefined }
  return hasFile(candidate) ? candidate : undefined
}

export function replyKey(file: ReviewedFile) {
  return [file.filename, file.run_id, file.sha256].join(':')
}

export function hasFile(file: ProjectsOutput): file is ReviewedFile {
  return !file.error_code && !!file.content && !!file.sha256 && file.size > 0 && validOutputName(file.filename)
}

export async function bundle(files: readonly Pick<ReviewedFile, 'filename' | 'content'>[]) {
  const { default: JSZip } = await import('jszip')
  const zip = new JSZip()
  for (const file of files) {
    zip.file(file.filename, file.content)
  }
  return zip.generateAsync({ type: 'blob' })
}

export function download(blob: Blob, name: string) {
  const url = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.download = name
  anchor.click()
  window.setTimeout(() => URL.revokeObjectURL(url), 0)
}

// Match the server's fixed file-set contract. No file name becomes shell text.
export function supportsNodeTests(files: readonly Pick<ProjectsOutput, 'filename'>[]) {
  const names = new Set(files.map(file => file.filename))
  return names.size === files.length && names.has('index.mjs') && names.has('index.test.mjs')
    && files.every(file => /\.(mjs|md|txt)$/.test(file.filename))
}

export function fileIssue(file: ProjectsOutput | undefined) {
  if (!file || hasFile(file)) return ''
  return file.error_code === 'workspace_file.not_found' ? 'missingFile' : 'fileBlocked'
}

export interface ReviewMark {
  run: string
  hash: string
  unchanged: boolean
}

// A second reply can leave the previous output untouched. Retain hashes only
// for this open board. Recollecting the same run should keep the warning.
export function recordCollection(marks: Map<string, ReviewMark>, files: ProjectsOutput[]) {
  for (const file of files) {
    if (!hasFile(file)) continue
    const last = marks.get(file.filename)
    const unchanged = last?.hash === file.sha256 && (last.run !== file.run_id || last.unchanged)
    marks.set(file.filename, { run: file.run_id, hash: file.sha256, unchanged })
  }
}

export function fileSetKey(files: ReviewedFile[]) {
  return files.map(file => (file.reply ? 'reply:' : 'file:') + replyKey(file)).join('|')
}

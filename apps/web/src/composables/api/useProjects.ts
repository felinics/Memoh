import { useMutation, useQuery, useQueryCache } from '@pinia/colada'
import {
  getProjects,
  getProjectsByProjectId,
  patchProjectsByProjectId,
  postProjects,
  postProjectsPlan,
  postProjectsByProjectIdAssemble,
  postProjectsByProjectIdCollect,
  postProjectsByProjectIdTasksBySessionIdRun,
  postProjectsByProjectIdTasksBySessionIdStop,
  type ProjectsPlan,
  type ProjectsBrief,
  type HandlersAssembleProjectRequest,
  type ProjectsProject,
} from '@memohai/sdk'
import { isActive } from '@/utils/project-run'
import { useVisiblePoll } from '@/composables/useVisiblePoll'

// One prefix for the privacy exclusion, pagination and cache invalidations.
const lists = ['parallel-projects', 'list'] as const
const detail = (id: string) => ['parallel-projects', 'detail', id] as const

export function usePlanProposal() {
  return useMutation({
    mutation: async (body: ProjectsBrief) => (await postProjectsPlan({ body, throwOnError: true })).data,
  })
}

export function useProjectAssembly(id: string) {
  return useMutation({
    mutation: async (body: HandlersAssembleProjectRequest) => (await postProjectsByProjectIdAssemble({
      path: { project_id: id }, body, throwOnError: true,
    })).data,
  })
}

export function useProjectList(archived: () => boolean, before: () => string) {
  return useQuery({
    key: () => [...lists, archived(), before()],
    query: async ({ signal }) => (await getProjects({
      query: { archived: archived(), before: before() || undefined },
      signal,
      throwOnError: true,
    })).data,
    staleTime: 0,
  })
}

export function useStartProject() {
  const cache = useQueryCache()
  return useMutation({
    mutation: async (body: ProjectsPlan) => (await postProjects({ body, throwOnError: true })).data,
    onSuccess: (project) => {
      cache.setQueryData<ProjectsProject>(detail(project.id), project)
    },
    onSettled: () => cache.invalidateQueries({ key: lists }),
  })
}

export function useProject(id: string) {
  const query = useQuery({
    key: detail(id),
    query: async ({ signal }) => (await getProjectsByProjectId({
      path: { project_id: id }, signal, throwOnError: true,
    })).data,
    staleTime: 0,
  })
  // A turn can also start from the ordinary chat on another device.
  // Slow down once idle, never poll a hidden or unmounted board.
  const busy = () => query.data.value?.tasks.some(task => isActive(task.state)) ?? false
  useVisiblePoll(() => query.refetch(), 2000, { enabled: busy, immediateOnResume: true })
  useVisiblePoll(() => query.refetch(), 15000, { enabled: () => !busy(), immediateOnResume: true })
  return query
}

type TaskAction =
  | { action: 'run', sessionId: string, runId: string, revision: string }
  | { action: 'stop', sessionId: string, runId: string }

export function useProjectActions(id: string) {
  const cache = useQueryCache()
  const path = { project_id: id }
  const invalidate = () => cache.invalidateQueries({ key: detail(id) })
  const control = useMutation({
    mutation: async (command: TaskAction) => {
      const target = { ...path, session_id: command.sessionId }
      if (command.action === 'run') {
        await postProjectsByProjectIdTasksBySessionIdRun({
          path: target, body: { expected_run_id: command.runId, revision: command.revision }, throwOnError: true,
        })
      } else {
        await postProjectsByProjectIdTasksBySessionIdStop({
          path: target, body: { run_id: command.runId }, throwOnError: true,
        })
      }
    },
    onSettled: invalidate,
  })
  const archive = useMutation({
    mutation: async (archived: boolean) => {
      await patchProjectsByProjectId({ path, body: { archived }, throwOnError: true })
    },
    onSettled: () => Promise.all([invalidate(), cache.invalidateQueries({ key: lists })]),
  })
  const collect = useMutation({
    mutation: async () => (await postProjectsByProjectIdCollect({ path, throwOnError: true })).data.files,
    onSettled: invalidate,
  })
  return { control, archive, collect }
}

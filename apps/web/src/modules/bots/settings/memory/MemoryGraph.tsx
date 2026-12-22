import {
  Badge,
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  IconButton,
  PanePlaceholder,
  SettingsSection,
  TargetScope,
} from '@memohai/ui'
import { Maximize2, X } from 'lucide-react'
import { useState } from 'react'
import { useBotMemoryGraphQuery } from '@/data'
import { DataChart, type ChartClickParams } from '@/embeds/charts'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import type { GraphNodeSelection } from './memory-helpers'
import {
  buildGraphNodeSelection,
  buildMemoryGraphOption,
  selectVisibleGraphEdges,
  toGraphEdgeCandidates,
  truncateLabel,
  type GraphEdgeLike,
  type GraphNodeLike,
  type GraphNodeWithId,
} from './memory-graph-helpers'

export interface MemoryGraphProps {
  readonly botId: string
  readonly teamId?: string
  readonly selectedNode: GraphNodeSelection | null
  readonly onSelectNode: (node: GraphNodeSelection | null) => void
}

export function MemoryGraph({ botId, teamId, selectedNode, onSelectNode }: MemoryGraphProps) {
  const m = useMessages()
  const [expanded, setExpanded] = useState(false)
  const graphQuery = useBotMemoryGraphQuery(botId, { teamId })

  const rawNodes: readonly GraphNodeLike[] = graphQuery.data?.nodes ?? []
  const rawEdges: readonly GraphEdgeLike[] = graphQuery.data?.edges ?? []

  const nodes: GraphNodeWithId[] = rawNodes.filter(
    (node): node is GraphNodeWithId => typeof node.id === 'string' && node.id.length > 0,
  )
  const nodeById = new Map<string, GraphNodeWithId>(nodes.map((node) => [node.id, node]))
  const visibleEdges = selectVisibleGraphEdges(toGraphEdgeCandidates(rawEdges))

  const selectedNodeId = selectedNode?.id ?? null

  function handleChartClick(params: ChartClickParams) {
    const dataRecord = params.data as { readonly id?: unknown } | undefined
    const clickedId =
      typeof dataRecord?.id === 'string'
        ? dataRecord.id
        : typeof params.name === 'string'
          ? params.name
          : ''
    if (!clickedId) return

    const clickedNode = nodeById.get(clickedId)
    if (!clickedNode) return

    if (selectedNodeId === clickedNode.id) {
      onSelectNode(null)
    } else {
      onSelectNode(buildGraphNodeSelection(clickedNode))
    }
  }

  const hasGraph = nodes.length > 0

  return (
    <TargetScope prefix="bot.memory">
      <SettingsSection
        title={
          graphQuery.data
            ? `${m.memory_graphNodes({ count: nodes.length })}, ${m.memory_graphEdges({ count: visibleEdges.length })}`
            : m.memory_graphTitle()
        }
        className="!mt-1 [&>div:first-child]:mb-1.5 [&>div:first-child]:px-0 [&_h3]:text-[12px] [&_h3]:font-normal [&_h3]:text-ink-3 [&_h3]:tabular-nums"
        target="graph"
        copyLinkLabel={m.v15_workspace_copyLink()}
        copiedLabel={m.v15_workspace_copied()}
        action={
          <div className="flex shrink-0 items-center gap-2">
            {hasGraph && (
              <IconButton label={m.common_expand()} size="xs" quiet onClick={() => setExpanded(true)}>
                <Maximize2 size={13} strokeWidth={1.7} aria-hidden="true" />
              </IconButton>
            )}
          </div>
        }
      >
        <div className="relative h-[260px] w-full">
          {graphQuery.isLoading ? (
            <PanePlaceholder loading>{m.common_loading()}</PanePlaceholder>
          ) : graphQuery.isError ? (
            <div className="flex h-full items-center justify-center p-4">
              <CalloutBanner
                tone="danger"
                className="w-full"
                title={m.common_loadFailed()}
                description={
                  formatLocalizedApiError(graphQuery.error, m.common_loadFailed(), { m }).message
                }
                details={<ErrorCorrelation error={graphQuery.error} compact />}
                action={
                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() => {
                      void graphQuery.refetch()
                    }}
                  >
                    {m.common_retry()}
                  </Button>
                }
              />
            </div>
          ) : hasGraph ? (
            <DataChart
              height={260}
              notMerge={false}
              option={(theme) =>
                buildMemoryGraphOption({
                  theme,
                  nodes,
                  edges: visibleEdges,
                  selectedNodeId,
                  compact: true,
                })
              }
              onChartClick={handleChartClick}
            />
          ) : (
            <PanePlaceholder>{m.memory_graphEmpty()}</PanePlaceholder>
          )}
        </div>
      </SettingsSection>

      <Dialog open={expanded} onOpenChange={setExpanded}>
        <DialogContent size="3xl" showClose>
          <DialogHeader>
            <div className="flex flex-wrap items-center gap-2.5 pr-8">
              <DialogTitle>{m.memory_graphTitle()}</DialogTitle>
              <div className="flex items-center gap-x-2 text-[12px] text-ink-3 tabular-nums">
                <span>{m.memory_graphNodes({ count: nodes.length })}</span>
                <span>{m.memory_graphEdges({ count: visibleEdges.length })}</span>
              </div>
              {selectedNode && (
                <Badge variant="accent" size="sm" className="max-w-xs gap-1">
                  <span className="truncate">{truncateLabel(selectedNode.caption, 32)}</span>
                  <button
                    type="button"
                    aria-label={m.common_clear()}
                    onClick={() => onSelectNode(null)}
                    className="ml-0.5 inline-flex items-center rounded-full hover:opacity-80"
                  >
                    <X size={11} strokeWidth={2} aria-hidden="true" />
                  </button>
                </Badge>
              )}
            </div>
          </DialogHeader>

          <DialogBody>
            <div className="h-[min(68vh,560px)] w-full overflow-hidden rounded-xl border border-line bg-surface">
              {hasGraph ? (
                <DataChart
                  height="100%"
                  notMerge={false}
                  option={(theme) =>
                    buildMemoryGraphOption({
                      theme,
                      nodes,
                      edges: visibleEdges,
                      selectedNodeId,
                      compact: false,
                    })
                  }
                  onChartClick={handleChartClick}
                />
              ) : (
                <PanePlaceholder>{m.memory_graphEmpty()}</PanePlaceholder>
              )}
            </div>
          </DialogBody>
        </DialogContent>
      </Dialog>
    </TargetScope>
  )
}

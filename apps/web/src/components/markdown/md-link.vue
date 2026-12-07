<script setup lang="ts">
import { computed, provide, reactive, useAttrs, type Component } from 'vue'
import { useI18n } from 'vue-i18n'
import {
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuTrigger,
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
  toast,
  useClipboard,
} from '@felinic/ui'
import { Copy, Download, File, FileText, Globe } from 'lucide-vue-next'
import {
  EmphasisNode,
  getCustomNodeComponents,
  HtmlInlineNode,
  ImageNode,
  InlineCodeNode,
  LinkNode,
  StrikethroughNode,
  StrongNode,
  TextNode,
  type LinkNodeProps,
} from 'markstream-vue'
import { useSiteIcon } from '@/composables/useSiteIcon'
import { useWorkspaceLink } from '@/composables/useWorkspaceLink'
import { useWorkspaceTabsStore } from '@/store/workspace-tabs'
import { classifyWorkspaceLink, type WorkspaceLink } from '@/utils/workspace-link'
import { siteIconOrigin } from '@/utils/site-icon'

// Keep markstream's rich inline text, URL sanitization and streaming
// behavior. The leading icon sits over the anchor's padding so it shares the
// same click target without replacing the renderer or adding a second link.
defineOptions({ inheritAttrs: false })

const props = defineProps<{
  node: LinkNodeProps['node']
  indexKey: LinkNodeProps['indexKey']
  customId?: LinkNodeProps['customId']
}>()

// The shared Memoh tooltip owns link hints. markstream's injected
// `markstreamShowTooltips` overrides LinkNode's own prop, so disabling its
// popover has to go through the same key. With the popover off, LinkNode puts
// the URL in a native title instead (attrs cannot override it); remove it, or
// it shows a second, delayed hint.
provide('markstreamShowTooltips', computed(() => false))
function removeNativeTitle(element: HTMLElement) {
  element.removeAttribute('title')
}
const vWithoutNativeTitle = { mounted: removeNativeTitle, updated: removeNativeTitle }

const attrs = useAttrs()
const { t } = useI18n()
const { copyText } = useClipboard()
const tabs = useWorkspaceTabsStore()
const openWorkspaceLink = useWorkspaceLink()
// Destinations Memoh routes itself carry an icon; in-page and mail links keep
// the plain link look.
const LINK_ICONS: Partial<Record<WorkspaceLink['kind'], Component>> = { file: FileText, browser: Globe, external: Globe }

const link = computed(() => props.node.loading ? null : classifyWorkspaceLink(props.node.href, props.node.text))
const filePath = computed(() => link.value?.kind === 'file' ? link.value.path : null)
const icon = computed(() => link.value ? LINK_ICONS[link.value.kind] : undefined)

function handleOpenFile() {
  if (!filePath.value) return
  if (!tabs.openFile(filePath.value)) toast.error(t('chat.workspaceLinkUnavailable'))
}

function handleDownloadFile() {
  if (!filePath.value) return
  if (!tabs.downloadFile(filePath.value)) toast.error(t('chat.workspaceLinkUnavailable'))
}

async function handleCopyFilePath() {
  if (!filePath.value) return
  if (await copyText(filePath.value)) {
    toast.success(t('common.copied'))
  } else {
    toast.error(t('common.copyFailed'))
  }
}
// A link Memoh cannot open renders as its label, so nothing on the page looks
// clickable without being able to open. Streaming links stay with LinkNode,
// which owns their loading state until the destination is complete.
const unopenable = computed(() => !props.node.loading && !link.value)
// The label keeps its inline formatting (code, emphasis) without the anchor.
// markstream does not export the child renderer LinkNode uses, so this is the
// same component table, including the surface's overrides for `customId`.
const labelComponents = computed<Record<string, Component | undefined>>(() => ({
  text: TextNode,
  strong: StrongNode,
  strikethrough: StrikethroughNode,
  emphasis: EmphasisNode,
  image: ImageNode,
  html_inline: HtmlInlineNode,
  inline_code: InlineCodeNode,
  ...getCustomNodeComponents(props.customId),
}))
const favicon = reactive(useSiteIcon(() => link.value?.kind === 'external' ? siteIconOrigin(props.node.href) : null))
</script>

<template>
  <TooltipProvider :delay-duration="0">
    <Tooltip
      :delay-duration="0"
      :disabled="node.loading"
    >
      <ContextMenu>
        <ContextMenuTrigger
          as-child
          :disabled="!filePath"
        >
          <TooltipTrigger as-child>
            <span v-if="unopenable">
              <template
                v-for="(child, index) in node.children"
                :key="index"
              >
                <component
                  :is="labelComponents[child.type]"
                  v-if="labelComponents[child.type]"
                  :node="child"
                  :custom-id="customId"
                  :index-key="`${indexKey}-label-${index}`"
                />
                <template v-else>{{ child.raw }}</template>
              </template>
            </span>
            <span
              v-else
              class="relative inline-flex align-baseline text-primary"
              :class="{ 'mx-1': icon }"
              @click.capture="openWorkspaceLink($event, props.node.href)"
              @auxclick.capture="openWorkspaceLink($event, props.node.href)"
            >
              <component
                :is="icon"
                v-if="icon && !favicon.ready"
                class="pointer-events-none absolute left-0 top-1/2 size-4 -translate-y-1/2"
                aria-hidden="true"
              />
              <span
                v-if="favicon.mask"
                class="pointer-events-none absolute left-0 top-1/2 size-4 -translate-y-1/2 bg-current mask-contain mask-center mask-no-repeat"
                :style="{ maskImage: `url(${favicon.mask})` }"
                aria-hidden="true"
              />
              <img
                v-else-if="favicon.usable"
                :key="favicon.src"
                :src="favicon.src"
                :style="{ colorScheme: favicon.colorScheme }"
                alt=""
                aria-hidden="true"
                referrerpolicy="no-referrer"
                loading="lazy"
                class="pointer-events-none absolute left-0 top-1/2 size-4 -translate-y-1/2 object-contain"
                :class="{ invisible: !favicon.ready }"
                @load="favicon.onLoad"
                @error="favicon.onError"
              >
              <LinkNode
                v-without-native-title
                :node="node"
                :index-key="indexKey"
                :custom-id="customId"
                v-bind="attrs"
                :class="{ 'pl-4.5': icon }"
                :target="link?.kind === 'external' ? '_blank' : undefined"
              />
            </span>
          </TooltipTrigger>
        </ContextMenuTrigger>
        <ContextMenuContent v-if="filePath">
          <ContextMenuItem @select="handleOpenFile">
            <File class="mr-2 size-3.5" />
            {{ t('common.open') }}
          </ContextMenuItem>
          <ContextMenuItem @select="handleDownloadFile">
            <Download class="mr-2 size-3.5" />
            {{ t('bots.files.download') }}
          </ContextMenuItem>
          <ContextMenuItem @select="handleCopyFilePath">
            <Copy class="mr-2 size-3.5" />
            {{ t('chat.tabMenu.copyFilePath') }}
          </ContextMenuItem>
        </ContextMenuContent>
      </ContextMenu>
      <TooltipContent>{{ node.title || node.href }}</TooltipContent>
    </Tooltip>
  </TooltipProvider>
</template>

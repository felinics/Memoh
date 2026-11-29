<template>
  <div
    v-if="!renderFailed && ((hasRenderableRoot && compiledSpec) || streaming)"
    data-generative-ui
    :data-streaming="streaming ? 'true' : undefined"
    class="relative not-prose my-3 w-full"
  >
    <!-- Smooth height-animated streaming status line above the surface; never shown on historical mounts -->
    <div
      v-if="statusMounted"
      data-generative-ui-status
      :data-expanded="statusExpanded ? 'true' : 'false'"
      role="status"
      aria-live="polite"
      class="grid transition-[grid-template-rows] duration-300 ease-[cubic-bezier(0.32,0.72,0,1)] motion-reduce:transition-none"
      :class="statusExpanded ? 'grid-rows-[1fr]' : 'grid-rows-[0fr]'"
      @transitionend="handleStatusTransitionEnd"
    >
      <div class="min-h-0 overflow-hidden">
        <div
          class="flex items-center pb-2 text-label text-cop-title select-none transition-[opacity,translate] duration-200 ease-out motion-reduce:transition-none"
          :class="statusExpanded ? 'opacity-100 translate-y-0' : 'opacity-0 -translate-y-0.5'"
        >
          <span class="inline-block whitespace-nowrap tool-shimmer-text">
            {{ t('chat.process.generatingUi') }}
          </span>
        </div>
      </div>
    </div>

    <AutoHeight>
      <div class="px-0.5 -mx-0.5 py-0.5">
        <JSONUIProvider
          v-if="hasRenderableRoot && compiledSpec"
          :registry="registry"
          :store="stateStore"
          :handlers="actionHandlers"
          :directives="generativeUiDirectives"
        >
          <Renderer
            :spec="compiledSpec"
            :registry="registry"
            :loading="streaming"
          />
        </JSONUIProvider>

        <!-- Pre-root placeholder before the first root element arrives -->
        <div
          v-else
          data-generative-ui-skeleton
          class="space-y-2.5 py-1"
        >
          <Skeleton class="h-3.5 w-28 rounded-sm" />
          <Skeleton class="h-7 w-44 rounded-md" />
          <Skeleton class="h-12 w-full rounded-xl" />
        </div>
      </div>
    </AutoHeight>
  </div>

  <!-- Fallback: preserve raw block as an ordinary code fence if no valid UI root compiled or rendering failed -->
  <ChatCodeBlock
    v-else-if="code.trim()"
    :node="fallbackNode"
  />
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onErrorCaptured, onMounted, ref, shallowRef, watch } from 'vue'
import { type Spec } from '@json-render/core'
import { JSONUIProvider, Renderer } from '@json-render/vue'
import { AutoHeight, Skeleton, toast, useClipboard } from '@felinic/ui'
import { useI18n } from 'vue-i18n'
import { canOpenDesktopExternalUrl, openDesktopExternalUrl } from '@/lib/external-url'
import { prefersReducedMotion } from '@/lib/runtime-env'
import { useChatInlinePromptReady, useChatInlinePromptSender } from '@/pages/home/composables/useChatViewContext'
import ChatCodeBlock from '@/pages/home/components/chat-code-block.vue'
import { createGenerativeUiRegistry, resolveSafeExternalUrl } from './registry'
import { createSafeStateStore, generativeUiDirectives, IncrementalSpecCompiler } from './spec-stream'

const props = withDefaults(defineProps<{
  code: string
  streaming?: boolean
}>(), {
  streaming: false,
})

const { t } = useI18n()
const { copyText } = useClipboard()
const canSendInlinePrompt = useChatInlinePromptReady()
const sendInlinePrompt = useChatInlinePromptSender()

const stateStore = createSafeStateStore({})
const compiler = new IncrementalSpecCompiler(stateStore)
const compiledSpec = shallowRef<Spec | null>(null)
const hasRenderableRoot = shallowRef(false)
const renderFailed = ref(false)
const localPromptInFlight = ref(false)

onErrorCaptured(() => {
  renderFailed.value = true
  return false
})

const statusMounted = ref(Boolean(props.streaming))
const statusExpanded = ref(false)
let statusFrame1: number | null = null
let statusFrame2: number | null = null
let statusUnmountTimer: ReturnType<typeof setTimeout> | null = null

function clearStatusTimers() {
  if (statusFrame1 !== null) {
    cancelAnimationFrame(statusFrame1)
    statusFrame1 = null
  }
  if (statusFrame2 !== null) {
    cancelAnimationFrame(statusFrame2)
    statusFrame2 = null
  }
  if (statusUnmountTimer !== null) {
    clearTimeout(statusUnmountTimer)
    statusUnmountTimer = null
  }
}

function expandStatusLine() {
  clearStatusTimers()
  statusMounted.value = true
  if (prefersReducedMotion()) {
    statusExpanded.value = true
    return
  }
  // Paint one collapsed 0fr frame first so initial streaming mount animates open smoothly.
  statusFrame1 = requestAnimationFrame(() => {
    statusFrame1 = null
    statusFrame2 = requestAnimationFrame(() => {
      statusFrame2 = null
      if (props.streaming) statusExpanded.value = true
    })
  })
}

function collapseStatusLine() {
  clearStatusTimers()
  statusExpanded.value = false
  if (prefersReducedMotion()) {
    statusMounted.value = false
    return
  }
  // Fallback unmount in case background-tab throttling skips transitionend.
  statusUnmountTimer = setTimeout(() => {
    statusUnmountTimer = null
    if (!statusExpanded.value) statusMounted.value = false
  }, 360)
}

function handleStatusTransitionEnd(event: TransitionEvent) {
  if (event.target !== event.currentTarget) return
  if (event.propertyName !== 'grid-template-rows') return
  if (!statusExpanded.value) {
    clearStatusTimers()
    statusMounted.value = false
  }
}

onMounted(() => {
  if (props.streaming) expandStatusLine()
})

onBeforeUnmount(() => {
  clearStatusTimers()
})

watch(
  () => props.streaming,
  (isStreaming) => {
    if (isStreaming) expandStatusLine()
    else collapseStatusLine()
  },
)

const { registry, handlers } = createGenerativeUiRegistry({
  onSendPrompt: async (prompt: string) => {
    const trimmed = prompt.trim()
    if (!trimmed || trimmed.startsWith('/')) return
    if (localPromptInFlight.value || !canSendInlinePrompt.value || Boolean(props.streaming)) return
    localPromptInFlight.value = true
    try {
      await sendInlinePrompt(trimmed)
    }
    finally {
      localPromptInFlight.value = false
    }
  },
  onCopyText: async (text: string) => {
    const ok = await copyText(text)
    if (!ok) {
      toast.error(t('common.copyFailed'))
      return
    }
    toast.success(t('common.copied'))
  },
  onOpenUrl: async (url: string) => {
    const safeUrl = resolveSafeExternalUrl(url)
    if (!safeUrl) return
    if (canOpenDesktopExternalUrl()) {
      await openDesktopExternalUrl(safeUrl)
      return
    }
    window.open(safeUrl, '_blank', 'noopener,noreferrer')
  },
  isSendingDisabled: () =>
    localPromptInFlight.value || !canSendInlinePrompt.value || Boolean(props.streaming),
})

const actionHandlers = computed(() =>
  handlers(
    () => (updater) => {
      stateStore.update(updater(stateStore.getSnapshot()))
    },
    () => stateStore.getSnapshot(),
  ),
)

const fallbackNode = computed(() => ({
  type: 'code_block',
  language: 'json',
  code: props.code,
}))

let lastWatchedCode = ''
let wasStreaming = Boolean(props.streaming)

watch(
  () => [props.code, props.streaming] as const,
  ([rawCode, isStreaming]) => {
    const streamingNow = Boolean(isStreaming)
    if (
      renderFailed.value
      && (!rawCode.startsWith(lastWatchedCode) || (wasStreaming && !streamingNow))
    ) {
      renderFailed.value = false
    }
    lastWatchedCode = rawCode
    wasStreaming = streamingNow

    const snapshot = compiler.update(rawCode, streamingNow)
    compiledSpec.value = snapshot.spec
    hasRenderableRoot.value = snapshot.hasRenderableRoot
  },
  { immediate: true },
)
</script>

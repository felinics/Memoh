<template>
  <ChatGenerativeUiBlock
    v-if="isSpecBlock"
    :code="code"
    :streaming="Boolean(node.loading)"
  />
  <ChatCodeBlock
    v-else
    :node="node"
  />
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent } from 'vue'
import ChatCodeBlock from './chat-code-block.vue'

// Lazy-load the Generative UI runtime (and ECharts) only when a conversation
// actually renders a ```spec block so ordinary text chats pay zero bundle cost.
const ChatGenerativeUiBlock = defineAsyncComponent(
  () => import('@/components/generative-ui/chat-generative-ui-block.vue'),
)

interface CodeFenceNode {
  type: string
  language?: string
  code?: string
  raw?: string
  loading?: boolean
}

const props = defineProps<{ node: CodeFenceNode }>()

const language = computed(() => (props.node.language ?? '').trim().toLowerCase())
const code = computed(() => props.node.code ?? props.node.raw ?? '')
const isSpecBlock = computed(() => language.value === 'spec')
</script>

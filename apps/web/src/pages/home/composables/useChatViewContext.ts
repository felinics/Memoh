import { computed, hasInjectionContext, inject, provide, type InjectionKey, type Ref } from 'vue'
import { storeToRefs } from 'pinia'
import { useChatStore, type ChatViewTarget } from '@/store/chat-list'

const chatViewTargetKey: InjectionKey<Ref<ChatViewTarget>> = Symbol('chat-view-target')

export type ChatInlinePromptSender = (prompt: string) => Promise<void>
const chatInlinePromptSenderKey: InjectionKey<ChatInlinePromptSender> = Symbol('chat-inline-prompt-sender')
const chatInlinePromptReadyKey: InjectionKey<Ref<boolean>> = Symbol('chat-inline-prompt-ready')

export function provideChatViewTarget(target: Ref<ChatViewTarget>) {
  provide(chatViewTargetKey, target)
}

export function useChatViewTarget(): Ref<ChatViewTarget> {
  const provided = hasInjectionContext() ? inject(chatViewTargetKey, null) : null
  if (provided) return provided

  const chatStore = useChatStore()
  const { currentBotId, sessionId } = storeToRefs(chatStore)
  return computed(() => ({
    botId: currentBotId.value?.trim() ?? '',
    sessionId: sessionId.value?.trim() || null,
    viewId: 'chat',
  }))
}

export function provideChatInlinePromptReady(ready: Ref<boolean>) {
  provide(chatInlinePromptReadyKey, ready)
}

export function useChatInlinePromptReady(): Ref<boolean> {
  const provided = hasInjectionContext() ? inject(chatInlinePromptReadyKey, null) : null
  if (provided) return provided

  const chatStore = useChatStore()
  const target = useChatViewTarget()
  return computed(() =>
    Boolean(target.value.botId)
    && !chatStore.isChatViewStreaming(target.value)
    && !chatStore.isChatViewStopping(target.value)
    && !chatStore.chatReadOnlyFor(target.value),
  )
}

export function provideChatInlinePromptSender(sender: ChatInlinePromptSender) {
  provide(chatInlinePromptSenderKey, sender)
}

export function useChatInlinePromptSender(): ChatInlinePromptSender {
  const provided = hasInjectionContext() ? inject(chatInlinePromptSenderKey, null) : null
  if (provided) return provided

  const chatStore = useChatStore()
  const target = useChatViewTarget()
  const canSend = useChatInlinePromptReady()
  return async (prompt: string) => {
    const trimmed = prompt.trim()
    if (!trimmed || trimmed.startsWith('/') || !canSend.value) return
    await chatStore.sendMessage(trimmed, undefined, {
      target: target.value,
      restoreDraftOnFailure: false,
    })
  }
}

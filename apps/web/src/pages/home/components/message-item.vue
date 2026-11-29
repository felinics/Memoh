<template>
  <div
    v-if="shouldRenderMessage"
    ref="messageItem"
    class="flex gap-3 items-start"
    :class="message.role === 'user' && isSelf && !channelThread ? 'justify-end' : ''"
  >
    <!-- Sender avatar. Local chat shows it only for remote users; a synced
         channel thread shows it for every participant (self / bot included). -->
    <div
      v-if="showAvatar"
      class="relative shrink-0"
    >
      <Avatar class="size-8">
        <AvatarImage
          v-if="avatarSrc"
          :src="avatarSrc"
          :alt="avatarName"
        />
        <AvatarFallback class="text-xs">
          {{ avatarFallback }}
        </AvatarFallback>
      </Avatar>
      <ChannelBadge
        v-if="avatarPlatform"
        :platform="avatarPlatform"
      />
    </div>

    <!-- Content -->
    <div
      class="min-w-0 group/msg"
      :class="contentClass"
      data-chat-content
    >
      <!-- Sender name (channel threads only): names every participant so the
           group conversation is legible without relying on bubble side. -->
      <p
        v-if="showSenderName && avatarName"
        class="text-xs font-medium text-muted-foreground mb-1 px-0.5"
      >
        {{ avatarName }}
      </p>

      <!-- Background task status -->
      <div
        v-if="message.role === 'system' && message.kind === 'background_task'"
        class="space-y-1"
      >
        <BackgroundTaskBlock :task="message.backgroundTask" />
        <p
          class="text-caption text-muted-foreground/80 mt-1"
          :title="fullTimestamp"
        >
          {{ relativeTimestamp }}
        </p>
      </div>

      <!-- Default user message (chat bubble) -->
      <div
        v-else-if="message.role === 'user'"
        class="flex flex-col gap-2"
        :class="bubbleSelf ? 'items-end' : 'items-start'"
      >
        <AttachmentBlock
          v-if="userAttachmentBlock"
          :block="userAttachmentBlock"
          :on-open-media="onOpenMedia"
        />
        <!-- Editing happens in place: the field takes the bubble's exact box
             (padding, radius, content-sized width) and surface, and sets its
             text with the same .chat-user-text rule as the bubble, so the prompt
             stays where and how it was. Unfocused it has no edge at all, so it
             renders like the bubble; focus draws the edge meant for a
             brand-tinted surface. Its actions replace the copy/edit row below. -->
        <Textarea
          v-if="isEditingUserMessage"
          ref="editTextarea"
          v-model="editDraft"
          :lang="contentLang(editDraft)"
          rest="bare"
          surface="brand-tint"
          class="chat-user-text chat-user-bubble-edit w-auto max-w-full min-h-0 max-h-80 px-4 py-3"
          :class="userBubbleRadiusClass"
          :aria-label="t('chat.actions.edit')"
          @keydown.enter.meta.exact="onEditSubmitKey"
          @keydown.enter.ctrl.exact="onEditSubmitKey"
          @keydown.escape.stop="onEditCancelKey"
        />
        <!-- Touch has no hover, so the copy/edit row under the bubble never
             shows there; a long press on the bubble opens the same actions as
             a menu anchored under the bubble's end edge, like a native chat
             app — not at the finger, where it would cover the prompt. The
             trigger is disabled so a tap does nothing; it only anchors the
             menu, which useLongPress opens. Pointer devices keep the native
             right-click menu and their text selection. On touch the bubble
             opts out of text selection and the system callout — otherwise the
             OS starts a selection on the hold and cancels the press — which
             is why Copy is in the menu. -->
        <DropdownMenu
          v-else-if="isSkillActivationMessage || userBubbleText || message.forward || message.reply"
          v-model:open="bubbleMenuOpen"
        >
          <DropdownMenuTrigger
            as-child
            disabled
          >
            <div
              :lang="contentLang(userBubbleText || skillActivationNames || skillActivationTitle)"
              class="chat-user-bubble w-fit max-w-full bg-chat-user-bubble px-4 py-3 text-chat-user-bubble-fg whitespace-pre-wrap break-words"
              :class="[userBubbleRadiusClass, isTouchPointer ? 'select-none [-webkit-touch-callout:none]' : '']"
              v-on="isTouchPointer ? bubbleLongPress : {}"
            >
              <div
                v-if="isSkillActivationMessage"
                class="flex min-w-0 items-start gap-2"
              >
                <Sparkles
                  aria-hidden="true"
                  class="mt-0.5 size-3.5 shrink-0"
                />
                <div class="min-w-0 space-y-0.5">
                  <p class="text-caption font-medium leading-snug">
                    {{ skillActivationTitle }}
                  </p>
                  <p
                    v-if="skillActivationNames"
                    class="text-body leading-snug break-words"
                  >
                    {{ skillActivationNames }}
                  </p>
                </div>
              </div>
              <div
                v-if="message.forward"
                class="text-[11px] font-medium leading-snug text-muted-foreground"
                :class="isSkillActivationMessage ? 'mt-2 mb-1' : 'mb-1'"
              >
                {{ t('chat.forwardedFrom', { sender: forwardSenderLabel }) }}
              </div>
              <button
                v-if="message.reply"
                type="button"
                class="relative mb-1 min-w-0 overflow-hidden rounded-sm py-1 pl-3 pr-2 leading-snug break-normal"
                :class="[
                  'bg-background/55 dark:bg-background/20',
                  canJumpReply ? 'block w-full text-left cursor-pointer hover:bg-background/70 dark:hover:bg-background/30 focus:outline-none focus:ring-1 focus:ring-primary/40' : 'block w-full text-left cursor-default',
                ]"
                :disabled="!canJumpReply"
                @click.stop="handleReplyClick"
              >
                <span
                  class="absolute inset-y-0 left-0 w-[3px]"
                  :class="bubbleSelf ? 'bg-border' : 'bg-primary/70'"
                />
                <div class="flex min-w-0 items-start gap-2">
                  <div class="min-w-0 flex-1">
                    <div
                      class="truncate text-[11px] font-semibold"
                      :class="bubbleSelf ? 'text-foreground' : 'text-primary'"
                    >
                      {{ replySenderLabel }}
                    </div>
                    <div
                      v-if="replyPreviewLabel"
                      class="mt-0.5 line-clamp-2 text-[11px] whitespace-pre-wrap break-words text-muted-foreground"
                    >
                      {{ replyPreviewLabel }}
                    </div>
                  </div>
                  <img
                    v-if="replyThumbnailSrc"
                    :src="replyThumbnailSrc"
                    :alt="replyPreviewLabel || replySenderLabel"
                    class="size-9 shrink-0 rounded-sm object-cover"
                    loading="lazy"
                  >
                </div>
              </button>
              <CollapsibleUserText
                v-if="userBubbleText"
                :class="isSkillActivationMessage ? 'mt-2' : ''"
                :text="userBubbleText"
              />
            </div>
          </DropdownMenuTrigger>
          <DropdownMenuContent
            :align="bubbleSelf ? 'end' : 'start'"
            :side-offset="6"
          >
            <DropdownMenuItem @select="copyUserText">
              <Copy />
              {{ t('chat.actions.copy') }}
            </DropdownMenuItem>
            <DropdownMenuItem
              v-if="canEditUserMessage"
              @select="handleEdit"
            >
              <Pencil />
              {{ t('chat.actions.edit') }}
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
        <p
          v-if="isGoalMessage"
          class="flex items-center gap-1.5 text-caption text-muted-foreground"
        >
          <Target class="size-3.5" />
          {{ $t('chat.goal.sentAsGoal') }}
        </p>
        <!-- The copy/edit row tucks up close to the bubble (4px) because its
             glyphs carry no chrome at rest. The edit row swaps into the same h-8
             slot but holds a filled Send, which crowds the field's focus edge at
             that distance — so entering edit eases the row down to 12px (house
             spring) instead of jumping, and its buttons fade in. Cancel is ghost:
             an outlined button stacks a second edge right under the field's. -->
        <div
          class="transition-[margin] duration-200 ease-[cubic-bezier(0.32,0.72,0,1)] motion-reduce:transition-none"
          :class="isEditingUserMessage ? 'mt-1' : '-mt-1'"
        >
          <Transition
            mode="out-in"
            enter-active-class="transition-opacity duration-150 ease-out motion-reduce:transition-none"
            enter-from-class="opacity-0"
          >
            <div
              v-if="isEditingUserMessage"
              class="flex h-8 items-center justify-end gap-1.5"
            >
              <!-- Saving reruns the turn, which a bare "Save" does not say. -->
              <InfoHint
                :text="t('chat.actions.editHint')"
                align="end"
              />
              <Button
                type="button"
                variant="ghost"
                tone="muted"
                size="sm"
                @click="cancelEdit"
              >
                {{ t('common.cancel') }}
              </Button>
              <Button
                type="button"
                variant="primary"
                size="sm"
                :disabled="!canSubmitEdit"
                @click="submitEdit"
              >
                {{ t('common.save') }}
              </Button>
            </div>
            <!-- Plain element wrapper: <Transition> can only animate an element
                 root, and MessageActions' template leads with a comment, which
                 dev builds keep, so its root is a fragment. -->
            <div v-else>
              <MessageActions
                role="user"
                :copy-text="userCopyText"
                :align="bubbleSelf ? 'end' : 'start'"
                :on-edit="canEditUserMessage ? handleEdit : undefined"
              />
            </div>
          </Transition>
        </div>
      </div>

      <!-- Assistant blocks and the live process preview share one vertical rhythm. -->
      <div v-else>
        <div class="[--chat-process-gap:0.85rem] space-y-[var(--chat-process-gap)]">
          <template
            v-for="node in renderNodes"
            :key="node.key"
          >
            <!-- Process segment: consecutive tool + reasoning blocks. A single
               item renders as a bare row; multiple collapse into one group. -->
            <ToolCallGroup
              v-if="node.kind === 'process'"
              :items="node.items"
              :show-execution-location="showExecutionLocation"
              :message-id="message.id"
              :active="isAssistantBlockStreaming(node.lastIndex)"
            />

            <!-- Completed ask_user: the Q&A card, broken out of the process
                 group so it reads as conversation content, not tool machinery. -->
            <ChatAnswersCard
              v-else-if="node.kind === 'answers'"
              :block="node.block"
            />

            <!-- A run's notify_user call: what the user was pointed at. -->
            <ChatNotifyNotice v-else-if="node.kind === 'notice'" />

            <template v-else>
              <!-- Text block -->
              <!-- Block rhythm is owned by style.css (.markstream-vue
                 .node-slot rules): markstream 2.0 wraps every top-level node
                 in its own .node-slot, so element-level spacing here (p+p,
                 heading margins) can never match — keep this wrapper free of
                 spacing utilities. li inter-item tightening and the outer
                 edge trims are the only exceptions. -->
              <div
                v-if="node.block.type === 'text' && node.block.content"
                :lang="contentLang(node.block.content)"
                class="prose prose-sm dark:prose-invert max-w-none [&_li]:my-0.5! [&>*:first-child]:mt-0! [&>*:last-child]:mb-0!"
              >
                <!-- mode="chat" selects the upstream chat profile (32/48/6ms
                     batches, no live-node virtualization cap) instead of the
                     default docs profile — it is tuned for message streams,
                     not long documents. -->
                <MarkdownRender
                  :content="node.block.content"
                  :custom-markdown-it="withLiteralSingleDollars"
                  :is-dark="isDark"
                  mode="chat"
                  :smooth-streaming="isBlockStreaming(node.index)"
                  :typewriter="isBlockStreaming(node.index)"
                  :fade="isBlockStreaming(node.index)"
                  :batch-rendering="blockBatchRendering(node.index)"
                  :show-tooltips="false"
                  :mermaid-props="{ showTooltips: false }"
                  :code-block-dark-theme="codeBlockTheme.dark"
                  :code-block-light-theme="codeBlockTheme.light"
                  custom-id="chat-msg"
                />
              </div>

              <!-- Missing dependency: manager review and installation entry. -->
              <DependencyMissingBlock
                v-else-if="isDependencyMissingBlock(node.block)"
                :block="(node.block as ErrorBlock)"
                :bot-id="botId"
                :bot-name="botName"
                :session-id="sessionId"
              />

              <!-- Native command output, kept separate from model prose. -->
              <div
                v-else-if="node.block.type === 'command'"
                class="space-y-1 text-sm text-muted-foreground"
              >
                <div class="font-medium">
                  {{ node.block.name ? `/${node.block.name}` : $t('chat.slash.commandResult') }}
                </div>
                <div class="whitespace-pre-wrap break-words">
                  {{ node.block.content }}
                </div>
              </div>

              <ChatErrorBlock
                v-else-if="node.block.type === 'error' && (node.block.code || node.block.content)"
                :message="errorBlockContent(node.block)"
                :error="node.block"
                :reveal="itemMounted"
                :lang="contentLang(errorBlockContent(node.block))"
              >
                <!-- The one failure the user fixes outside the chat: sign the
                     Agent in again. -->
                <template
                  v-if="(node.block.code === AUTH_REQUIRED_CODE && (botName || botId)) || (canResetAgentSession && node.block.code === SESSION_RESUME_FAILED_CODE)"
                  #default
                >
                  <Button
                    v-if="node.block.code === AUTH_REQUIRED_CODE && (botName || botId)"
                    size="sm"
                    variant="outline"
                    @click="openAgentSettings"
                  >
                    {{ t('bots.agent.openSettings') }}
                  </Button>
                  <Button
                    v-else-if="canResetAgentSession && node.block.code === SESSION_RESUME_FAILED_CODE"
                    variant="outline"
                    size="sm"
                    @click="emit('resetAgentSession')"
                  >
                    {{ t('chat.externalAgent.resetSession') }}
                  </Button>
                </template>
              </ChatErrorBlock>

              <!-- Runtime notice block: a degradation the runtime wants the
                   user to see (tools unavailable, an interaction declined).
                   Warning-toned, quieter than an error — the turn continues. -->
              <CalloutBanner
                v-else-if="node.block.type === 'notice' && node.block.content"
                tone="warning"
                size="sm"
                :description="noticeBlockContent(node.block)"
              />

              <!-- Attachment block. An assistant turn posts images as reply
                   content, so they render inline at natural aspect ratio rather
                   than as square upload chips. -->
              <AttachmentBlock
                v-else-if="node.block.type === 'attachments'"
                :block="(node.block as AttachmentBlockType)"
                :on-open-media="onOpenMedia"
                variant="content"
              />
            </template>
          </template>

          <div
            v-if="runtimeStatusText"
            role="status"
            class="text-sm text-cop-title"
          >
            {{ runtimeStatusText }}
          </div>

          <!-- Local "the turn is running" indicator: shown only before the first
               block streams in. Same scale/weight as the process headers, and the
               same shimmer the Thinking/running states use (running = shimmer,
               done = solid), so it reads as the first link of the chain the
               Thinking block continues — not a separate loading widget. The phrase
               also types in (a stepped clip-path wipe) on entry; keyed by the message
               so it replays once per turn. -->
          <div
            v-if="message.streaming && !hasVisibleAssistantBlocks && !runtimeStatusText"
            class="font-[400] text-[0.90625rem]"
          >
            <div class="flex items-center gap-1.5 py-px text-cop-title select-none">
              <span
                :key="message.id"
                class="inline-block whitespace-nowrap tool-shimmer-text cop-typewriter"
              >{{ t('chat.process.starting') }}</span>
            </div>
          </div>
        </div>
        <!-- Action bar hugs the answer (~9px), tighter than the inter-block
             rhythm above, so it reads as belonging to this turn.
             Visibility: only the LATEST turn keeps its bar always on (it is
             the one being acted on); history turns reveal on hover within the
             turn's hover scope, same as the user bubble's bar. Streaming
             hides it entirely (handled inside MessageActions). -->
        <MessageActions
          class="mt-2"
          role="assistant"
          :copy-text="assistantPlainText"
          :inline-actions="inlineActions"
          :time-label="calendarTimestamp"
          :full-time="fullTimestamp"
          align="start"
          :persistent="isLastMessage"
          :streaming="message.streaming"
          :on-retry="canRetryAssistantMessage ? handleRetry : undefined"
          :on-fork="canForkAssistantMessage && canForkAssistant ? handleFork : undefined"
        />
      </div>
    </div>
  </div>
</template>

<script lang="ts">
import { setCustomComponents } from 'markstream-vue'
import ChatCodeBlock from './chat-code-block.vue'
import ChatFencedBlock from './chat-fenced-block.vue'
import MdImage from '@/components/markdown/md-image.vue'
import { registerSharedMarkdownComponents } from '@/components/markdown'
import ThemedMermaidBlock from '@/components/themed-mermaid-block/index.vue'

// Scope the chat renderer ("chat-msg"): replace markstream's heavy Monaco code
// block (and its font-size/expand/preview toolbar that surfaced raw i18n keys)
// with a clean integral code block — `code_block` routes `spec` fences to the
// inline Generative UI renderer while falling back to `ChatCodeBlock` for all
// other languages — and register the shared design-system node components
// (library Checkbox task markers, link-language footnotes).
// Runs once at module load.
registerSharedMarkdownComponents('chat-msg', { code_block: ChatFencedBlock, shell: ChatCodeBlock, image: MdImage })
// Mermaid is registered globally so the appearance preference wins over the
// markstream default (which only follows the host renderer's isDark flag). One
// registration covers chat + file preview + any future MarkdownRender call site.
setCustomComponents({ mermaid: ThemedMermaidBlock })

// One-shot smooth-streaming catch-up gate. markstream's controller reveals
// queued chars only from a rAF loop, and rAF freezes while the tab is hidden —
// incoming tokens keep accumulating, so a long background stretch becomes a
// backlog the renderer then "types out" for tens of seconds after returning
// (re-parsing and reflowing every frame). The library exposes no visibility
// hook, so on return-to-visible we flip the streaming props off for exactly one
// tick: the component's own content watch treats smooth=off as a static render
// and resets straight to the full received text (respecting its
// unclosed-code-fence hold-back), then we flip back on — a no-op once caught
// up, so later tokens keep typewriter-streaming. While hidden nothing changes:
// rendering stays frozen at zero cost. This rides the library's internal
// reset-on-smooth-off branch — if that behavior changes, revisit this gate.
// One module-level listener serves every message block.
const streamRevealPulse = ref(false)
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState !== 'visible') return
  streamRevealPulse.value = true
  nextTick(() => {
    streamRevealPulse.value = false
  })
})
</script>

<script setup lang="ts">
import { computed, nextTick, onMounted, ref, toRef, useTemplateRef, watch } from 'vue'
import { Copy, Pencil, Sparkles, Target } from 'lucide-vue-next'
import { formatRelativeTime, formatDateTime, formatCalendarTime } from '@/utils/date-time'
import { Avatar, AvatarImage, AvatarFallback, Button, CalloutBanner, DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger, InfoHint, Textarea, toast, useClipboard } from '@felinic/ui'
import MarkdownRender, { enableKatex, enableMermaid } from 'markstream-vue'
import { useSettingsStore } from '@/store/settings'
import ToolCallGroup from './tool-call-group.vue'
import ChatAnswersCard from './chat-answers-card.vue'
import ChatErrorBlock from './chat-error-block.vue'
import { finalizeReasoning, markReasoningSeen } from './reasoning-timing'
import AttachmentBlock from './attachment-block.vue'
import CollapsibleUserText from './collapsible-user-text.vue'
import MessageActions from './message-actions.vue'
import BackgroundTaskBlock from './background-task-block.vue'
import DependencyMissingBlock from './dependency-missing-block.vue'
import ChatNotifyNotice from './chat-notify-notice.vue'
import { isNotifyNotice } from './notify-notice'
import { isDependencyMissingBlock } from './dependency-missing'
import { errorBlockText } from './error-block'
import ChannelBadge from '@/components/chat-list/channel-badge/index.vue'
import { useUserStore } from '@/store/user'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import type {
  AttachmentItem,
  ChatMessage,
  ContentBlock,
  ErrorBlock,
  ToolCallBlock as ToolCallBlockType,
  AttachmentBlock as AttachmentBlockType,
} from '@/store/chat-list'
import { structuredToolResult } from '@/store/chat-list.normalize'
import { runtimeGoalObjective } from '@/utils/runtime-slash-commands'
import { withLiteralSingleDollars } from '@/utils/markdown-dollar'

import { resolveUrl } from '../composables/useMediaGallery'
import { useElementVisibility } from '@vueuse/core'
import { useTouchPointer } from '@/composables/useEnvironment'
import { useLongPress } from '../composables/useLongPress'
import { injectUserEditDraft } from '../composables/useUserEditDraft'


enableKatex()
enableMermaid()


const settingsStore = useSettingsStore()
const isDark = computed(() => settingsStore.isDark)
const codeBlockTheme = computed(() => ({
  light: settingsStore.shikiThemeLight,
  dark: settingsStore.shikiThemeDark,
}))

const messageEl = useTemplateRef('messageItem')
const emit = defineEmits<{
  active: [isActive: boolean, { id: string, top: number,  }]
  editMessage: [turnId: string, text: string]
  forkMessage: [turnId: string]
  resetAgentSession: []
}>()

const SESSION_RESUME_FAILED_CODE = 'external_runtime.session_resume_failed'

const props = defineProps<{
  message: ChatMessage
  botId?: string
  sessionId?: string
  // Group layout for third-party synced threads: every turn left-aligned with
  // an avatar + sender name + channel badge (including the bot's own replies).
  channelThread?: boolean
  channelPlatform?: string
  botName?: string
  botAvatarUrl?: string
  onOpenMedia?: (src: string) => void
  onReplyClick?: (messageId: string) => void
  onRetryMessage?: (messageId: string) => void
  canRetryLatestAssistant?: boolean
  canEditLatestUser?: boolean
  canForkAssistant?: boolean
  canResetAgentSession?: boolean
  inlineActions?: boolean
  goalRuntime?: string
  isScrolling: boolean
  isLastMessage?: boolean
}>()

// Compare the whole reply, including tools separated by assistant text.
const showExecutionLocation = computed(() => {
  if (props.message.role !== 'assistant') return false
  const locations = new Set<string>()
  for (const block of props.message.messages) {
    if (block.type !== 'tool' || !block.execution_location) continue
    const { kind, name } = block.execution_location
    locations.add(kind === 'native' ? 'native' : `${kind}:${name?.trim() ?? ''}`)
  }
  return locations.size > 1
})

const userStore = useUserStore()

// Children mount before this hook runs, so a block rendered with the item
// (loaded history, a remount on scroll) sees false; one that arrives later
// while the turn is on screen sees true and may animate in.
const itemMounted = ref(false)
onMounted(() => { itemMounted.value = true })

const isVisible = useElementVisibility(messageEl, {
  threshold: 0.1
})

// The id is a source too: an edit hands this instance a new message under the
// same render key (chat-pane renderKeyOf), and the scroll anchors must learn
// the new id as they would from a fresh mount — and forget the old one, which
// no longer has an element: restoring to it would find nothing and give up.
watch([isVisible, toRef(props, 'isScrolling'), () => props.message.id], (_, previous) => {
  const previousId = previous?.[2]
  if (previousId && previousId !== props.message.id) emit('active', false, { id: previousId, top: 0 })
  emit('active', isVisible.value, { id: props.message.id, top: ((messageEl.value?.getBoundingClientRect().top ?? 0) - 48) })
}, {
  immediate: true,
  deep:true
})

const isSelf = computed(() =>
  props.message.role !== 'user' || props.message.isSelf !== false,
)


const { t, te, locale } = useI18n()
const editTextarea = ref<InstanceType<typeof Textarea> | null>(null)
const isEditingUserMessage = ref(false)
const editDraft = ref('')

// Retry, edit and fork all address a round, and a round is named by its turn
// id — an identity the turn carries from admission onward. The message id is a
// render identity here and would not survive the trip to the server.
const turnId = computed(() => props.message.turnId?.trim() ?? '')

function handleRetry() {
  if (turnId.value) props.onRetryMessage?.(turnId.value)
}

function handleFork() {
  if (turnId.value) emit('forkMessage', turnId.value)
}

const replySenderLabel = computed(() => {
  if (props.message.role !== 'user') return ''
  return props.message.reply?.sender || props.message.reply?.message_id || t('chat.unknownMessage')
})

const forwardSenderLabel = computed(() => {
  if (props.message.role !== 'user') return ''
  return props.message.forward?.sender
    || props.message.forward?.from_conversation_id
    || props.message.forward?.from_user_id
    || t('chat.unknownMessage')
})

const canJumpReply = computed(() =>
  props.message.role === 'user'
  && !!props.message.reply?.message_id?.trim()
  && typeof props.onReplyClick === 'function',
)

const replyThumbnail = computed<AttachmentItem | null>(() => {
  if (props.message.role !== 'user') return null
  return (props.message.reply?.attachments ?? []).find((att) => isImageAttachment(att) && resolveUrl(att)) ?? null
})

const replyThumbnailSrc = computed(() => replyThumbnail.value ? resolveUrl(replyThumbnail.value) : '')

const replyPreviewLabel = computed(() => {
  if (props.message.role !== 'user') return ''
  const preview = props.message.reply?.preview?.trim()
  if (preview) return preview
  return replyThumbnailSrc.value ? t('chat.replyPhoto') : ''
})

const skillActivation = computed(() => {
  if (props.message.role !== 'user') return null
  if (props.message.userMessageKind !== 'skill_activation' && !props.message.skillActivation) return null
  return props.message.skillActivation ?? null
})

const isSkillActivationMessage = computed(() => skillActivation.value !== null)

const skillActivationSkills = computed(() => skillActivation.value?.skills ?? [])

const skillActivationDisplayNames = computed(() =>
  skillActivationSkills.value
    .map(skill => (skill.display_name || skill.name || '').trim())
    .filter(Boolean),
)

const skillActivationTitle = computed(() =>
  skillActivationDisplayNames.value.length > 1
    ? t('chat.skillActivation.titleMany')
    : t('chat.skillActivation.title'),
)

const skillActivationNames = computed(() => {
  return skillActivationDisplayNames.value.join(', ')
})

const skillActivationPrompt = computed(() => skillActivation.value?.prompt?.trim() ?? '')

const goalObjective = computed(() => props.message.role === 'user'
  ? runtimeGoalObjective(cleanUserText(props.message.text), props.goalRuntime)
  : null)
const isGoalMessage = computed(() => goalObjective.value !== null)
const userBubbleText = computed(() => {
  if (props.message.role !== 'user') return ''
  const text = cleanUserText(props.message.text)
  if (goalObjective.value !== null) return goalObjective.value
  if (!isSkillActivationMessage.value) return text
  if (skillActivationPrompt.value) return skillActivationPrompt.value
  if (text.startsWith('/') || text.startsWith('The user activated the following skill for this turn without an additional prompt:')) {
    return ''
  }
  return text
})

const skillActivationCopyText = computed(() => {
  if (!skillActivation.value) return ''
  const prompt = userBubbleText.value
  if (prompt) return prompt
  return skillActivationNames.value || skillActivationTitle.value
})

function isImageAttachment(att: AttachmentItem): boolean {
  const type = String(att.type ?? '').toLowerCase()
  if (type === 'image' || type === 'gif') return true
  const mime = String(att.mime ?? '').toLowerCase()
  return mime.startsWith('image/')
}

function handleReplyClick() {
  if (props.message.role !== 'user') return
  const messageId = props.message.reply?.message_id?.trim()
  if (!messageId || !props.onReplyClick) return
  props.onReplyClick(messageId)
}

function cleanUserText(content?: string): string {
  if (!content) return ''
  return content
    .split('\n')
    .filter((line) => !/^\[attachment:\w+\]\s/.test(line.trim()))
    .join('\n')
    .trim()
}

const cleanCurrentUserText = computed(() =>
  props.message.role === 'user' ? cleanUserText(props.message.text) : '',
)

const canEditUserMessage = computed(() =>
  props.message.role === 'user'
  && !props.message.streaming
  && props.message.__optimistic !== true
  && props.canEditLatestUser === true
  && props.message.attachments.length === 0
  && cleanCurrentUserText.value.length > 0
  && bubbleSelf.value
  && turnId.value !== '',
)

const canRetryAssistantMessage = computed(() =>
  props.canRetryLatestAssistant === true
  && turnId.value !== '',
)

const canForkAssistantMessage = computed(() =>
  props.message.role === 'assistant'
  && !props.message.streaming
  && props.message.__optimistic !== true
  && turnId.value !== '',
)

// Resubmitting the same text is a valid edit: the server replaces the turn and
// reruns it either way, so an unchanged draft is the way to re-roll a turn
// without rewording it. Only an empty draft has nothing to submit.
const canSubmitEdit = computed(() =>
  props.message.role === 'user'
  && props.canEditLatestUser === true
  && editDraft.value.trim().length > 0,
)

function handleEdit() {
  if (!canEditUserMessage.value || props.message.role !== 'user') return
  openEditor(cleanCurrentUserText.value)
}

function openEditor(draft: string) {
  // Edit is picked from the bubble's long-press menu, and the menu unmounts
  // with the bubble before it reports itself closed — so the open flag would
  // survive the edit and reopen the menu on the bubble that comes back.
  bubbleMenuOpen.value = false
  editDraft.value = draft
  isEditingUserMessage.value = true
  void nextTick(() => {
    const el = editTextarea.value?.$el
    const textarea = el instanceof HTMLTextAreaElement
      ? el
      : el?.querySelector?.('textarea')
    if (!textarea) return
    textarea.focus()
    textarea.setSelectionRange(textarea.value.length, textarea.value.length)
  })
}

// The edit shortcuts must not fire while an IME is composing: Enter (with or
// without a modifier) and Escape belong to the IME then — committing or
// dismissing the candidate — not to the edit. keyCode 229 covers browsers that
// report the composing keydown without isComposing.
function isComposingKey(event: KeyboardEvent) {
  return event.isComposing || event.keyCode === 229
}

function onEditSubmitKey(event: KeyboardEvent) {
  if (isComposingKey(event)) return
  event.preventDefault()
  submitEdit()
}

function onEditCancelKey(event: KeyboardEvent) {
  if (isComposingKey(event)) return
  event.preventDefault()
  cancelEdit()
}

// Long press only exists on touch; see the bubble's DropdownMenu.
const isTouchPointer = useTouchPointer()
const bubbleMenuOpen = ref(false)
const bubbleLongPress = useLongPress(() => { bubbleMenuOpen.value = true })
const { copyText } = useClipboard()

// The open editor and its draft are mirrored into the chat pane's slot so they
// survive a remount (see useUserEditDraft). A fresh instance whose turn holds
// the slot reopens the editor; so does this one when the pane hands the draft
// back after a save that never started.
const editSlot = injectUserEditDraft()
watch(() => editSlot?.value, (entry) => {
  if (!entry || isEditingUserMessage.value || props.message.role !== 'user') return
  if (!turnId.value || entry.turnId !== turnId.value) return
  openEditor(entry.draft)
}, { immediate: true })
watch([isEditingUserMessage, editDraft], ([editing, draft]) => {
  if (!editSlot || !turnId.value) return
  const entry = editSlot.value
  if (editing) {
    if (entry?.turnId === turnId.value) entry.draft = draft
    else editSlot.value = { turnId: turnId.value, draft }
  } else if (entry?.turnId === turnId.value) {
    editSlot.value = null
  }
})

async function copyUserText() {
  if (await copyText(userCopyText.value)) toast.success(t('common.copied'))
  else toast.error(t('common.copyFailed'))
}

function cancelEdit() {
  isEditingUserMessage.value = false
  editDraft.value = ''
}

// The field folds back into the bubble as soon as the edit is dispatched: the
// chat swaps in the edited prompt in place (chat-pane keeps this component
// mounted across the swap). An edit that never starts restores the original
// prompt, and chat-pane hands the draft back through the edit slot, so the
// field reopens with it for another try.
function submitEdit() {
  if (!canSubmitEdit.value || props.message.role !== 'user' || !turnId.value) return
  const draft = editDraft.value.trim()
  cancelEdit()
  emit('editMessage', turnId.value, draft)
}

// Element-level script tag for BLOCK typography only — leading (CJK packs
// tighter, so it loosens) and the ~3% Latin size shave. Per-glyph WEIGHT in mixed
// runs is NOT done here (one font-weight can't split a run); that lives in the
// .chat-cjk / .chat-latin spans emitted by md-text (the user prompt has no spans;
// see .chat-user-text in style.css). A block
// is 'zh' if it contains any CJK (its leading should breathe for the CJK lines).
const CJK_RE = /[\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff\uff66-\uff9f]/
function contentLang(content?: string): 'zh' | 'en' {
  return content && CJK_RE.test(content) ? 'zh' : 'en'
}

const contentClass = computed(() => {
  // The user bubble caps a little tighter than the assistant column so a long
  // prompt doesn't sprawl most of the width before wrapping. `w-full` makes the
  // wrapper actually OCCUPY that capped column instead of shrinking to the
  // bubble, so the hover scope (group/msg) that reveals the action row reaches
  // left into the empty space beside a short bubble — wide, but capped at 70%
  // so it never extends to the far left edge. The bubble itself stays
  // right-aligned via the inner `items-end`.
  if (props.message.role === 'user') return 'w-full max-w-[70%]'
  return 'flex-1 max-w-full'
})

// In a synced channel thread the bot is just another participant, so its own
// replies lose the right-aligned "self bubble" treatment and read like everyone
// else's (left-aligned, plain surface).
const bubbleSelf = computed(() => isSelf.value && !props.channelThread)

// Resolve the avatar/name for whoever sent this turn: the bot for assistant
// replies, the signed-in user for own messages, the remote sender otherwise.
const avatarSrc = computed(() => {
  if (props.message.role === 'assistant') return props.botAvatarUrl ?? ''
  if (props.message.role === 'user') {
    return isSelf.value ? (userStore.userInfo.avatarUrl ?? '') : (props.message.senderAvatarUrl ?? '')
  }
  return ''
})

const avatarName = computed(() => {
  if (props.message.role === 'assistant') return props.botName ?? ''
  if (props.message.role === 'user') {
    return isSelf.value
      ? (userStore.userInfo.displayName || userStore.userInfo.username || '')
      : (props.message.senderDisplayName ?? '')
  }
  return ''
})

const avatarFallback = computed(() => (avatarName.value || '?').slice(0, 2).toUpperCase())

// The bot's own turns carry no platform tag; fall back to the thread's channel
// so its avatar still gets the same channel badge as the human participants.
const avatarPlatform = computed(() => {
  const fromMessage = props.message.role === 'user' ? (props.message.platform ?? '') : ''
  return fromMessage || props.channelPlatform || ''
})

// Channel threads show an avatar for every participant; the local chat only
// shows one for remote users (self/bot stay avatar-less to keep it compact).
const showAvatar = computed(() => {
  if (props.channelThread) {
    return props.message.role === 'user' || props.message.role === 'assistant'
  }
  return props.message.role === 'user' && !isSelf.value
})

const showSenderName = computed(() =>
  Boolean(props.channelThread)
  && (props.message.role === 'user' || props.message.role === 'assistant'),
)

const userAttachmentBlock = computed<AttachmentBlockType | null>(() => {
  if (props.message.role !== 'user' || props.message.attachments.length === 0) return null
  return {
    id: -1,
    type: 'attachments',
    attachments: props.message.attachments,
  }
})

// With attachments stacked above the bubble, the corner that meets them tightens
// to a small radius so it tucks into the attachment stack and reads as one
// connected unit — noticeably sharper than the attachment card's own corner; the
// other three corners keep the full bubble radius. 7px (radius token − 3px) sits
// just under the card's corner so the fold is clearly tighter without going razor
// sharp. The folded corner follows the bubble's alignment side — top-right for own
// messages, top-left for left-aligned (channel) messages.
const userBubbleRadiusClass = computed(() => {
  if (!userAttachmentBlock.value) return 'rounded-2xl'
  return bubbleSelf.value
    ? 'rounded-2xl rounded-tr-[calc(var(--radius)-3px)]'
    : 'rounded-2xl rounded-tl-[calc(var(--radius)-3px)]'
})

function hasLaterAssistantMessage(index: number): boolean {
  return props.message.role === 'assistant' && props.message.messages.slice(index + 1).some(block => block.type !== 'status')
}

function isAssistantBlockStreaming(index: number): boolean {
  return props.message.role === 'assistant' && props.message.streaming && !hasLaterAssistantMessage(index)
}

// Read the module-scope pulse inside a function (called during render) so the
// ref access is tracked; a bare template binding would not reliably unwrap a
// module-scope ref.
function isBlockStreaming(index: number): boolean {
  return isAssistantBlockStreaming(index) && !streamRevealPulse.value
}

// Second layer of the same catch-up problem: the renderer mounts nodes in
// delayed batches (docs profile defaults: 40, then 80 per 16ms tick), so even
// with the text fully revealed the DOM fills in chunk by chunk. During the
// pulse, force batch rendering off for the streaming block so its visible
// window mounts in one pass; undefined elsewhere keeps the profile default.
function blockBatchRendering(index: number): boolean | undefined {
  return isAssistantBlockStreaming(index) && streamRevealPulse.value ? false : undefined
}

const hasVisibleAssistantBlocks = computed(() =>
  props.message.role === 'assistant'
  && props.message.messages.some(isVisibleAssistantBlock),
)

const runtimeStatusText = computed(() => {
  if (props.message.role !== 'assistant' || !props.message.streaming) return ''
  const status = props.message.messages.find(block => block.type === 'status')
  if (status?.type !== 'status' || !status.name) return ''
  const key = `chat.runtimeStatus.${status.name}`
  return te(key) ? t(key, status.args ?? {}) : ''
})

const shouldRenderMessage = computed(() =>
  props.message.role !== 'assistant' || hasVisibleAssistantBlocks.value || props.message.streaming,
)

function isVisibleAssistantBlock(block: ContentBlock): boolean {
  if (block.type === 'status') return false
  if (block.type === 'tool') return true
  if (block.type === 'text') return Boolean(block.content)
  if (block.type === 'command') return Boolean(block.content)
  if (block.type === 'error') return Boolean(block.code || block.content)
  if (block.type === 'notice') return Boolean(block.content)
  if (block.type === 'attachments') return block.attachments.length > 0
  return true
}

function errorBlockContent(block: Pick<ErrorBlock, 'code' | 'content'> & { args?: Record<string, string> }): string {
  return errorBlockText(block, t, te)
}

const AUTH_REQUIRED_CODE = 'external_runtime.auth_required'
const router = useRouter()

function openAgentSettings() {
  const botName = props.botName?.trim() || props.botId?.trim()
  if (!botName) return
  void router.push({ name: 'bot-detail', params: { botName }, query: { tab: 'agents' } }).catch(() => {})
}

// A notice's name may be a catalog code with copy; otherwise its own text stands.
function noticeBlockContent(block: { name?: string; content: string; args?: Record<string, string> }): string {
  const code = block.name?.trim()
  const key = code ? `errors.${code}` : ''
  return key && te(key) ? t(key, block.args ?? {}) : block.content
}

// Consecutive tools and reasoning form one process, regardless of tool kind.
// Text, errors, attachments and completed questions retain their own positions.
type ProcessNode = { kind: 'process'; key: string; items: ContentBlock[]; lastIndex: number }
type AnswersNode = { kind: 'answers'; key: string; block: ToolCallBlockType; index: number }
type NoticeNode = { kind: 'notice'; key: string; index: number }
type BlockNode = { kind: 'block'; key: string; block: ContentBlock; index: number }
type RenderNode = ProcessNode | AnswersNode | NoticeNode | BlockNode

// A completed ask_user is content, not process: it carries the Q&A record, so
// it breaks out of the tool group and renders as an answers card in the text
// flow. A pending one has no result yet and stays in the group (its input
// form lives elsewhere). Two completion signals, because a canceled/expired/
// failed request can end WITHOUT a tool result — the terminal state then
// lives only in userInput.status (the backend's user_input_request event
// sets UserInput but never a result). The result path also covers pre-v2
// history where userInput is absent.
const ASK_USER_TERMINAL_STATUSES = new Set(['submitted', 'canceled', 'expired', 'failed'])

function isCompletedAskUser(b: ToolCallBlockType): boolean {
  if (b.toolName !== 'ask_user') return false
  const result = structuredToolResult(b.result)
  if (Array.isArray(result.answers)) return true
  if (typeof result.status === 'string' && ASK_USER_TERMINAL_STATUSES.has(result.status)) return true
  const s = b.userInput?.status
  return typeof s === 'string' && ASK_USER_TERMINAL_STATUSES.has(s)
}

const renderNodes = computed<RenderNode[]>(() => {
  if (props.message.role !== 'assistant') return []
  const nodes: RenderNode[] = []
  let run: ProcessNode | null = null
  props.message.messages.forEach((block, index) => {
    if (!isVisibleAssistantBlock(block)) return
    if (block.type === 'tool' && isCompletedAskUser(block)) {
      run = null
      nodes.push({ kind: 'answers', key: `a${block.id}`, block, index })
      return
    }
    if (isNotifyNotice(block)) {
      run = null
      nodes.push({ kind: 'notice', key: `n${block.id}`, index })
      return
    }
    if (block.type === 'tool' || block.type === 'reasoning') {
      if (!run) {
        run = { kind: 'process', key: `p${block.id}`, items: [block], lastIndex: index }
        nodes.push(run)
      } else {
        run.items.push(block)
        run.lastIndex = index
      }
    } else {
      run = null
      nodes.push({ kind: 'block', key: `b${block.type}-${block.id}`, block, index })
    }
  })
  return nodes
})

// Centralized reasoning timing. The stream carries no duration, so we measure
// it client-side: stamp a reasoning block the first time it appears mid-stream,
// and finalize it once a later block supersedes it (or the turn ends). This
// covers every reasoning step — including ones immediately followed by a tool
// call — so they show a real "Thought for Ns" instead of a bare "Thought".
watch(
  () => (props.message.role === 'assistant' && props.message.streaming
    ? `${props.message.id}|${props.message.messages.filter(block => block.type !== 'status').map(block => `${block.type}:${block.id}`).join('|')}`
    : ''),
  () => {
    if (props.message.role !== 'assistant' || !props.message.streaming) return
    const blocks = props.message.messages
    blocks.forEach((block, index) => {
      if (block.type !== 'reasoning') return
      markReasoningSeen(props.message.id, block)
      if (hasLaterAssistantMessage(index)) finalizeReasoning(props.message.id, block)
    })
  },
  { immediate: true },
)

watch(
  () => props.message.role === 'assistant' && props.message.streaming,
  (streaming, was) => {
    if (!was || streaming || props.message.role !== 'assistant') return
    props.message.messages.forEach((block) => {
      if (block.type === 'reasoning') {
        finalizeReasoning(props.message.id, block)
      }
    })
  },
)

const relativeTimestamp = computed(() =>
  formatRelativeTime(props.message.timestamp, { locale: locale.value }),
)
const fullTimestamp = computed(() =>
  formatDateTime(props.message.timestamp, { locale: locale.value }),
)
// Precise, calendar-anchored time for the assistant action bar or menu —
// "Today 10:11 PM" rather than the decaying "3 hours ago".
const calendarTimestamp = computed(() =>
  formatCalendarTime(props.message.timestamp, { locale: locale.value }),
)

const userCopyText = computed(() =>
  props.message.role === 'user'
    ? (isSkillActivationMessage.value ? skillActivationCopyText.value : userBubbleText.value)
    : '',
)
const assistantPlainText = computed(() => {
  if (props.message.role !== 'assistant') return ''
  return props.message.messages
    .filter((block): block is Extract<ContentBlock, { type: 'text' | 'command' }> =>
      (block.type === 'text' || block.type === 'command') && Boolean(block.content),
    )
    .map(block => block.content)
    .join('\n\n')
})

</script>

<template>
  <slot v-if="!mountedWhileStreaming" />
  <component
    :is="layout === 'inline' ? 'span' : 'div'"
    v-else
    ref="rootEl"
    :class="layoutClass"
    :data-genui-entering="entering ? '' : undefined"
  >
    <slot />
  </component>
</template>

<script setup lang="ts">
// Stream entrance when a block mounts during an active stream; historical mounts
// bypass the wrapper. Inner components use BlurFade (`blur(6px) → 0`), while
// Card containers pass `blur: false` so borders and corners stay sharp.
import { animate } from 'motion'
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { prefersReducedMotion } from '@/lib/runtime-env'

const ENTRANCE_EASE: [number, number, number, number] = [0.21, 0.47, 0.32, 0.98]

const props = withDefaults(defineProps<{
  streaming?: boolean
  layout?: 'block' | 'inline' | 'stretch' | 'fill'
  blur?: boolean
}>(), {
  streaming: false,
  layout: 'block',
  blur: true,
})

const mountedWhileStreaming = Boolean(props.streaming)
const entering = ref(mountedWhileStreaming)
const rootEl = ref<HTMLElement | null>(null)
let stopAnimation: (() => void) | null = null

const layoutClass = computed(() => {
  if (props.layout === 'inline') return 'inline-flex shrink-0'
  if (props.layout === 'stretch') return 'inline-flex self-stretch'
  if (props.layout === 'fill') return 'flex h-full w-full min-w-0 flex-col'
  return 'w-full min-w-0'
})

function clearInlineStyles(el: HTMLElement | null) {
  if (!el) return
  el.style.removeProperty('opacity')
  el.style.removeProperty('filter')
  el.style.removeProperty('transform')
  el.style.removeProperty('will-change')
}

onMounted(() => {
  if (!mountedWhileStreaming) return
  const el = rootEl.value
  if (
    !el
    || typeof el.animate !== 'function'
    || prefersReducedMotion()
  ) {
    entering.value = false
    return
  }

  const useBlur = props.blur
  const yOffset = useBlur ? 6 : 4
  el.style.opacity = '0'
  el.style.transform = `translateY(${yOffset}px)`
  if (useBlur) {
    el.style.filter = 'blur(6px)'
    el.style.willChange = 'opacity, filter, transform'
  } else {
    el.style.willChange = 'opacity, transform'
  }

  let finished = false
  const finish = () => {
    if (finished) return
    finished = true
    entering.value = false
    clearInlineStyles(el)
  }

  const keyframes = useBlur
    ? {
        opacity: [0, 1],
        filter: ['blur(6px)', 'blur(0px)'],
        transform: ['translateY(6px)', 'translateY(0px)'],
      }
    : {
        opacity: [0, 1],
        transform: ['translateY(4px)', 'translateY(0px)'],
      }

  const controls = animate(
    el,
    keyframes,
    { duration: useBlur ? 0.36 : 0.24, ease: ENTRANCE_EASE, onComplete: finish },
  )

  stopAnimation = () => {
    controls.stop()
    finish()
  }
})

onBeforeUnmount(() => {
  stopAnimation?.()
  stopAnimation = null
})
</script>

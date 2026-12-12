<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { GitFork, Package, PackageCheck } from 'lucide-vue-next'
import { useReducedMotion } from '@/composables/useEnvironment'
import { isActive } from '@/utils/project-run'

const props = defineProps<{
  states: string[]
  collected?: number
}>()
const { t } = useI18n()
const reducedMotion = useReducedMotion()
const complete = computed(() => props.collected === props.states.length)

function connectorColor(state: string) {
  if (state === 'completed') return 'var(--accent-green)'
  if (['missingFile', 'fileBlocked', 'waiting_decision'].includes(state)) return 'var(--accent-orange)'
  if (isActive(state)) return 'var(--accent-blue)'
  if (state === 'draft') return 'var(--accent-purple)'
  if (state === 'ready') return 'var(--muted-foreground)'
  return 'var(--destructive)'
}

const links = computed(() => props.states.map((state, i) => {
  // The connectors use the same equal row tracks as the action cards.
  const y = (i + 0.5) * 100 / props.states.length
  return {
    path: `M0 50 C42 50 50 ${y} 100 ${y}`,
    active: isActive(state) && state !== 'waiting_decision',
    stroke: connectorColor(state),
  }
}))
</script>

<template>
  <div
    class="@container"
    data-project-flow
  >
    <div class="grid grid-cols-1 items-center @2xl:grid-cols-[7rem_1fr_minmax(0,3.5fr)_1fr_7rem]">
      <div class="hidden flex-col items-center gap-1.5 text-center @2xl:flex">
        <GitFork
          class="size-5 rotate-90 text-accent-purple"
          aria-hidden="true"
        />
        <span class="text-label font-medium">{{ t('projects.brief') }}</span>
        <span class="text-body text-muted-foreground">{{ t('projects.workers', { count: states.length }) }}</span>
      </div>
      <div class="col-start-1 row-start-1 grid min-w-0 grid-cols-1 auto-rows-fr gap-2.5 @2xl:col-start-3">
        <slot />
      </div>
      <svg
        v-for="side in ['input', 'output']"
        :key="side"
        viewBox="0 0 100 100"
        preserveAspectRatio="none"
        aria-hidden="true"
        class="pointer-events-none row-start-1 hidden h-full w-full self-stretch overflow-visible @2xl:block"
        :class="side === 'input' ? 'col-start-2' : 'col-start-4 -scale-x-100'"
      >
        <g
          v-for="(link, index) in links"
          :key="index"
          fill="none"
          :stroke="link.stroke"
        >
          <path
            :d="link.path"
            stroke-width="1.5"
            vector-effect="non-scaling-stroke"
            class="opacity-40"
          />
          <path
            v-if="link.active && !reducedMotion"
            :d="link.path"
            pathLength="100"
            stroke-width="2"
            stroke-linecap="round"
            stroke-dasharray="12 88"
            vector-effect="non-scaling-stroke"
          >
            <animate
              attributeName="stroke-dashoffset"
              from="0"
              :to="side === 'input' ? '-100' : '100'"
              dur="2s"
              repeatCount="indefinite"
            />
          </path>
        </g>
      </svg>
      <div class="hidden flex-col items-center gap-1.5 text-center @2xl:col-start-5 @2xl:flex">
        <PackageCheck
          v-if="complete"
          class="size-5 text-accent-green"
          aria-hidden="true"
        />
        <Package
          v-else
          class="size-5 text-muted-foreground"
          aria-hidden="true"
        />
        <span class="text-label font-medium">{{ t('projects.bundle') }}</span>
        <span class="text-body text-muted-foreground tabular-nums">
          {{ collected === undefined ? t('projects.files', { count: states.length }) : t('projects.collected', { count: collected, total: states.length }) }}
        </span>
      </div>
    </div>
  </div>
</template>

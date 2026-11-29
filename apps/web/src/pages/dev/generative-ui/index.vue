<template>
  <div class="h-dvh w-full overflow-y-auto bg-background text-foreground">
    <!-- Top sticky bench toolbar -->
    <header class="sticky top-0 z-(--z-sticky) border-b border-border-soft bg-background">
      <div class="mx-auto flex max-w-4xl flex-wrap items-center justify-between gap-3 px-6 py-3">
        <div class="flex flex-wrap items-center gap-2.5">
          <span class="text-control font-semibold">Generative UI 流式实验台</span>
          <Badge :variant="isStreaming ? 'info' : 'secondary'">
            {{ isStreaming ? (isPaused ? `已暂停 · ${completedLineCount}/${totalLineCount} 行` : `流式生成中 · ${completedLineCount}/${totalLineCount} 行`) : `已完成 · ${totalLineCount}/${totalLineCount} 行` }}
          </Badge>
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <SegmentedControl
            v-model="selectedPresetId"
            :items="presetOptions"
          />
          <SegmentedControl
            v-model="speedKey"
            :items="speedOptions"
          />
          <Button
            size="sm"
            variant="outline"
            @click="toggleTheme()"
          >
            {{ isDark ? '浅色' : '深色' }}
          </Button>
        </div>
      </div>

      <div class="mx-auto flex max-w-4xl flex-wrap items-center justify-between gap-2 border-t border-border-soft px-6 py-2">
        <div class="flex flex-wrap items-center gap-2">
          <Button
            size="sm"
            variant="default"
            @click="startReplay"
          >
            重播流式
          </Button>
          <Button
            size="sm"
            variant="secondary"
            :disabled="!isStreaming"
            @click="togglePause"
          >
            {{ isPaused ? '继续' : '暂停' }}
          </Button>
          <Button
            size="sm"
            variant="outline"
            :disabled="charCursor >= activePreset.spec.length && !isStreaming"
            @click="stepNextLine"
          >
            单步 +1 行
          </Button>
          <Button
            size="sm"
            variant="ghost"
            :disabled="!isStreaming"
            @click="finishImmediately"
          >
            直接完成
          </Button>
        </div>

        <span
          v-if="lastSentPrompt"
          class="max-w-md truncate text-caption text-muted-foreground"
        >
          最近触发追问：{{ lastSentPrompt }}
        </span>
      </div>
    </header>

    <!-- Simulated chat column with exact [data-chat-content] + .markstream-vue cascade -->
    <main class="mx-auto max-w-3xl px-6 py-10">
      <div
        data-chat-content
        class="space-y-4"
      >
        <div class="markstream-vue">
          <p class="paragraph-node text-body text-foreground leading-relaxed">
            <GenUiScriptText :text="activePreset.leadText" />
          </p>

          <ChatGenerativeUiBlock
            :key="runKey"
            :code="streamedCode"
            :streaming="isStreaming"
          />

          <p
            v-if="!isStreaming && activePreset.tailText"
            class="paragraph-node text-body text-muted-foreground leading-relaxed"
          >
            <GenUiScriptText :text="activePreset.tailText" />
          </p>
        </div>
      </div>
    </main>
  </div>
</template>

<script setup lang="ts">
// Dev-only zero-token streaming bench for Generative UI (`/dev/generative-ui`).
// Replays recorded JSONL specs using only Memoh-native catalog primitives and
// official `@json-render/directives` (`$math`, `$format`, `$concat`, `$cond`).
import { storeToRefs } from 'pinia'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { Badge, Button, SegmentedControl, toast } from '@felinic/ui'
import ChatGenerativeUiBlock from '@/components/generative-ui/chat-generative-ui-block.vue'
import { GenUiScriptText } from '@/components/generative-ui/script-text'
import {
  provideChatInlinePromptReady,
  provideChatInlinePromptSender,
  provideChatViewTarget,
} from '@/pages/home/composables/useChatViewContext'
import { useSettingsStore } from '@/store/settings'

interface BenchPreset {
  id: string
  label: string
  leadText: string
  tailText?: string
  spec: string
}

const PRESETS: BenchPreset[] = [
  {
    id: 'configurator',
    label: '云服务器配置器',
    leadText: '调整配置即可实时比较费用。估算采用示例单价，不是云厂商实时报价；底部按钮只生成预算明细，不会开通或扣费。',
    spec: [
      '{"op":"add","path":"/root","value":"page"}',
      '{"op":"add","path":"/state/unitPrice","value":"76"}',
      '{"op":"add","path":"/state/cpu","value":8}',
      '{"op":"add","path":"/state/discount","value":"0.75"}',
      '{"op":"add","path":"/elements/page","value":{"type":"Stack","props":{"gap":"lg"},"children":["calc","load-chart"]}}',
      '{"op":"add","path":"/elements/calc","value":{"type":"Card","props":{"title":"云服务器配置与成本估算","description":"单台实例 · 人民币 · 仅含 CPU 与配套内存","badge":"交互式估算","badgeTone":"neutral"},"slots":{"footer":["submit-btn"]},"children":["controls","sep","metrics"]}}',
      '{"op":"add","path":"/elements/controls","value":{"type":"Stack","props":{"gap":"md"},"children":["region","cpu","cycle"]}}',
      '{"op":"add","path":"/elements/region","value":{"type":"Segmented","props":{"label":"部署地域","value":{"$bindState":"/unitPrice"},"options":[{"value":"76","label":"杭州"},{"value":"80","label":"北京"},{"value":"125","label":"新加坡"}]},"children":[]}}',
      '{"op":"add","path":"/elements/cpu","value":{"type":"Slider","props":{"label":"CPU 核数","value":{"$bindState":"/cpu"},"min":2,"max":32,"step":2,"unit":"vCPU","help":"每增加 1 核，内存同步增加 2 GiB。"},"children":[]}}',
      '{"op":"add","path":"/elements/cycle","value":{"type":"Segmented","props":{"label":"计费周期","value":{"$bindState":"/discount"},"options":[{"value":"0.9","label":"按月付费 · 9 折"},{"value":"0.75","label":"按年付费 · 7.5 折"}]},"children":[]}}',
      '{"op":"add","path":"/elements/sep","value":{"type":"Separator","props":{},"children":[]}}',
      '{"op":"add","path":"/elements/metrics","value":{"type":"Grid","props":{"columns":"3"},"children":["m-price","m-spec","m-unit"]}}',
      '{"op":"add","path":"/elements/m-price","value":{"type":"Metric","props":{"label":"折后预估月费","value":{"$format":"currency","locale":"zh-CN","currency":"CNY","options":{"maximumFractionDigits":0},"value":{"$math":"multiply","a":{"$math":"multiply","a":{"$state":"/cpu"},"b":{"$state":"/unitPrice"}},"b":{"$state":"/discount"}}},"sub":{"$cond":{"$state":"/discount","eq":"0.75"},"$then":"按年 7.5 折摊算","$else":"按月 9 折"}},"children":[]}}',
      '{"op":"add","path":"/elements/m-spec","value":{"type":"Metric","props":{"label":"计算规格","value":{"$template":"${/cpu} vCPU"},"sub":{"$concat":[{"$math":"multiply","a":{"$state":"/cpu"},"b":2}," GiB 内存"]}},"children":[]}}',
      '{"op":"add","path":"/elements/m-unit","value":{"type":"Metric","props":{"label":"未折基准单价","value":{"$template":"¥${/unitPrice} / 核·月"},"sub":"含配套内存"},"children":[]}}',
      '{"op":"add","path":"/elements/submit-btn","value":{"type":"Button","props":{"label":"按当前配置生成开通预算明细单","variant":"primary","fullWidth":true},"on":{"press":{"action":"sendPrompt","params":{"prompt":"请按当前配置（单价 ¥{{unitPrice}}/核·月 · {{cpu}} 核 · 折扣系数 {{discount}}）生成正式开通预算明细单。","includeState":false}}},"children":[]}}',
      '{"op":"add","path":"/elements/load-chart","value":{"type":"Chart","props":{"type":"area","title":"近半年典型负载趋势","subtitle":"2026 年 5–10 月 · 月均利用率","xAxis":["5 月","6 月","7 月","8 月","9 月","10 月"],"series":[{"name":"CPU 利用率","data":[32,38,45,42,51,47]},{"name":"内存利用率","data":[48,50,54,53,59,57]}],"unit":"%","yAxisMax":100,"height":"sm","footnote":"曲线为示例工作负载，并非实例监控数据。"},"children":[]}}',
    ].join('\n'),
  },
  {
    id: 'quote',
    label: '裸根预算明细',
    leadText: '编制日期：2026 年 11 月 18 日。本单仅供预算审批，未开通实例，未产生扣费。',
    tailText: '确认配置无误后，可在云控制台下单页核对实时库存与活动折扣。',
    spec: [
      '{"op":"add","path":"/root","value":"budget"}',
      '{"op":"add","path":"/elements/budget","value":{"type":"Stack","props":{"gap":"lg"},"children":["kpis","costs","extras","scope"]}}',
      '{"op":"add","path":"/elements/kpis","value":{"type":"Grid","props":{"columns":"4"},"children":["k-total","k-save","k-spec","k-region"]}}',
      '{"op":"add","path":"/elements/k-total","value":{"type":"Metric","props":{"label":"首年预计应付","value":"¥11,250","sub":"折合 ¥937.50 / 月"},"children":[]}}',
      '{"op":"add","path":"/elements/k-save","value":{"type":"Metric","props":{"label":"年付节省金额","value":"¥3,750","sub":"按年付费 7.5 折"},"children":[]}}',
      '{"op":"add","path":"/elements/k-spec","value":{"type":"Metric","props":{"label":"实例规格","value":"10 vCPU","sub":"20 GiB 内存"},"children":[]}}',
      '{"op":"add","path":"/elements/k-region","value":{"type":"Metric","props":{"label":"部署地域","value":"新加坡","sub":"亚太东南 1"},"children":[]}}',
      '{"op":"add","path":"/elements/costs","value":{"type":"Table","props":{"title":"费用测算（人民币）","columns":[{"key":"item","label":"计费项","align":"left"},{"key":"rule","label":"计算口径","align":"left"},{"key":"amount","label":"金额","align":"right"}],"rows":[{"item":"未折月费","rule":"10 核 × ¥125.00 / 核·月","amount":"¥1,250.00"},{"item":"全年原价","rule":"¥1,250.00 × 12 个月","amount":"¥15,000.00"},{"item":"年付折扣减免","rule":"按原价 75% 计费（省 25%）","amount":"−¥3,750.00"}],"summary":{"item":"首年预计应付","rule":"一次支付全年计算资源费用","amount":"¥11,250.00"},"footnote":"本单采用年付 7.5 折；月付 9 折不适用，两种折扣不叠加。"},"children":[]}}',
      '{"op":"add","path":"/elements/extras","value":{"type":"Table","props":{"title":"未计入的按量附加项（参考价）","columns":[{"key":"item","label":"项目","align":"left"},{"key":"rule","label":"计费口径","align":"left"},{"key":"est","label":"预估月支出","align":"right"}],"rows":[{"item":"快照存储","rule":"¥0.13 / GiB·月（200 GiB）","est":"¥26.00"},{"item":"公网出流量","rule":"¥0.53 / GiB（100 GiB/月）","est":"¥53.00"},{"item":"未绑定弹性 IP","rule":"¥0.006 / 小时","est":"¥4.38"}]},"children":[]}}',
      '{"op":"add","path":"/elements/scope","value":{"type":"Callout","props":{"title":"报价说明","description":"预算仅含计算实例与配套内存，实际结算金额以云厂商订单页为准。","tone":"neutral"},"children":[]}}',
    ].join('\n'),
  },
  {
    id: 'compare',
    label: '方案对比与切换',
    leadText: '以下为三档常用套餐的月度成本与配额对比，可直接切换计费周期查看实时折算结果。',
    spec: [
      '{"op":"add","path":"/root","value":"compare-page"}',
      '{"op":"add","path":"/state/billing","value":"yearly"}',
      '{"op":"add","path":"/state/seats","value":12}',
      '{"op":"add","path":"/elements/compare-page","value":{"type":"Stack","props":{"gap":"lg"},"children":["compare","bar-chart"]}}',
      '{"op":"add","path":"/elements/compare","value":{"type":"Card","props":{"title":"团队套餐费用测算","description":"按成员数与计费周期实时换算"},"children":["controls","sep","summary-grid"]}}',
      '{"op":"add","path":"/elements/controls","value":{"type":"Stack","props":{"gap":"md"},"children":["billing-seg","seats-slider"]}}',
      '{"op":"add","path":"/elements/billing-seg","value":{"type":"Segmented","props":{"label":"计费周期","value":{"$bindState":"/billing"},"options":[{"value":"monthly","label":"按月付费"},{"value":"yearly","label":"按年付费 · 8 折"}]},"children":[]}}',
      '{"op":"add","path":"/elements/seats-slider","value":{"type":"Slider","props":{"label":"团队席位数","value":{"$bindState":"/seats"},"min":5,"max":50,"step":1,"unit":"人"},"children":[]}}',
      '{"op":"add","path":"/elements/sep","value":{"type":"Separator","props":{},"children":[]}}',
      '{"op":"add","path":"/elements/summary-grid","value":{"type":"Grid","props":{"columns":"2"},"children":["m-pro","m-team"]}}',
      '{"op":"add","path":"/elements/m-pro","value":{"type":"Metric","props":{"label":"标准版月均总价","value":{"$concat":["¥",{"$format":"number","value":{"$math":"round","a":{"$math":"multiply","a":{"$state":"/seats"},"b":{"$cond":{"$state":"/billing","eq":"yearly"},"$then":80,"$else":100}}}}]},"sub":{"$cond":{"$state":"/billing","eq":"yearly"},"$then":"¥80 / 人·月","$else":"¥100 / 人·月"}},"children":[]}}',
      '{"op":"add","path":"/elements/m-team","value":{"type":"Metric","props":{"label":"专业版月均总价","value":{"$concat":["¥",{"$format":"number","value":{"$math":"round","a":{"$math":"multiply","a":{"$state":"/seats"},"b":{"$cond":{"$state":"/billing","eq":"yearly"},"$then":160,"$else":200}}}}]},"sub":{"$cond":{"$state":"/billing","eq":"yearly"},"$then":"¥160 / 人·月","$else":"¥200 / 人·月"}},"children":[]}}',
      '{"op":"add","path":"/elements/bar-chart","value":{"type":"Chart","props":{"type":"bar","title":"各版本人均配额对比（千次调用 / 月）","xAxis":["基础版","标准版","专业版"],"series":[{"name":"标准模型","data":[50,180,450]},{"name":"推理模型","data":[10,45,140]}],"stacked":true,"height":"sm"},"children":[]}}',
    ].join('\n'),
  },
]

const presetOptions = PRESETS.map(p => ({ value: p.id, label: p.label }))
const speedOptions = [
  { value: 'slow', label: '慢放 0.4×' },
  { value: 'normal', label: '真实 1×' },
  { value: 'fast', label: '快放 2.5×' },
]

const settings = useSettingsStore()
const { theme } = storeToRefs(settings)
const isDark = computed(() => theme.value === 'dark')
function toggleTheme() {
  settings.setTheme(isDark.value ? 'light' : 'dark')
}

const selectedPresetId = ref('configurator')
const speedKey = ref<'slow' | 'normal' | 'fast'>('normal')
const runKey = ref(0)
const charCursor = ref(0)
const isStreaming = ref(true)
const isPaused = ref(false)
const lastSentPrompt = ref('')
let streamTimer: ReturnType<typeof setInterval> | null = null

const dummyTarget = ref({ botId: 'dev-bench', sessionId: 'dev-session', viewId: 'chat' })
provideChatViewTarget(dummyTarget)
provideChatInlinePromptReady(computed(() => !isStreaming.value))
provideChatInlinePromptSender(async (prompt: string) => {
  lastSentPrompt.value = prompt
  toast.success(`捕获追问：${prompt}`)
})

const activePreset = computed(() =>
  PRESETS.find(p => p.id === selectedPresetId.value) ?? PRESETS[0]!,
)

const streamedCode = computed(() =>
  activePreset.value.spec.slice(0, charCursor.value),
)

const totalLineCount = computed(() =>
  activePreset.value.spec.split('\n').filter(Boolean).length,
)

const completedLineCount = computed(() => {
  if (!isStreaming.value) return totalLineCount.value
  return Math.max(0, streamedCode.value.split('\n').length - 1)
})

function clearStreamTimer() {
  if (streamTimer !== null) {
    clearInterval(streamTimer)
    streamTimer = null
  }
}

function resolveSpeedParams(): { tickMs: number, charsPerTick: number } {
  if (speedKey.value === 'slow') return { tickMs: 55, charsPerTick: 6 }
  if (speedKey.value === 'fast') return { tickMs: 30, charsPerTick: 28 }
  return { tickMs: 40, charsPerTick: 12 }
}

function scheduleTicker() {
  clearStreamTimer()
  if (!isStreaming.value || isPaused.value) return
  const { tickMs, charsPerTick } = resolveSpeedParams()
  streamTimer = setInterval(() => {
    const full = activePreset.value.spec
    if (charCursor.value >= full.length) {
      charCursor.value = full.length
      isStreaming.value = false
      clearStreamTimer()
      return
    }
    charCursor.value = Math.min(full.length, charCursor.value + charsPerTick)
  }, tickMs)
}

function startReplay() {
  clearStreamTimer()
  runKey.value += 1
  charCursor.value = 0
  isPaused.value = false
  isStreaming.value = true
  scheduleTicker()
}

function togglePause() {
  if (!isStreaming.value) return
  isPaused.value = !isPaused.value
  if (isPaused.value) clearStreamTimer()
  else scheduleTicker()
}

function stepNextLine() {
  clearStreamTimer()
  isPaused.value = true
  const full = activePreset.value.spec
  if (!isStreaming.value) {
    runKey.value += 1
    charCursor.value = 0
    isStreaming.value = true
  }
  const nextNewline = full.indexOf('\n', charCursor.value)
  if (nextNewline === -1) {
    charCursor.value = full.length
    isStreaming.value = false
    isPaused.value = false
    return
  }
  charCursor.value = nextNewline + 1
}

function finishImmediately() {
  clearStreamTimer()
  charCursor.value = activePreset.value.spec.length
  isPaused.value = false
  isStreaming.value = false
}

watch(selectedPresetId, () => startReplay())
watch(speedKey, () => {
  if (isStreaming.value && !isPaused.value) scheduleTicker()
})
onMounted(() => startReplay())
onBeforeUnmount(() => clearStreamTimer())
</script>

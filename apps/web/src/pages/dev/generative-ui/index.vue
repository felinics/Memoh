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
  {
    id: 'memory-budget',
    label: '显存与规格核对',
    leadText: '切换量化精度与并发窗口即可实时拆解显存构成，并核对不同加速卡的适配状态与吞吐表现。',
    spec: [
      '{"op":"add","path":"/root","value":"mem-page"}',
      '{"op":"add","path":"/state/bytesPerParam","value":"1"}',
      '{"op":"add","path":"/state/ctxK","value":16}',
      '{"op":"add","path":"/elements/mem-page","value":{"type":"Stack","props":{"gap":"lg"},"children":["mem-card","throughput-bars"]}}',
      '{"op":"add","path":"/elements/mem-card","value":{"type":"Card","props":{"title":"32B 模型部署显存拆解","description":"含权重、KV 缓存与运行时预留开销","badge":"实时估算","badgeTone":"info"},"children":["mem-controls","mem-split","mem-sep","device-checks"]}}',
      '{"op":"add","path":"/elements/mem-controls","value":{"type":"Stack","props":{"gap":"md"},"children":["quant-seg","ctx-slider"]}}',
      '{"op":"add","path":"/elements/quant-seg","value":{"type":"Segmented","props":{"label":"权重精度","value":{"$bindState":"/bytesPerParam"},"options":[{"value":"2","label":"BF16 (16-bit)"},{"value":"1","label":"FP8 / INT8 (8-bit)"},{"value":"0.5","label":"AWQ (4-bit)"}]},"children":[]}}',
      '{"op":"add","path":"/elements/ctx-slider","value":{"type":"Slider","props":{"label":"并发上下文窗口","value":{"$bindState":"/ctxK"},"min":4,"max":64,"step":4,"unit":"K tokens"},"children":[]}}',
      '{"op":"add","path":"/elements/mem-split","value":{"type":"SegmentedBar","props":{"title":"总显存占用拆解","unit":"GiB","items":[{"label":"模型权重","value":{"$math":"multiply","a":32,"b":{"$state":"/bytesPerParam"}},"tone":"blue"},{"label":"KV 缓存","value":{"$math":"multiply","a":{"$state":"/ctxK"},"b":0.25},"tone":"teal"},{"label":"激活与运行时预留","value":3,"tone":"amber"}]},"children":[]}}',
      '{"op":"add","path":"/elements/mem-sep","value":{"type":"Separator","props":{},"children":[]}}',
      '{"op":"add","path":"/elements/device-checks","value":{"type":"StatusList","props":{"title":"节点显存适配检查","items":[{"$cmp":"lte","a":{"$math":"add","a":{"$math":"multiply","a":32,"b":{"$state":"/bytesPerParam"}},"b":{"$math":"add","a":{"$math":"multiply","a":{"$state":"/ctxK"},"b":0.25},"b":3}},"b":22,"$then":{"label":"24 GiB 单卡节点","sub":"工作站与轻量推理规格","meta":"¥3.2 / 小时","status":"ok","value":"可单卡运行"},"$else":{"label":"24 GiB 单卡节点","sub":"工作站与轻量推理规格","meta":"¥3.2 / 小时","status":"error","value":"超出显存上限"}},{"$cmp":"lte","a":{"$math":"add","a":{"$math":"multiply","a":32,"b":{"$state":"/bytesPerParam"}},"b":{"$math":"add","a":{"$math":"multiply","a":{"$state":"/ctxK"},"b":0.25},"b":3}},"b":44,"$then":{"label":"48 GiB 单卡节点","sub":"主流单卡生产规格","meta":"¥6.8 / 小时","status":"ok","value":"余量充足"},"$else":{"label":"48 GiB 单卡节点","sub":"主流单卡生产规格","meta":"¥6.8 / 小时","status":"warn","value":"建议压缩精度或窗口"}},{"label":"96 GiB 双卡张量并行","sub":"高并发长窗口规格","meta":"¥13.5 / 小时","status":"ok","value":"全精度可运行"}]},"children":[]}}',
      '{"op":"add","path":"/elements/throughput-bars","value":{"type":"BarList","props":{"title":"不同精度下的典型推理吞吐对比","subtitle":"单并发基准 · 数值越高越快","unit":"tok/s","series":[{"name":"首字预填充 ( ÷10 )","tone":"blue"},{"name":"持续解码","tone":"teal"}],"items":[{"label":"AWQ 4-bit","sub":"体积最小，解码带宽优势明显","values":[145,78]},{"label":"FP8 8-bit","sub":"精度与吞吐均衡","values":[138,54]},{"label":"BF16 16-bit","sub":"原始精度基线","values":[112,31]}],"footnote":"示例吞吐用于布局演示，实际表现受批次大小与互联带宽影响。"},"children":[]}}',
    ].join('\n'),
  },
  {
    id: 'svg-diagrams',
    label: '架构与权衡图',
    leadText: '矢量示意图与部署步骤直接复用同一套明暗语义色板，无硬编码色值，缩放不失真。',
    spec: [
      '{"op":"add","path":"/root","value":"diagram-page"}',
      '{"op":"add","path":"/elements/diagram-page","value":{"type":"Stack","props":{"gap":"lg"},"children":["arch-svg","curve-svg","rollout-steps"]}}',
      '{"op":"add","path":"/elements/arch-svg","value":{"type":"Svg","props":{"title":"分层网关与沙箱运行时边界","subtitle":"原生 SVG 画板直接引用主题 CSS 变量与内置箭头标记","caption":"宿主服务与工作区容器之间仅通过受控域套接字通信。","code":"<svg viewBox=\\"0 0 560 220\\"><rect x=\\"12\\" y=\\"10\\" width=\\"536\\" height=\\"200\\" rx=\\"12\\" fill=\\"var(--muted)\\" stroke=\\"var(--border-hairline)\\"/><text x=\\"28\\" y=\\"32\\" font-size=\\"12\\" font-weight=\\"600\\" fill=\\"var(--foreground)\\">平台服务平面 · 统一鉴权与会话编排</text><rect x=\\"28\\" y=\\"50\\" width=\\"156\\" height=\\"142\\" rx=\\"10\\" fill=\\"var(--accent-blue)\\" fill-opacity=\\"0.12\\" stroke=\\"var(--accent-blue)\\" stroke-opacity=\\"0.45\\"/><text x=\\"42\\" y=\\"72\\" font-size=\\"12\\" font-weight=\\"600\\" fill=\\"var(--accent-blue)\\">接入层</text><rect x=\\"42\\" y=\\"96\\" width=\\"128\\" height=\\"76\\" rx=\\"8\\" fill=\\"var(--card)\\" stroke=\\"var(--border-hairline)\\"/><text x=\\"106\\" y=\\"130\\" font-size=\\"12\\" font-weight=\\"500\\" text-anchor=\\"middle\\" fill=\\"var(--foreground)\\">路由与限流</text><text x=\\"106\\" y=\\"148\\" font-size=\\"11\\" text-anchor=\\"middle\\" fill=\\"var(--muted-foreground)\\">HTTP / Webhook</text><rect x=\\"224\\" y=\\"50\\" width=\\"308\\" height=\\"142\\" rx=\\"10\\" fill=\\"var(--accent-teal)\\" fill-opacity=\\"0.12\\" stroke=\\"var(--accent-teal)\\" stroke-opacity=\\"0.45\\"/><text x=\\"240\\" y=\\"72\\" font-size=\\"12\\" font-weight=\\"600\\" fill=\\"var(--accent-teal)\\">推理与沙箱编排层</text><rect x=\\"240\\" y=\\"96\\" width=\\"126\\" height=\\"76\\" rx=\\"8\\" fill=\\"var(--card)\\" stroke=\\"var(--border-hairline)\\"/><text x=\\"303\\" y=\\"130\\" font-size=\\"12\\" font-weight=\\"500\\" text-anchor=\\"middle\\" fill=\\"var(--foreground)\\">Agent 编排器</text><text x=\\"303\\" y=\\"148\\" font-size=\\"11\\" text-anchor=\\"middle\\" fill=\\"var(--muted-foreground)\\">记忆 + 工具流</text><rect x=\\"394\\" y=\\"96\\" width=\\"122\\" height=\\"76\\" rx=\\"8\\" fill=\\"var(--accent-orange)\\" fill-opacity=\\"0.14\\" stroke=\\"var(--accent-orange)\\" stroke-opacity=\\"0.5\\"/><text x=\\"455\\" y=\\"130\\" font-size=\\"12\\" font-weight=\\"500\\" text-anchor=\\"middle\\" fill=\\"var(--foreground)\\">隔离工作区</text><text x=\\"455\\" y=\\"148\\" font-size=\\"11\\" text-anchor=\\"middle\\" fill=\\"var(--muted-foreground)\\">受限容器环境</text><line x1=\\"170\\" y1=\\"134\\" x2=\\"238\\" y2=\\"134\\" stroke=\\"var(--accent-blue)\\" stroke-width=\\"1.5\\" marker-end=\\"url(#arrow)\\"/><text x=\\"204\\" y=\\"124\\" font-size=\\"11\\" text-anchor=\\"middle\\" fill=\\"var(--muted-foreground)\\">gRPC</text><line x1=\\"366\\" y1=\\"134\\" x2=\\"392\\" y2=\\"134\\" stroke=\\"var(--accent-teal)\\" stroke-width=\\"1.5\\" marker-start=\\"url(#arrow)\\" marker-end=\\"url(#arrow)\\"/><text x=\\"379\\" y=\\"124\\" font-size=\\"11\\" text-anchor=\\"middle\\" fill=\\"var(--muted-foreground)\\">UDS</text></svg>"},"children":[]}}',
      '{"op":"add","path":"/elements/curve-svg","value":{"type":"Svg","props":{"title":"并发批次大小与延迟 / 吞吐定性权衡","legend":[{"label":"系统总吞吐","tone":"teal"},{"label":"单请求尾延迟","tone":"amber"}],"code":"<svg viewBox=\\"0 0 480 200\\"><defs><linearGradient id=\\"tput\\" x1=\\"0\\" y1=\\"0\\" x2=\\"0\\" y2=\\"1\\"><stop offset=\\"0%\\" stop-color=\\"var(--accent-teal)\\" stop-opacity=\\"0.22\\"/><stop offset=\\"100%\\" stop-color=\\"var(--accent-teal)\\" stop-opacity=\\"0\\"/></linearGradient></defs><line x1=\\"48\\" y1=\\"164\\" x2=\\"444\\" y2=\\"164\\" stroke=\\"var(--border-hairline)\\" marker-end=\\"url(#arrow)\\"/><line x1=\\"48\\" y1=\\"164\\" x2=\\"48\\" y2=\\"24\\" stroke=\\"var(--border-hairline)\\" marker-end=\\"url(#arrow)\\"/><line x1=\\"256\\" y1=\\"28\\" x2=\\"256\\" y2=\\"164\\" stroke=\\"var(--muted-foreground)\\" stroke-dasharray=\\"4 3\\" opacity=\\"0.5\\"/><text x=\\"262\\" y=\\"40\\" font-size=\\"11\\" fill=\\"var(--muted-foreground)\\">推荐甜点区</text><path d=\\"M 56 150 C 130 92, 220 52, 432 42 L 432 164 L 56 164 Z\\" fill=\\"url(#tput)\\"/><path d=\\"M 56 150 C 130 92, 220 52, 432 42\\" fill=\\"none\\" stroke=\\"var(--accent-teal)\\" stroke-width=\\"2.25\\"/><path d=\\"M 56 146 C 180 142, 275 118, 432 34\\" fill=\\"none\\" stroke=\\"var(--accent-orange)\\" stroke-width=\\"2.25\\"/><circle cx=\\"256\\" cy=\\"63\\" r=\\"4.5\\" fill=\\"var(--accent-teal)\\"/><text x=\\"440\\" y=\\"182\\" font-size=\\"11\\" text-anchor=\\"end\\" fill=\\"var(--muted-foreground)\\">批处理并发度</text><text x=\\"58\\" y=\\"28\\" font-size=\\"11\\" fill=\\"var(--muted-foreground)\\">相对指标</text></svg>"},"children":[]}}',
      '{"op":"add","path":"/elements/rollout-steps","value":{"type":"Steps","props":{"title":"灰度上线步骤","items":[{"title":"压测基线采集","badge":"已完成","status":"done","description":"回放线上峰值请求分布，确认尾延迟阈值。"},{"title":"甜点并发参数灰度","badge":"进行中","status":"current","description":"先切入 10% 流量观察队列等待时长与缓存命中率。"},{"title":"全量切换与自动扩缩容","badge":"待执行","status":"upcoming","description":"指标稳定 24 小时后开启按队列深度弹性扩缩。"}]},"children":[]}}',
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

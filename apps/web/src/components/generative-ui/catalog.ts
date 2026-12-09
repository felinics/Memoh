import { defineCatalog } from '@json-render/core'
import { schema } from '@json-render/vue/schema'
import { z } from 'zod'

const optionSchema = z.object({ value: z.string(), label: z.string() })
const semanticToneSchema = z.enum(['neutral', 'success', 'warning', 'info', 'destructive'])
const dataToneSchema = z.enum(['neutral', 'blue', 'emerald', 'teal', 'amber', 'violet', 'rose'])

export const generativeUiCatalog = defineCatalog(schema, {
  components: {
    Card: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        description: z.string().optional(),
        badge: z.string().optional(),
        badgeTone: semanticToneSchema.optional(),
        bordered: z.boolean().optional(),
      }),
      slots: ['default', 'footer'],
    },
    Stack: {
      description: '',
      props: z.object({
        direction: z.enum(['vertical', 'horizontal']).optional(),
        gap: z.enum(['sm', 'md', 'lg']).optional(),
        align: z.enum(['start', 'center', 'end', 'stretch']).optional(),
        justify: z.enum(['start', 'center', 'end', 'between']).optional(),
        wrap: z.boolean().optional(),
      }),
      slots: ['default'],
    },
    Grid: {
      description: '',
      props: z.object({ columns: z.enum(['1', '2', '3', '4']).optional() }),
      slots: ['default'],
    },
    Separator: {
      description: '',
      props: z.object({ orientation: z.enum(['horizontal', 'vertical']).optional() }),
    },
    Text: {
      description: '',
      props: z.object({
        text: z.union([z.string(), z.number()]),
        variant: z.enum(['heading', 'subheading', 'body', 'caption', 'mono']).optional(),
        muted: z.boolean().optional(),
      }),
    },
    Metric: {
      description: '',
      props: z.object({
        label: z.string(),
        value: z.union([z.string(), z.number()]),
        sub: z.string().optional(),
        status: z.enum(['ok', 'warn', 'error']).optional(),
      }),
    },
    Badge: {
      description: '',
      props: z.object({
        label: z.string(),
        variant: z.enum(['default', 'secondary', 'success', 'warning', 'info', 'outline', 'destructive']).optional(),
      }),
    },
    Callout: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        description: z.string().optional(),
        tone: z.enum(['neutral', 'warning', 'destructive']).optional(),
        bare: z.boolean().optional(),
      }),
    },
    Progress: {
      description: '',
      props: z.object({
        label: z.string().optional(),
        value: z.number(),
        valueLabel: z.string().optional(),
      }),
    },
    Table: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        columns: z.array(z.object({ key: z.string(), label: z.string(), align: z.enum(['left', 'center', 'right']).optional() })).min(1),
        rows: z.array(z.record(z.string(), z.unknown())),
        summary: z.record(z.string(), z.unknown()).optional(),
        footnote: z.string().optional(),
      }),
    },
    Chart: {
      description: '',
      props: z.object({
        type: z.enum(['bar', 'line', 'area', 'pie']),
        orientation: z.enum(['vertical', 'horizontal']).optional(),
        title: z.string().optional(),
        subtitle: z.string().optional(),
        xAxis: z.array(z.string()).optional(),
        series: z.array(z.object({ name: z.string(), data: z.array(z.number()) })).min(1),
        stacked: z.boolean().optional(),
        height: z.enum(['sm', 'md', 'lg']).optional(),
        unit: z.string().optional(),
        yAxisMin: z.number().optional(),
        yAxisMax: z.number().optional(),
        footnote: z.string().optional(),
      }),
    },
    BarList: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        subtitle: z.string().optional(),
        items: z.array(z.object({
          label: z.string(),
          value: z.number().optional(),
          valueLabel: z.string().optional(),
          values: z.array(z.number()).optional(),
          valueLabels: z.array(z.string()).optional(),
          sub: z.string().optional(),
          tone: dataToneSchema.optional(),
        })).min(1),
        series: z.array(z.object({ name: z.string(), tone: dataToneSchema.optional() })).optional(),
        max: z.number().optional(),
        unit: z.string().optional(),
        sort: z.enum(['none', 'desc', 'asc']).optional(),
        footnote: z.string().optional(),
      }),
    },
    SegmentedBar: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        subtitle: z.string().optional(),
        items: z.array(z.object({ label: z.string(), value: z.number(), valueLabel: z.string().optional(), tone: dataToneSchema.optional() })).min(1),
        total: z.number().optional(),
        unit: z.string().optional(),
        showPercent: z.boolean().optional(),
        footnote: z.string().optional(),
      }),
    },
    StatusList: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        subtitle: z.string().optional(),
        items: z.array(z.object({
          label: z.string(),
          value: z.union([z.string(), z.number()]),
          sub: z.string().optional(),
          meta: z.string().optional(),
          status: z.enum(['ok', 'warn', 'error', 'info', 'neutral']).optional(),
        })).min(1),
        divided: z.boolean().optional(),
        footnote: z.string().optional(),
      }),
    },
    Steps: {
      description: '',
      props: z.object({
        title: z.string().optional(),
        subtitle: z.string().optional(),
        items: z.array(z.object({
          title: z.string(),
          description: z.string().optional(),
          badge: z.string().optional(),
          status: z.enum(['done', 'current', 'upcoming', 'warn']).optional(),
        })).min(1),
      }),
    },
    Svg: {
      description: '',
      props: z.object({
        code: z.string(),
        viewBox: z.string().optional(),
        title: z.string().optional(),
        subtitle: z.string().optional(),
        caption: z.string().optional(),
        label: z.string().optional(),
        maxWidth: z.number().optional(),
        framed: z.boolean().optional(),
        legend: z.array(z.object({ label: z.string(), tone: dataToneSchema.optional() })).optional(),
      }),
    },
    Tabs: {
      description: '',
      props: z.object({
        items: z.array(optionSchema).min(1),
        value: z.string().optional(),
        defaultValue: z.string().optional(),
      }),
    },
    Accordion: {
      description: '',
      props: z.object({
        items: z.array(z.object({ value: z.string(), title: z.string(), content: z.string().optional() })).min(1),
        type: z.enum(['single', 'multiple']).optional(),
        defaultValue: z.union([z.string(), z.array(z.string())]).optional(),
      }),
    },
    Button: {
      description: '',
      props: z.object({
        label: z.string(),
        variant: z.enum(['primary', 'secondary', 'outline', 'ghost', 'destructive']).optional(),
        size: z.enum(['sm', 'default']).optional(),
        disabled: z.boolean().optional(),
        fullWidth: z.boolean().optional(),
      }),
    },
    Segmented: {
      description: '',
      props: z.object({
        label: z.string().optional(),
        options: z.array(optionSchema).min(2),
        value: z.string().optional(),
        help: z.string().optional(),
      }),
    },
    Slider: {
      description: '',
      props: z.object({
        label: z.string().optional(),
        value: z.number().optional(),
        min: z.number().optional(),
        max: z.number().optional(),
        step: z.number().optional(),
        unit: z.string().optional(),
        help: z.string().optional(),
      }),
    },
    Input: {
      description: '',
      props: z.object({
        label: z.string().optional(),
        value: z.union([z.string(), z.number()]).optional(),
        placeholder: z.string().optional(),
        type: z.enum(['text', 'email', 'number']).optional(),
        help: z.string().optional(),
      }),
    },
    Select: {
      description: '',
      props: z.object({
        label: z.string().optional(),
        value: z.string().optional(),
        placeholder: z.string().optional(),
        options: z.array(optionSchema).min(1),
        help: z.string().optional(),
      }),
    },
    Switch: {
      description: '',
      props: z.object({
        label: z.string(),
        description: z.string().optional(),
        checked: z.boolean().optional(),
      }),
    },
  },
  actions: {
    sendPrompt: {
      description: '',
      params: z.object({ prompt: z.string(), includeState: z.boolean().optional(), statePaths: z.array(z.string()).optional() }),
    },
    copyText: { description: '', params: z.object({ text: z.string() }) },
    openUrl: { description: '', params: z.object({ url: z.string() }) },
  },
})

export type GenerativeUiCatalog = typeof generativeUiCatalog

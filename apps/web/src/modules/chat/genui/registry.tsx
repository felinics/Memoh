// Adapted from Cloud 31758ab9, components/generative-ui/registry.ts and gen-ui-stream-reveal.vue.
import { createDirectiveRegistry, resolveAction, resolveActionParam, type StateModel } from '@json-render/core'
import { immutableSetByPath } from '@json-render/core/store-utils'
import {
  defineRegistry, useStateStore, type ComponentRegistry, type ComponentRenderProps,
} from '@json-render/react'
import { createContext, useContext, useState, type ReactNode } from 'react'
import { motion, useReducedMotion } from 'motion/react'
import { parseSafeHttpUrl } from '@memohai/core/host'
import { getBrowserHost } from '@/infra/browser-host'
import { generativeUiCatalog } from './catalog'
import { controlComponents } from './controls'
import { displayComponents } from './display'
import {
  composeActionPrompt, generativeUiDirectives, hasForbiddenPointerSegment, normalizeJsonPointer,
} from './spec-stream'

export const PromptReady = createContext(false)

export function resolveSafeExternalUrl(rawUrl: unknown): string | null {
  if (typeof rawUrl !== 'string') return null
  const trimmed = rawUrl.trim()
  if (!trimmed) return null
  try {
    return parseSafeHttpUrl(trimmed, 'INVALID_EXTERNAL_URL')
  }
  catch {
    return null
  }
}

const directives = createDirectiveRegistry(generativeUiDirectives)

function previewPrompt(element: ComponentRenderProps['element'], state: StateModel): string | null {
  const press = element.on?.press
  if (!press) return null
  const actions = Array.isArray(press) ? press : [press]
  if (!actions.some(item => item.action === 'sendPrompt')) return null

  // Mirror the renderer's ordered actions on a private snapshot. A preset
  // applied before sendPrompt must also appear in the button's preview.
  let current = state
  for (const action of actions) {
    const params = Object.fromEntries(Object.entries(action.params ?? {}).map(([key, value]) =>
      [key, resolveActionParam(value, { stateModel: current, directives })],
    ))
    const resolved = resolveAction({ ...action, params }, current).params
    if (action.action === 'sendPrompt') {
      return composeActionPrompt({
        prompt: typeof resolved.prompt === 'string' ? resolved.prompt : '',
        includeState: resolved.includeState === true,
        statePaths: Array.isArray(resolved.statePaths) ? resolved.statePaths : undefined,
      }, current)
    }
    if (action.action === 'setState' && typeof resolved.statePath === 'string') {
      const path = normalizeJsonPointer(resolved.statePath)
      if (path !== '/' && !hasForbiddenPointerSegment(path)) current = immutableSetByPath(current, path, resolved.value)
    }
  }
  return null
}

function PromptButton({ component: Button, ...props }: ComponentRenderProps & {
  component: ComponentRegistry[string]
}) {
  const { state } = useStateStore()
  const ready = useContext(PromptReady)
  const preview = previewPrompt(props.element, state)
  if (preview === null) return <Button {...props} />
  const blocked = !preview || preview.startsWith('/')
  const buttonProps = {
    ...props.element.props,
    disabled: props.element.props.disabled === true || !ready || blocked,
    title: blocked ? undefined : preview,
  }
  return <Button {...props} element={{ ...props.element, props: buttonProps }} />
}

function StreamReveal({ loading, element, children }: ComponentRenderProps) {
  // Keep the same host after streaming ends so focused controls retain their state.
  const [enter] = useState(Boolean(loading))
  const reduced = useReducedMotion()
  if (!enter || reduced) return children
  const card = element.type === 'Card'
  const inline = element.type === 'Badge' || (element.type === 'Button' && !element.props.fullWidth)
  const vertical = element.type === 'Separator' && element.props.orientation === 'vertical'
  const Host = inline ? motion.span : motion.div
  return (
    <Host
      className={inline ? 'inline-flex shrink-0' : vertical ? 'inline-flex self-stretch' :
        card ? 'flex h-full w-full min-w-0 flex-col' : 'w-full min-w-0'}
      initial={{ opacity: 0, y: card ? 4 : 6, filter: card ? undefined : 'blur(6px)' }}
      animate={{ opacity: 1, y: 0, filter: card ? undefined : 'blur(0px)' }}
      transition={{ duration: card ? 0.24 : 0.36, ease: [0.21, 0.47, 0.32, 0.98] }}
    >
      {children}
    </Host>
  )
}

interface ActionCallbacks {
  sendPrompt: (prompt: string) => void
  copyText: (text: string) => Promise<void>
}

export function createGenerativeUiRegistry(callbacks: ActionCallbacks) {
  const defined = defineRegistry(generativeUiCatalog, {
    components: { ...displayComponents, ...controlComponents },
    actions: {
      sendPrompt: async (params, _setState, state) => {
        if (!params) return
        const prompt = composeActionPrompt(params, state)
        if (prompt && !prompt.startsWith('/')) callbacks.sendPrompt(prompt)
      },
      copyText: async (params) => {
        if (typeof params?.text === 'string' && params.text) await callbacks.copyText(params.text)
      },
      openUrl: async (params) => {
        const url = resolveSafeExternalUrl(params?.url)
        if (url) await getBrowserHost().openExternal(url)
      },
    },
  })
  for (const [name, Component] of Object.entries(defined.registry)) {
    if (name === 'Stack' || name === 'Grid') continue
    defined.registry[name] = function RevealedElement(props: ComponentRenderProps): ReactNode {
      return (
        <StreamReveal {...props}>
          {name === 'Button'
            ? <PromptButton component={Component} {...props} />
            : <Component {...props} />}
        </StreamReveal>
      )
    }
  }
  return defined
}

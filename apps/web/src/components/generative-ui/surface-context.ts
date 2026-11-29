import { defineComponent, inject, provide, type InjectionKey, type Ref } from 'vue'

export const GENERATIVE_UI_INSIDE_CARD_KEY: InjectionKey<boolean> = Symbol('generative-ui:inside-card')
export const GENERATIVE_UI_INSIDE_CONTAINER_KEY: InjectionKey<boolean> = Symbol('generative-ui:inside-container')

export interface GenerativeUiElementHost {
  fieldId: string
  setState: (path: string, value: unknown) => void
  isInputFocused: Ref<boolean>
  inputDraft: Ref<string>
  focusInputDraft: (currentValue: unknown) => void
  updateInputDraft: (raw: string, isNumber: boolean, bindingPath?: string) => boolean
  blurInputDraft: (currentValue: unknown) => void
}

export const GENERATIVE_UI_ELEMENT_HOST_KEY: InjectionKey<GenerativeUiElementHost> = Symbol('generative-ui:element-host')

export function useInsideGenerativeUiCard(): boolean {
  return inject(GENERATIVE_UI_INSIDE_CARD_KEY, false)
}

export function useInsideGenerativeUiContainer(): boolean {
  return inject(GENERATIVE_UI_INSIDE_CONTAINER_KEY, false)
}

export function useGenerativeUiElementHost(): GenerativeUiElementHost | null {
  return inject(GENERATIVE_UI_ELEMENT_HOST_KEY, null)
}

export const GenerativeUiScope = defineComponent({
  name: 'GenerativeUiScope',
  props: {
    card: {
      type: Boolean,
      default: false,
    },
  },
  setup(props, { slots }) {
    if (props.card) {
      provide(GENERATIVE_UI_INSIDE_CARD_KEY, true)
    }
    provide(GENERATIVE_UI_INSIDE_CONTAINER_KEY, true)
    return () => slots.default?.()
  },
})

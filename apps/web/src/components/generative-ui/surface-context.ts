import { defineComponent, inject, provide, type InjectionKey } from 'vue'

export const GENERATIVE_UI_INSIDE_CARD_KEY: InjectionKey<boolean> = Symbol('generative-ui:inside-card')

export interface GenerativeUiElementHost {
  fieldId: string
  setState: (path: string, value: unknown) => void
}

export const GENERATIVE_UI_ELEMENT_HOST_KEY: InjectionKey<GenerativeUiElementHost> = Symbol('generative-ui:element-host')

export function useInsideGenerativeUiCard(): boolean {
  return inject(GENERATIVE_UI_INSIDE_CARD_KEY, false)
}

export function useGenerativeUiElementHost(): GenerativeUiElementHost | null {
  return inject(GENERATIVE_UI_ELEMENT_HOST_KEY, null)
}

export const GenerativeUiScope = defineComponent({
  name: 'GenerativeUiScope',
  setup(_props, { slots }) {
    provide(GENERATIVE_UI_INSIDE_CARD_KEY, true)
    return () => slots.default?.()
  },
})

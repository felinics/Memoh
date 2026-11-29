import { defineComponent, inject, provide, type InjectionKey } from 'vue'

export const GENERATIVE_UI_INSIDE_CARD_KEY: InjectionKey<boolean> = Symbol('generative-ui:inside-card')
export const GENERATIVE_UI_INSIDE_CONTAINER_KEY: InjectionKey<boolean> = Symbol('generative-ui:inside-container')

export function useInsideGenerativeUiCard(): boolean {
  return inject(GENERATIVE_UI_INSIDE_CARD_KEY, false)
}

export function useInsideGenerativeUiContainer(): boolean {
  return inject(GENERATIVE_UI_INSIDE_CONTAINER_KEY, false)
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

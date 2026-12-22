import { clsx, type ClassValue } from 'clsx'
import { extendTailwindMerge } from 'tailwind-merge'

const twMerge = extendTailwindMerge({
  extend: {
    theme: {
      radius: ['item', 'control', 'inset', 'panel', 'card', 'dialog', 'modal'],
    },
  },
})

/** Compose Tailwind utility classes with conflict resolution (including custom @theme radii). */
export function cn(...inputs: ClassValue[]): string {
  return twMerge(clsx(inputs))
}

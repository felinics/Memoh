import type { AccessPolicy } from '../types'

export const ossAccessPolicy: AccessPolicy = {
  async evaluate() {
    return { kind: 'allow' }
  },
}

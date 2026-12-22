import { normalizeRoutePath } from './return-to'

function escapeRegex(literal: string): string {
  return literal.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

function matchesRouteSegment(patternSeg: string, pathSeg: string): boolean {
  if (patternSeg === pathSeg) return true
  if (patternSeg.startsWith('$') && patternSeg.length > 1) {
    return pathSeg.length > 0
  }
  if (patternSeg.includes('{$')) {
    const regexSource = patternSeg
      .split(/(\{\$[a-zA-Z0-9_]+\})/g)
      .map((part) => (/^\{\$[a-zA-Z0-9_]+\}$/.test(part) ? '[^/]+' : escapeRegex(part)))
      .join('')
    return new RegExp(`^${regexSource}$`).test(pathSeg)
  }
  return false
}

export function matchesRoutePattern(pattern: string, normalizedPathname: string): boolean {
  const normalizedPattern = normalizeRoutePath(pattern)
  if (normalizedPattern === normalizedPathname) return true

  const patternSegments = normalizedPattern.split('/').filter(Boolean)
  const pathSegments = normalizedPathname.split('/').filter(Boolean)

  if (patternSegments[patternSegments.length - 1] === '$') {
    const prefixSegments = patternSegments.slice(0, -1)
    if (pathSegments.length < prefixSegments.length) return false
    return prefixSegments.every((seg, idx) => matchesRouteSegment(seg, pathSegments[idx]!))
  }

  if (patternSegments.length !== pathSegments.length) return false
  return patternSegments.every((seg, idx) => matchesRouteSegment(seg, pathSegments[idx]!))
}

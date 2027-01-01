// An empty origin is intentional for a portable build. The serving deployment
// fills it in.
export function buildTargetHref(origin: string, key: string): string {
  return `${origin.replace(/\/+$/, '')}/?target=${encodeURIComponent(key)}`
}

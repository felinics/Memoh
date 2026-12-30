// An empty origin is intentional for a portable build. The serving deployment
// fills it in. Only links that explicitly name a Bot supply a path.
export function buildTargetHref(origin: string, key: string, path = '/'): string {
  return `${origin.replace(/\/+$/, '')}${path}?target=${encodeURIComponent(key)}`
}

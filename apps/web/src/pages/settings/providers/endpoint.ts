export function isLocalEndpoint(value: string) {
  const url = URL.parse(value)
  return !!url && ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname)
}

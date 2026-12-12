import { defaultTreeAdapter, html, parse, serialize, type DefaultTreeAdapterTypes } from 'parse5'
import type { ReviewedFile } from './delivery'

// Parse without a browsing context so unreviewed markup never requests assets
// from the host. HtmlPreview adds the app's normal script-free iframe sandbox.
const policy = '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; style-src \'unsafe-inline\' data:; img-src data:; font-src data:; form-action \'none\'; base-uri \'none\'">'
const omit = new Set(['script', 'iframe', 'frame', 'frameset', 'object', 'embed', 'base', 'meta', 'template', 'noscript', 'portal', 'audio', 'video', 'source'])
const attributes = new Set(['class', 'id', 'style', 'dir', 'lang', 'width', 'height', 'type', 'checked', 'selected', 'open', 'disabled', 'placeholder', 'alt', 'colspan', 'rowspan'])

export function staticPreview(entry: ReviewedFile, files: ReviewedFile[]) {
  const doc = parse(entry.content)
  const styles = new Map(files.filter(file => /\.css$/i.test(file.filename)).map(file => [file.filename, file.content]))
  let nodes = 0
  function clean(parent: DefaultTreeAdapterTypes.ParentNode, depth: number) {
    if (depth > 96) throw new Error('Preview exceeds the nesting limit')
    parent.childNodes = parent.childNodes.filter((node) => {
      if (++nodes > 12000) throw new Error('Preview exceeds the node limit')
      if (!defaultTreeAdapter.isElementNode(node)) return defaultTreeAdapter.isTextNode(node)
      if (node.namespaceURI !== html.NS.HTML || omit.has(node.tagName)) return false
      if (node.tagName === 'link') {
        const attr = (key: string) => node.attrs.find(item => item.name === key)?.value
        if (attr('rel')?.toLowerCase() !== 'stylesheet') return false
        const filename = attr('href')?.replace(/^\.\//, '') ?? ''
        const css = styles.get(filename)
        if (!css) return false
        // A data stylesheet cannot escape into the surrounding HTML. Consume
        // each entry once so repeated links cannot amplify a 1 MiB file.
        styles.delete(filename)
        node.attrs = [
          { name: 'rel', value: 'stylesheet' },
          { name: 'href', value: 'data:text/css;charset=utf-8,' + encodeURIComponent(css) },
        ]
        return true
      }
      node.attrs = node.attrs.filter(attr => attributes.has(attr.name) || attr.name.startsWith('data-'))
      if (node.tagName === 'body') node.attrs.push({ name: 'inert', value: '' })
      clean(node, depth + 1)
      return true
    })
  }
  clean(doc, 0)
  return policy + serialize(doc)
}

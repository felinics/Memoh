import { describe, expect, it } from 'vitest'
import type { ReviewedFile } from './delivery'
import { staticPreview } from './static-preview'

function file(filename: string, content: string): ReviewedFile {
  return { filename, content, run_id: filename, size: content.length, sha256: 'digest' }
}

describe('static project page review', () => {
  it('binds a collected stylesheet once even when it contains markup-like text', () => {
    const page = file('index.html', '<link href="./main.css" rel="stylesheet"><link rel="stylesheet" href="main.css"><h1 id="title">Hi</h1>')
    const style = file('main.css', 'h1::after { content: "</style>" }')
    const doc = new DOMParser().parseFromString(staticPreview(page, [page, style]), 'text/html')
    expect(doc.querySelector('#title')?.textContent).toBe('Hi')
    expect(doc.querySelectorAll('link')).toHaveLength(1)
    expect(doc.querySelector('link')?.getAttribute('href')).toBe('data:text/css;charset=utf-8,' + encodeURIComponent(style.content))
    expect(doc.body.hasAttribute('inert')).toBe(true)
  })

  it('drops active content, navigation and remote resource attributes before rendering', () => {
    const page = file('index.html', `
      <base href="https://example.com/">
      <meta http-equiv="refresh" content="1">
      <link rel="stylesheet" href="https://example.com/style.css">
      <link rel="stylesheet" href="missing.css">
      <script src="app.js"></script><iframe></iframe>
      <button autofocus onclick="noop()">button</button>
      <a href="https://example.com/">link</a><img src="https://example.com/image">`)
    const doc = new DOMParser().parseFromString(staticPreview(page, [page]), 'text/html')
    expect(doc.querySelectorAll('link, script, iframe, base, [onclick], [autofocus], [href], [src]')).toHaveLength(0)
    expect(doc.querySelectorAll('meta')).toHaveLength(1)
    expect(doc.querySelector('meta')?.getAttribute('content')).toContain('default-src \'none\'')
  })

  it('bounds depth before serialization', () => {
    const doc = file('index.html', '<div>'.repeat(150))
    expect(() => staticPreview(doc, [doc])).toThrow('nesting limit')
  })
})

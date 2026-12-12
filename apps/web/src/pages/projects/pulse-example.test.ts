import { expect, it } from 'vitest'
import { pulseExample } from './pulse-example'

it.each([['zh-CN', '开始'], ['ja', '開始'], ['en', 'Start']])('only embeds the reviewed offline project for %s', (locale, start) => {
  const result = pulseExample(locale!)
  expect(result.files.map(item => item.filename)).toEqual(['index.html', 'style.css', 'app.js'])
  expect(result.document).toContain(`>${start}</button>`)
  expect(result.files[1]!.content).toContain('data:image/svg+xml,%3Csvg')
  expect(result.document).not.toContain('./sunset.svg')
  expect(result.document).toContain(result.files[2]!.content)
  expect(result.document).toContain('default-src \'none\'')
  expect(result.document).not.toMatch(/<link |<script src=/)
  expect(pulseExample('anything else')).toEqual(pulseExample('en'))
})

import { describe, expect, it } from 'vitest'
import { formatDuration, timeline } from './timing'

const span = (start: number, end: number) => ({ name: 'A', filename: 'out.js', active: false, start, end })

describe('run timeline', () => {
  it('reports three sessions without triple-counting the shared interval', () => {
    const result = timeline([span(20, 70), span(0, 100), span(10, 80)])
    expect(result).toMatchObject({ elapsed: 100, overlap: 70, peak: 3 })
    expect(result?.rows[0]).toMatchObject({ offset: 20, width: 50 })
  })

  it('never turns abutting runs or a retry gap into concurrent work', () => {
    expect(timeline([span(40, 50), span(10, 20), span(20, 30)])).toMatchObject({ elapsed: 40, overlap: 0, peak: 1 })
    expect(timeline([span(0, 1), span(0, 1), span(5, 9), span(6, 9)])).toMatchObject({ elapsed: 9, overlap: 4, peak: 2 })
  })

  it('ignores incomplete timestamps, clock skew and zero-width intervals', () => {
    expect(timeline([])).toBeNull()
    expect(timeline([span(NaN, 20), span(0, NaN), span(2, 1), span(1, 1)])).toBeNull()
    expect(formatDuration(7199000)).toBe('1:59:59')
    expect(formatDuration(61000)).toBe('1:01')
    expect(formatDuration(-5000)).toBe('0:00')
  })
})

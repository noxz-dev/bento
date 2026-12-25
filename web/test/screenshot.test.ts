import { expect, it } from 'vitest'
import { attempts } from '../src/screenshot.ts'

it('makes a picture smaller, never larger, and keeps its shape', () => {
  const wide = attempts(4800, 1200)
  expect(wide[0]).toEqual({ width: 2400, height: 600, quality: 0.85 })
  expect(wide.map((a) => a.width)).toEqual([2400, 2000, 1600, 1200, 800])
  expect(attempts(390, 844).slice(0, 3).map((a) => a.width)).toEqual([390, 390, 390])
  expect(attempts(9000, 1).at(-1)!.height).toBe(1)
})

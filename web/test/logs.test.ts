import { expect, it } from 'vitest'
import type { LogLine, LogPage } from '../src/api.ts'
import { appendPage, emptyLog, matches, prependPage } from '../src/logs.ts'

const line = (at: string, text: string, stream: LogLine['stream'] = 'stdout'): LogLine => ({ at: `2026-01-01T00:00:${at}Z`, stream, text })
const page = (id: string, ...lines: LogLine[]): LogPage => ({
  instance: { id, env: 'e', component: 'api', revision: 1, host: 'h', started_at: '' }, lines, truncated: false,
})
const texts = (v: ReturnType<typeof appendPage>) => v.rows.map((r) => r.text)

it('does not double the lines a follow-up read returns again', () => {
  const first = appendPage(emptyLog, page('a', line('01', 'x'), line('02', 'y')))
  const next = appendPage(first, page('a', line('02', 'y'), line('02', 'z'), line('03', 'w')))
  expect(texts(next)).toEqual(['x', 'y', 'z', 'w'])
})
it('keeps equal lines of one instant when there is one more of them', () => {
  const first = appendPage(emptyLog, page('a', line('02', 'y')))
  expect(texts(appendPage(first, page('a', line('02', 'y'), line('02', 'y'))))).toEqual(['y', 'y'])
})
it('returns the same view when nothing is new', () => {
  const first = appendPage(emptyLog, page('a', line('01', 'x')))
  expect(appendPage(first, page('a', line('01', 'x')))).toBe(first)
})
it('learns that the container ended, also without a last line', () => {
  const first = appendPage(emptyLog, page('a', line('01', 'x')))
  const last = page('a', line('01', 'x'))
  const ended = appendPage(first, { ...last, instance: { ...last.instance, ended_at: '2026-01-01T00:01:00Z' } })
  expect(ended.instance!.ended_at).toBe('2026-01-01T00:01:00Z')
  expect(ended.rows).toBe(first.rows)
})
it('continues with a new container and says where it begins', () => {
  const first = appendPage(emptyLog, page('a', line('05', 'old')))
  const next = appendPage(first, page('b', line('04', 'boot'), line('06', 'ready')))
  expect(next.rows.map((r) => [r.instance, r.text])).toEqual([['a', 'old'], ['b', 'boot'], ['b', 'ready']])
  expect(next.instance!.id).toBe('b')
})
it('keeps the newest lines and says that older ones are gone', () => {
  const many = Array.from({ length: 5001 }, (_, i) => line('01', String(i)))
  const view = appendPage(emptyLog, page('a', ...many))
  expect(view.rows).toHaveLength(5000)
  expect(view.rows.at(-1)!.text).toBe('5000')
  expect(view.dropped).toBe(true)
})
it('filters by text and stream', () => {
  const row = { ...line('01', 'Connection REFUSED', 'stderr'), instance: 'a' }
  expect(matches(row, 'refused', 'stderr')).toBe(true)
  expect(matches(row, 'accepted', '')).toBe(false)
  expect(matches({ ...row, stream: 'stdout' }, '', 'stderr')).toBe(false)
})
it('puts older lines in front and keeps them while new ones arrive', () => {
  const shown = appendPage(emptyLog, { ...page('a', line('05', 'x'), line('06', 'y')), truncated: true })
  const older = prependPage(shown, page('a', line('03', 'v'), line('05', 'w'), line('05', 'x')))
  expect(texts(older)).toEqual(['v', 'w', 'x', 'y'])
  expect(older.dropped).toBe(false)
  expect(texts(appendPage(older, page('a', line('06', 'y'), line('07', 'z'))))).toEqual(['v', 'w', 'x', 'y', 'z'])
})
it('keeps older lines of the same millisecond', () => {
  const shown = appendPage(emptyLog, page('a', line('00.1239', 'c')))
  const older = prependPage(shown, page('a', line('00.12', 'a'), line('00.1231', 'b'), line('00.1239', 'c')))
  expect(texts(older)).toEqual(['a', 'b', 'c'])
})

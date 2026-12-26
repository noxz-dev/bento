import { expect, it } from 'vitest'
import type { JobTests, ReportCase } from '../src/api.ts'
import { shortName } from '../src/reports.ts'
import {
  arrange, chunk, fact, filterCounts, headline, isFlaky, openAtFirst, output, pick, rangeAround, rangeAtFirst, readView, slowerBy, viewQuery, type Show, type View,
} from '../src/testReport.ts'

const test = (name: string, over: Partial<ReportCase> = {}): ReportCase => ({ class: 's', name, result: 'passed', ...over })
const names = (cases: ReportCase[]) => cases.map((c) => c.name).join(' ')
const view = (over: Partial<View> = {}): View => ({ text: '', show: 'all', sort: 'failed', ...over })

it('calls a test slower only when it passed in both places and the difference is more than noise', () => {
  const by = (seconds: number | undefined, main_seconds: number | undefined, over: Partial<ReportCase> = {}) => slowerBy(test('a', { main: 'passed', seconds, main_seconds, ...over }))
  expect(by(3, 1)).toBe(2)
  expect(by(3, 2)).toBe(1) // just enough of both
  expect(by(0.9, 0.01)).toBeUndefined() // 90 times as long, but nobody waits for it
  expect(by(41, 40)).toBeUndefined() // a second of forty
  expect(by(1, 5)).toBeUndefined()
  expect(by(1, 0)).toBe(1)
  expect(by(undefined, 1)).toBeUndefined()
  expect(by(9, undefined)).toBeUndefined()
  expect(by(30, 1, { result: 'failed' })).toBeUndefined() // it waited until it gave up
  expect(by(30, 1, { main: 'failed' })).toBeUndefined()
})

const cases = [
  test('fine', { main: 'passed', other: 'passed' }),
  test('Broken', { result: 'failed', main: 'passed', other: 'failed', message: 'no stock' }),
  test('shaky', { result: 'failed', main: 'passed', other: 'passed' }),
  test('shaky the other way', { main: 'passed', other: 'failed' }),
  test('added', { main: 'absent', other: 'passed' }),
  test('left out', { class: undefined, result: 'skipped', main: 'skipped', other: 'skipped' }),
  test('slow', { main: 'passed', other: 'passed', seconds: 9, main_seconds: 1 }),
]
const report = (over: Partial<JobTests> = {}) => ({ cases, runs: ['1', '2'], main: {}, ...over }) as JobTests

it('filters by what the run, main and the other run say', () => {
  const shown = (show: Show, text = '') => names(pick(cases, { show, text }))
  expect(shown('failed')).toBe('Broken shaky')
  expect(shown('flaky')).toBe('shaky shaky the other way')
  expect(shown('new')).toBe('added')
  expect(shown('skipped')).toBe('left out')
  expect(shown('slower')).toBe('slow')
  expect(shown('all', '  STOCK s ')).toBe('Broken')
  expect(shown('failed', 'shaky')).toBe('shaky')
  expect(shown('all', '.*')).toBe('')
  expect(isFlaky(test('a', { result: 'failed', other: 'skipped' }))).toBe(false)
})

it('counts for each filter, and has none where there is nothing to compare with', () => {
  expect(filterCounts(report())).toEqual({ all: 7, failed: 2, flaky: 2, new: 1, skipped: 1, slower: 1 })
  expect(filterCounts(report({ main: undefined, runs: [] }))).toEqual({ all: 7, failed: 2, skipped: 1 })
})

it('keeps the view in the address and leaves out what stands for itself', () => {
  const full = view({ text: 'a & b', show: 'flaky', sort: 'slowest', open: { suite: 'x › y', test: 'z?' } })
  expect(readView(viewQuery(full))).toEqual(full)
  expect(Object.values(viewQuery(view())).filter((v) => v !== undefined)).toEqual([])
  expect(readView({})).toEqual({ ...view(), open: undefined })
  expect(readView({ q: ['a', 'b'], show: 'everything', sort: 'constructor', suite: 'only' })).toEqual({ ...view(), open: undefined })
  expect(readView({ test: 'no suite' }).open).toEqual({ suite: '', test: 'no suite' })
})

it('groups by suite, with failures first unless the order of the report is wanted', () => {
  const all = [test('a', { class: 'x', seconds: 1 }), test('b', { class: 'y' }), test('c', { class: 'y', result: 'failed', seconds: 5 }), test('d', { class: 'x', seconds: 2 }), test('e', { class: undefined, result: 'skipped' })]
  const said = (sort: View['sort']) => arrange(all, sort).map((g) => `${g.name}: ${names(g.cases)}`)
  expect(said('failed')).toEqual(['y: c b', 'x: a d', ': e'])
  expect(said('report')).toEqual(['x: a d', 'y: b c', ': e'])
  expect(said('slowest')).toEqual(['undefined: c d a b e'])
  expect(arrange(all, 'failed')[1]).toMatchObject({ failed: 0, skipped: 0, seconds: 3 })
  expect(arrange(all, 'failed')[2]!.seconds).toBeUndefined()
  expect(arrange([], 'slowest')).toEqual([])
})

it('opens the suites with failures first, and never draws thousands of rows', () => {
  const many = (suites: number, each: number, failed: (s: number) => boolean) => arrange(Array.from({ length: suites * each }, (_, i) => {
    const s = Math.floor(i / each)
    return test(`t${i}`, { class: `s${s}`, result: failed(s) && i % each === each - 1 ? 'failed' : 'passed' })
  }), 'failed')
  expect(openAtFirst(many(3, 10, () => false), false).size).toBe(3)
  expect(openAtFirst(many(100, 100, () => false), false).size).toBe(0)
  const two = many(100, 100, (s) => s > 97)
  expect([...openAtFirst(two, false)]).toEqual(['s98', 's99'])
  expect(rangeAtFirst(two[0]!, two, view())).toEqual({ from: 0, to: 1 }) // the failure alone
  expect(rangeAtFirst(two[0]!, two, view({ text: 't' }))).toEqual({ from: 0, to: 100 })
  expect(openAtFirst(many(100, 100, () => true), false).size).toBe(2)
  expect(openAtFirst(many(100, 100, () => false), true).size).toBe(2)
  const one = many(1, 10_000, () => false)
  expect(openAtFirst(one, false).size).toBe(1)
  expect(rangeAtFirst(one[0]!, one, view())).toEqual({ from: 0, to: chunk })
  expect(rangeAround(5, 10)).toEqual({ from: 0, to: 10 })
  expect(rangeAround(9_990, 10_000)).toEqual({ from: 9_970, to: 10_000 })
})

it('shows a message once, and what a program printed as it is', () => {
  const hostile = '<img src=x onerror="alert(1)">\n{{ constructor }}'
  expect(output(test('a', { message: hostile }))).toBe(hostile)
  expect(output(test('a', { message: 'no luck here', details: 'Error: no luck\n   here\n  at line 1' }))).toBe('Error: no luck\n   here\n  at line 1')
  expect(output(test('a', { message: 'a.spec.ts:3', details: 'Error: x' }))).toBe('a.spec.ts:3\n\nError: x')
  expect(output(test('a'))).toBe('')
  expect(output(test('a', { details: `Retry #1 ${'─'.repeat(90)}` }))).toBe('Retry #1 ───')
  expect(headline(test('pays', { message: 'a.spec.ts:3 › pays', details: '\n  Error: x\n at' }))).toBe('Error: x')
  expect(headline(test('pays', { message: 'no luck\nmore' }))).toBe('no luck')
})

it('says facts and no verdict', () => {
  const says = (result: ReportCase['result'], main: ReportCase['main']) => fact(test('a', { result, main }), main, 'on main')
  expect(says('failed', 'failed')).toBe('Failed on main too')
  expect(says('failed', 'passed')).toBe('Passed on main')
  expect(says('passed', 'absent')).toBe('Not on main')
  expect(says('failed', undefined)).toBeUndefined()
})

it('names the folder of a file only when another one has the same name', () => {
  const all = ['files/cart-chromium/trace.zip', 'files/cart-chromium-retry1/trace.zip', 'files/cart-chromium/page.png', 'log.txt']
  expect(all.map((f) => shortName(f, all))).toEqual(['cart-chromium/trace.zip', 'cart-chromium-retry1/trace.zip', 'page.png', 'log.txt'])
})

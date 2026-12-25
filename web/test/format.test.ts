import { describe, expect, it } from 'vitest'
import { mainFirst, type Revision, type Status } from '../src/api.ts'
import * as format from '../src/format.ts'
import { goDuration, lifecycle, revisionChanges, sentence, sizing } from '../src/format.ts'

// Numbers are joined to their units with a space that does not break.
const spaced = <A extends unknown[]>(f: (...a: A) => string) => (...a: A) => f(...a).replaceAll('\u00a0', ' ')
const [age, ago, until, bytes, duration] = [spaced(format.age), spaced(format.ago), spaced(format.until), spaced(format.bytes), spaced(format.duration)]

const GB = 1024 ** 3
it('formats memory', () => {
  expect([undefined, 0, 512 * 1024 ** 2, 1.5 * GB, 4 * GB, 27.5 * GB].map(bytes)).toEqual(['0 MB', '0 MB', '512 MB', '1.5 GB', '4 GB', '27.5 GB'])
})
it('reads and writes durations', () => {
  expect(goDuration('72h0m0s')).toBe(72 * 3_600_000)
  expect(goDuration('1h30m')).toBe(5_400_000)
  expect(goDuration('1.5s')).toBe(1500)
  expect(goDuration('250ms')).toBe(250)
  expect(goDuration(undefined)).toBe(0)
  expect([14_000, 95_000, 30 * 60_000, 90 * 60_000, 72 * 3_600_000].map(duration)).toEqual(['14 s', '1 min 35 s', '30 min', '1 h 30 min', '3 days'])
})
it('formats moments relative to now', () => {
  const now = Date.parse('2026-05-01T12:00:00Z')
  expect(age(-5)).toBe('now')
  expect(ago('2026-05-01T11:59:40Z', now)).toBe('just now')
  expect(ago('2026-04-29T11:00:00Z', now)).toBe('2 d ago')
  expect(ago('0001-01-01T00:00:00Z', now)).toBe('never')
  expect(until('2026-05-01T15:30:00Z', now)).toBe('in 3 h')
  expect(until('2026-05-01T11:00:00Z', now)).toBe('now')
  expect(until(undefined, now)).toBe('never')
})

describe('lifecycle', () => {
  const marks = (s: Partial<Status>) => lifecycle(s as Status)?.map((x) => x.mark).join(' ')
  const at = (n: number, mark: string) => Array.from({ length: 10 }, (_, i) => (i < n ? 'done' : i === n ? mark : 'waiting')).join(' ')
  it('shows the step in progress and the step that failed', () => {
    expect(marks({ state: 'migrating', step: 'bootstrap' })).toBe(at(5, 'current'))
    expect(marks({ state: 'failed', step: 'migrate' })).toBe(at(4, 'failed'))
  })
  it('falls back to the state when no step is named', () => {
    expect(marks({ state: 'starting' })).toBe(at(6, 'current'))
    expect(marks({ state: 'requested' })).toBe(at(0, 'current'))
  })
  it('is complete when running, even when a service is unhealthy', () => {
    const complete = Array(10).fill('done').join(' ')
    expect(marks({ state: 'ready' })).toBe(complete)
    expect(marks({ state: 'degraded', problem: { step: 'start', reason: 'service_unhealthy', message: '', since: '' } })).toBe(complete)
  })
  it('shows where a held back revision stopped', () => {
    expect(marks({ state: 'ready', problem: { step: 'resolve', reason: 'data_reset_required', message: '', since: '' } })).toBe(at(0, 'failed'))
  })
  it('has no position when stopped or going away', () => {
    expect(marks({ state: 'stopped' })).toBeUndefined()
    expect(marks({ state: 'destroying' })).toBeUndefined()
  })
})

it('lists what a revision changed', () => {
  const pin = (commit: string, override = false) => ({ commit, ref: override ? 'feature/x' : 'main', source: override ? 'pr:api#1' : 'baseline', override })
  const rev = (components: Revision['components'], dependencies: Revision['dependencies'] = {}) => ({ components, dependencies, policy: {} }) as Revision
  const before = rev({ api: pin('aaaaaaaaaa', true), web: pin('bbbbbbbbbb'), old: pin('cccccccccc') })
  const after = rev({ api: pin('dddddddddd'), web: pin('bbbbbbbbbb'), next: pin('eeeeeeeeee', true) }, { postgres: 'dedicated' })
  expect(revisionChanges(after, before)).toEqual([
    { what: 'api', from: 'aaaaaaa', to: 'ddddddd', detail: 'back to baseline' },
    { what: 'next', from: undefined, to: 'eeeeeee', detail: 'feature/x' },
    { what: 'old', from: 'ccccccc', to: undefined, detail: 'removed' },
    { what: 'postgres', from: 'shared', to: 'dedicated', detail: 'mode' },
  ])
  expect(revisionChanges(after, undefined)).toEqual([])
})

it('compares measured use with reserve and limit', () => {
  const use = (avg: number, max: number, containers = 3) => sizing({ containers, reserve_bytes: 100, memory_bytes: 200, used_avg_bytes: avg, used_max_bytes: max }).text
  expect(use(80, 190)).toBe('Close to its limit')
  expect(use(120, 150)).toBe('Uses more than it reserves')
  expect(use(20, 40)).toBe('Reserves more than it needs')
  expect(use(70, 90)).toBe('Fits')
  expect(use(0, 0, 0)).toBe('Not measured yet')
  const learned = { containers: 3, reserve_bytes: 256 * 2 ** 20, memory_bytes: 512 * 2 ** 20, used_avg_bytes: 90 * 2 ** 20, used_max_bytes: 100 * 2 ** 20, learned_bytes: 112 * 2 ** 20 }
  expect(sizing({ ...learned, counts_learned: true }).text).toBe('Counts as learned')
  expect(sizing({ ...learned, suggested_reserve_bytes: 112 * 2 ** 20 }).text).toBe('Better reserve 112\u00a0MB')
})

it('starts a message with a capital, but keeps names as they are', () => {
  expect(['the request failed unexpectedly', 'no such token', 'migrator exited with code 1', 'the-shop is stopped', ''].map(sentence))
    .toEqual(['The request failed unexpectedly', 'No such token', 'migrator exited with code 1', 'the-shop is stopped', ''])
})

it('keeps a number and its unit on one line', () => {
  expect(format.duration(90 * 60_000)).toBe('1\u00a0h 30\u00a0min')
})
it('puts the address of the application first', () => {
  expect(Object.keys(mainFirst({ admin: 'a', api: 'b', app: 'c' }))).toEqual(['app', 'admin', 'api'])
})

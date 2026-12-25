import { afterEach, describe, expect, it, vi } from 'vitest'
import type { BentoEvent, Summary } from '../src/api.ts'
import { applyToList, follow, SseParser } from '../src/live.ts'

const env = (id: string, over: Partial<Summary> = {}): Summary => ({
  id, name: `env-${id}`, state: 'ready', creator: { kind: 'user', id: 'a@x' }, role: 'editor', mine: true, reserved_bytes: 0, revision: 1,
  branches: {}, urls: {}, behind: [], old_catalog: [], created_at: '', last_used: '', ...over,
})
const event = (over: Partial<BentoEvent>): BentoEvent => ({ seq: 1, at: '2026-01-01T00:00:00Z', type: 'state', actor: 'system:bento', message: 'm', ...over })

describe('SseParser', () => {
  it('returns the same messages however the stream is cut', () => {
    const stream = ': connected\n\nid: 7\ndata: {"a":1}\n\nid: 8\r\ndata: one\r\ndata: two\r\n\r\n: ping\n\n'
    const whole = [{ id: '7', data: '{"a":1}' }, { id: '8', data: 'one\ntwo' }]
    for (let size = 1; size <= stream.length; size++) {
      const parser = new SseParser()
      const got = []
      for (let i = 0; i < stream.length; i += size) got.push(...parser.push(stream.slice(i, i + size)))
      expect(got).toEqual(whole)
    }
  })
  it('holds a message back until it is complete', () => {
    const parser = new SseParser()
    expect(parser.push('data: x\n')).toEqual([])
    expect(parser.push('\n')).toEqual([{ id: '', data: 'x' }])
  })
})

describe('applyToList', () => {
  const list = [env('a'), env('b', { state: 'failed', problem: { reason: 'job_timeout', message: 'old', since: '' } })]

  it('moves only the environment the event is about', () => {
    const next = applyToList(list, event({ env: 'a', state: 'stopped' }))
    expect(next.list.map((e) => e.state)).toEqual(['stopped', 'failed'])
    expect(next.list[1]).toBe(list[1])
  })
  it('takes the problem from the event, and drops it on recovery', () => {
    const failed = applyToList(list, event({ env: 'a', state: 'failed', reason: 'health_timeout', message: 'api is not healthy' }))
    expect(failed.list[0]!.problem).toMatchObject({ reason: 'health_timeout', message: 'api is not healthy' })
    expect(applyToList(list, event({ env: 'b', state: 'ready' })).list[1]!.problem).toBeUndefined()
  })
  it('keeps the problem when a ready environment has a held back revision', () => {
    const next = applyToList(list, event({ env: 'a', state: 'ready', reason: 'data_reset_required' }))
    expect(next.list[0]!.problem?.reason).toBe('data_reset_required')
  })
  it('removes a destroyed environment and does not ask for a read', () => {
    expect(applyToList(list, event({ env: 'b', state: 'destroyed' }))).toEqual({ list: [list[0]], reread: false })
    expect(applyToList(list, event({ env: 'gone', state: 'destroyed' }))).toEqual({ list, reread: false })
  })
  it('asks for a read for an unknown environment or a new revision, not for a job or the installation', () => {
    expect(applyToList(list, event({ env: 'new', state: 'requested' })).reread).toBe(true)
    expect(applyToList(list, event({ env: 'a', type: 'revision' })).reread).toBe(true)
    expect(applyToList(list, event({ env: 'a', type: 'job' })).reread).toBe(false)
    expect(applyToList(list, event({ env: undefined, type: 'sweep' })).reread).toBe(false)
  })
})

describe('follow', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('holds a connection only while the page is shown', async () => {
    const page = Object.assign(new EventTarget(), { hidden: false })
    vi.stubGlobal('document', page)
    const open = new Set<string>()
    const asked: string[] = []
    vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
      if (path.includes('/audit')) return new Response('[{"seq":7}]')
      asked.push(path)
      open.add(path)
      const body = new ReadableStream({
        start: (c) => init.signal!.addEventListener('abort', () => { open.delete(path); c.error(init.signal!.reason) }),
      })
      return new Response(body)
    })
    const turn = (hidden: boolean) => { page.hidden = hidden; page.dispatchEvent(new Event('visibilitychange')) }
    const stop = new AbortController()
    const done = follow(stop.signal)
    await vi.waitFor(() => expect(open.size).toBe(1))
    turn(true)
    await vi.waitFor(() => expect(open.size).toBe(0))
    await new Promise((r) => setTimeout(r, 20))
    expect(asked.length).toBe(1)
    turn(false)
    await vi.waitFor(() => expect(open.size).toBe(1))
    expect(asked.at(-1)).toContain('after=7')
    stop.abort()
    await done
    expect(open.size).toBe(0)
  })
})

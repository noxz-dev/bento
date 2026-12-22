import { ref } from 'vue'
import { api, ApiError, send, type BentoEvent, type Problem, type Status, type Summary } from './api.ts'

export interface SseMessage { id: string; data: string }

/** Parses a server-sent event stream that arrives in arbitrary chunks. */
export class SseParser {
  #rest = ''
  #id = ''
  #data: string[] = []

  push(chunk: string): SseMessage[] {
    const out: SseMessage[] = []
    const lines = (this.#rest + chunk).split('\n')
    this.#rest = lines.pop()!
    for (const raw of lines) {
      const line = raw.endsWith('\r') ? raw.slice(0, -1) : raw
      if (line === '') {
        if (this.#data.length) out.push({ id: this.#id, data: this.#data.join('\n') })
        this.#data = []
        continue
      }
      const colon = line.indexOf(':')
      const field = colon < 0 ? line : line.slice(0, colon)
      const value = colon < 0 ? '' : line.slice(colon + 1).replace(/^ /, '')
      if (field === 'data') this.#data.push(value)
      if (field === 'id') this.#id = value
    }
    return out
  }
}

const isProblemState = (s: string) => s === 'failed' || s === 'degraded'

function problemAfter(current: Problem | undefined, ev: BentoEvent): Problem | undefined {
  if (ev.reason) {
    return { step: ev.step, reason: ev.reason, message: ev.message, revision: ev.revision, since: ev.at }
  }
  return ev.state && !isProblemState(ev.state) ? undefined : current
}

/** Applies what an event says by itself. The rest of the row follows with the next read. */
export function applyEvent<T extends Summary>(env: T, ev: BentoEvent): T {
  if (ev.env !== env.id || ev.type !== 'state' || !ev.state) return env
  return { ...env, state: ev.state, problem: problemAfter(env.problem, ev) }
}

export function applyToStatus(status: Status, ev: BentoEvent): Status {
  const next = applyEvent(status, ev)
  return next === status ? status : { ...next, step: ev.step }
}

/** Brings a list up to date. `reread` says the list lacks something only the server knows. */
export function applyToList(list: Summary[], ev: BentoEvent): { list: Summary[]; reread: boolean } {
  if (!ev.env) return { list, reread: false }
  const known = list.some((e) => e.id === ev.env)
  if (ev.type === 'state' && ev.state === 'destroyed') {
    return { list: known ? list.filter((e) => e.id !== ev.env) : list, reread: false }
  }
  if (!known) return { list, reread: true }
  return {
    list: ev.type === 'state' ? list.map((e) => applyEvent(e, ev)) : list,
    reread: ev.type !== 'job',
  }
}

type Listener = { event(ev: BentoEvent): void; resync(): void }
const listeners = new Set<Listener>()

/** Whether changes arrive by themselves right now. */
export const connection = ref<'connecting' | 'live' | 'offline'>('connecting')

export function listen(l: Listener): () => void {
  listeners.add(l)
  return () => listeners.delete(l)
}

/** Resolves when the page is hidden or shown, or when the signal aborts. */
function pageTurns(hidden: boolean, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const check = () => {
      if (document.hidden !== hidden && !signal.aborted) return
      document.removeEventListener('visibilitychange', check)
      signal.removeEventListener('abort', check)
      resolve()
    }
    document.addEventListener('visibilitychange', check)
    signal.addEventListener('abort', check)
    check()
  })
}

/**
 * Follows every event until the signal aborts, and reconnects with backoff.
 * A hidden page lets go of its stream: without HTTP/2 a browser opens only six
 * connections to a server, and other tabs and left pages would hold them all.
 */
export async function follow(signal: AbortSignal): Promise<void> {
  let last: number | undefined
  let delay = 1000
  while (!signal.aborted) {
    await pageTurns(false, signal)
    if (signal.aborted) return
    const attempt = new AbortController()
    void pageTurns(true, AbortSignal.any([signal, attempt.signal])).then(() => attempt.abort())
    try {
      const newest = (await api.audit({ limit: 1 }))[0]?.seq ?? 0
      const reconnect = last !== undefined
      // A restored server can be behind what this page has seen.
      last = Math.min(last ?? newest, newest)
      const res = await send('GET', `/events?after=${last}`, undefined, {
        signal: attempt.signal, headers: { Accept: 'text/event-stream' },
      })
      connection.value = 'live'
      delay = 1000
      if (reconnect) listeners.forEach((l) => l.resync())

      const parser = new SseParser()
      const reader = res.body!.pipeThrough(new TextDecoderStream()).getReader()
      for (;;) {
        const { done, value } = await reader.read()
        if (done) break
        for (const m of parser.push(value)) {
          const ev = JSON.parse(m.data) as BentoEvent
          if (typeof ev.seq !== 'number' || ev.seq <= last) continue
          last = ev.seq
          listeners.forEach((l) => l.event(ev))
        }
      }
    } catch (e) {
      if (signal.aborted) return
      if (e instanceof ApiError && e.status === 401) return
    } finally {
      attempt.abort()
    }
    if (signal.aborted) return
    if (document.hidden) continue
    connection.value = 'offline'
    await new Promise((r) => setTimeout(r, delay))
    delay = Math.min(delay * 2, 30_000)
  }
}

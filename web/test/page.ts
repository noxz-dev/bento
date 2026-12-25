import { createRenderer, ssrContextKey, type Component } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { onTestFinished, vi } from 'vitest'
import { currentEnv, type CurrentEnv } from '../src/env.ts'

vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval', 'Date'] })
vi.stubGlobal('document', Object.assign(new EventTarget(), { hidden: false, querySelector: () => null }))
vi.stubGlobal('addEventListener', () => {})
vi.stubGlobal('removeEventListener', () => {})
vi.stubGlobal('window', { location: new URL('http://localhost') })

/** Lets time pass, answers arrive and watchers run. */
export async function settle(ms = 0) {
  const turns = async () => { for (let i = 0; i < 5; i++) await new Promise((r) => setImmediate(r)) }
  await turns()
  await vi.advanceTimersByTimeAsync(ms)
  await turns()
}

export interface Asked { method: string; path: string; body?: any }
/** Answers each request with the value for the first key that its path contains. A function gets the request. */
export function serve(answers: Record<string, unknown>): Asked[] {
  const asked: Asked[] = []
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    const request = { method: init.method!, path, body: init.body && JSON.parse(init.body as string) }
    asked.push(request)
    const answer = answers[Object.keys(answers).find((k) => path.includes(k))!]
    const value = await (typeof answer === 'function' ? answer(request) : answer)
    return value instanceof Response ? value : new Response(JSON.stringify(value))
  })
  return asked
}
export const refuse = (reason: string) => Response.json({ error: { reason, message: reason } }, { status: 409 })

/** An answer that is given by hand. */
export function later() {
  let answer!: (v: unknown) => void
  return { given: new Promise((ok) => { answer = ok }), answer: (v: unknown) => { answer(v); return settle() } }
}

const nothing = () => null
const { createApp } = createRenderer<object, object>({
  createElement: Object, createText: Object, createComment: Object, insert: nothing, remove: nothing, patchProp: nothing,
  setText: nothing, setElementText: nothing, parentNode: nothing, nextSibling: nothing,
})

/** Runs the script of a component without drawing it. Returns what its template sees. */
export async function open(component: Component, props: Record<string, unknown> = {}, { at = '/', env }: { at?: string; env?: CurrentEnv } = {}): Promise<any> {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:all(.*)*', component: {} }] })
  await router.push(at)
  const app = createApp({ ...component, render: nothing } as Component, props).use(router).provide(ssrContextKey, {})
  if (env) app.provide(currentEnv, env)
  const seen = app.mount({}).$
  onTestFinished(() => app.unmount())
  await settle()
  return (seen as any).setupState
}

import { readdirSync, readFileSync } from 'node:fs'
import { computed, createSSRApp, shallowRef } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { renderToString } from 'vue/server-renderer'
import { expect, it, vi } from 'vitest'
import { open, serve, settle } from './page.ts'
import { build, catalog, people } from '../mock/data.ts'
import type { BentoEvent, JobRun, JobTests, ReportCase, Status } from '../src/api.ts'
import { currentEnv } from '../src/env.ts'
import * as live from '../src/live.ts'
import ReportRow from '../src/components/ReportRow.vue'
import EnvReport from '../src/views/EnvReport.vue'

const status = shallowRef<Status>(build({ id: 'aaaaaa', name: 'shop', state: 'ready', creator: people.anna, age: 1, revision: 1, host: 'host-1' }))
const env = { env: computed(() => status.value), catalog: computed(() => catalog), refresh() {} }

const run: JobRun = { id: 'r1', env: 'aaaaaa', component: 'e2e', stage: 'on-demand', revision: 1, commit: 'c', digest: '', actor: 'user:anna', state: 'failed', exit_code: 1, started_at: '2026-01-01T00:00:00Z', log_ref: 'log', report_ref: 'x' }
const answer = (over: Partial<JobTests> = {}): JobTests => {
  const cases: ReportCase[] = over.cases ?? [{ class: 's', name: 'a', result: 'passed', main: 'absent' }, { class: 's', name: 'b', result: 'failed', message: 'no luck' }, { class: 't', name: 'c', result: 'passed' }]
  return { run, report: 'read', counts: { total: cases.length, passed: 2, failed: 1, skipped: 0 }, cases, files: [], runs: [], main: {}, ...over }
}
const page = (at = '/') => open(EnvReport, { run: 'r1' }, { env, at })
const names = (s: any) => s.groups.flatMap((g: { cases: ReportCase[] }) => g.cases.map((c) => c.name)).join(' ')
/** What a click on a row needs from the page. */
const press = { currentTarget: { getBoundingClientRect: () => ({ top: 0 }) } }

it('shows what the address says, and writes there what is changed', async () => {
  vi.stubGlobal('scrollBy', () => {})
  serve({ '/jobs/r1/tests': answer() })
  const s = await page('/?show=failed')
  expect(names(s)).toBe('b')
  s.show = 'all'
  await settle()
  expect(names(s)).toBe('b a c')
  expect(s.route.fullPath).toBe('/')
  s.text = 'lu'
  await settle(50)
  s.text = 'luck'
  await settle(200)
  expect(s.route.fullPath).toBe('/?q=luck')
  expect(names(s)).toBe('b')
  await s.toggle(s.groups[0].cases[0], press)
  expect(s.route.fullPath).toBe('/?q=luck&suite=s&test=b')

  s.router.back() // closes the test
  await settle()
  expect(s.route.fullPath).toBe('/?q=luck')
  s.router.back() // typing is no step of its own
  await settle(200)
  expect(s.route.fullPath).toBe('/?show=failed')
  expect(s.text).toBe('')
  s.router.forward()
  await settle(200)
  expect(s.text).toBe('luck')
})

it('opens the suite and draws the row of the test that a link names', async () => {
  const cases = Array.from({ length: 3000 }, (_, i): ReportCase => ({ class: `s${Math.floor(i / 1000)}`, name: `t${i}`, result: 'passed' }))
  serve({ '/jobs/r1/tests': answer({ cases }) })
  const s = await page('/?suite=s1&test=t1700')
  expect(s.groups.map(s.isOpen)).toEqual([false, true, false])
  const drawn = s.rows(s.groups[1])
  expect(drawn).toHaveLength(100)
  expect(drawn.some((c: ReportCase) => c.name === 't1700')).toBe(true)
  expect(s.missing).toBe(false)
  expect((await page('/?suite=s2&test=t1700')).missing).toBe(true)
})

it('asks again while the job runs, and once the first run of a verdict gets a second one', async () => {
  let listener!: Parameters<typeof live.listen>[0]
  vi.spyOn(live, 'listen').mockImplementation((l) => { listener = l; return () => {} })
  let now = answer({ report: 'pending', cases: [], run: { ...run, state: 'running' }, runs: ['r1'] })
  const asked = serve({ '/jobs/r1/tests': () => now })
  const s = await page()
  expect(s.data.report).toBe('pending')
  now = answer({ runs: ['r1'] })
  await settle(5000)
  expect(names(s)).toBe('b a c')
  await settle(60_000)
  expect(asked).toHaveLength(2)
  now = answer({ runs: ['r1', 'r2'] })
  const job = () => listener.event({ env: 'aaaaaa', type: 'job' } as BentoEvent)
  job()
  await settle(300)
  expect(s.other).toEqual({ id: 'r2', name: 'second' })
  job()
  await settle(300)
  expect(asked).toHaveLength(3)
})

it('says why a run failed when its tests do not', async () => {
  const odd = async (over: Partial<JobRun>, failed: number) => {
    serve({ '/jobs/r1/tests': answer({ run: { ...run, ...over }, counts: { total: 3, passed: 3 - failed, failed, skipped: 0 } }) })
    return (await page()).odd
  }
  expect(await odd({ exit_code: 3 }, 0)).toContain('exited with code 3')
  expect(await odd({ exit_code: 3 }, 1)).toBeUndefined()
  expect(await odd({ state: 'timeout', exit_code: undefined }, 1)).toContain('ran out of time')
  serve({ '/jobs/r1/tests': answer({ report: 'none', cases: [], run: { ...run, state: 'cancelled', exit_code: undefined, problem: 'the environment changes' } }) })
  expect((await page()).without).toBe('The environment changes')
})

it('writes the text of a report as text', async () => {
  const hostile = '<img src=x onerror=alert(1)>{{ 7 * 7 }}'
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/:env/:run', name: 'report', component: {} }, { path: '/:env', name: 'logs', component: {} }] })
  await router.push('/shop/r1')
  const test: ReportCase = { class: hostile, name: hostile, result: 'failed', message: hostile, details: `at ${hostile}`, files: [`${hostile}.png`, 'javascript:alert(1)'] }
  const html = await renderToString(createSSRApp(ReportRow, { test, run, env: 'shop', open: true, suite: true }).use(router).provide(currentEnv, env))
  expect(html).toContain('&lt;img src=x onerror=alert(1)&gt;{{ 7 * 7 }}')
  expect(html).not.toContain('<img src=x')
  expect(html).not.toMatch(/(href|src)="(?!\/)/)
})

it('has no way to put markup into the page', () => {
  for (const file of readdirSync('src', { recursive: true, encoding: 'utf8' }).filter((f) => /\.(vue|ts)$/.test(f))) {
    expect(readFileSync(`src/${file}`, 'utf8'), file).not.toMatch(/v-html|innerHTML|insertAdjacentHTML|srcdoc|<iframe/)
  }
})

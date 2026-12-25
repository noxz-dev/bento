import { computed, shallowRef } from 'vue'
import { expect, it, vi } from 'vitest'
import { later, open, refuse, serve, settle, type Asked } from './page.ts'
import { build, catalog, people } from '../mock/data.ts'
import type { BentoEvent, HostVersion, LogPage, Problem, Status } from '../src/api.ts'
import * as live from '../src/live.ts'
import { dialog } from '../src/ui.ts'
import AuditView from '../src/views/AuditView.vue'
import EnvironmentView from '../src/views/EnvironmentView.vue'
import EnvironmentsView from '../src/views/EnvironmentsView.vue'
import EnvJobs from '../src/views/EnvJobs.vue'
import EnvLogs from '../src/views/EnvLogs.vue'
import JoinView from '../src/views/JoinView.vue'
import SettingsSystem from '../src/views/SettingsSystem.vue'

const { anna, jonas } = people
const spec = { id: 'aaaaaa', name: 'shop', state: 'ready' as const, creator: anna, age: 1, revision: 1, host: 'host-1' }
const problem = (component: string): Problem => ({ reason: 'x', message: '', since: '', component })

/** What the views below an environment get. */
function around(over: Partial<Status> = {}) {
  const status = shallowRef<Status>({ ...build(spec), ...over })
  return { status, env: { env: computed(() => status.value), catalog: computed(() => catalog), refresh() {} } }
}
/** What the views listen to. */
function events() {
  let listener!: Parameters<typeof live.listen>[0]
  vi.spyOn(live, 'listen').mockImplementation((l) => { listener = l; return () => {} })
  return { send: (ev: Partial<BentoEvent>) => listener.event(ev as BentoEvent), resync: () => listener.resync() }
}

it('offers the on-demand jobs of the environment, also those of a branch', async () => {
  serve({ '/jobs': [] })
  const { components } = build(spec)
  components.smoke = { ...components.migrator!, stage: 'on-demand', descriptor_origin: 'branch' }
  const s = await open(EnvJobs, {}, around({ components }))
  expect(s.jobs).toEqual(['e2e', 'smoke'])
  expect(s.reason).toBeUndefined()
})

it('lets the server decide what an event of the audit log means for its filters', async () => {
  const { send, resync } = events()
  serve({ '/audit': [{ seq: 5 }] })
  const s = await open(AuditView, {}, { at: '/audit?actor=user:anna' })
  resync()
  send({ type: 'action', actor: 'user:anna.b@example.com' })
  expect(s.newer).toBe(0)
  send({ type: 'action', actor: 'user:anna' })
  expect(s.newer).toBe(1)
})

it('drops older audit entries that no longer follow what is shown', async () => {
  const older = later()
  let top = 100
  const from = (seq: number) => Array.from({ length: 50 }, (_, i) => ({ seq: seq - i }))
  serve({ 'before=': () => older.given, '/audit': () => from(top) })
  const s = await open(AuditView)
  void s.loadMore()
  top = 105
  await s.first.refresh()
  await older.answer(from(50))
  expect(s.all.map((e: BentoEvent) => e.seq)).toEqual(from(105).map((e) => e.seq))
})

const line = (text: string) => ({ at: new Date().toISOString(), stream: 'stdout' as const, text })
const log = (id: string, ended_at?: string): LogPage => ({
  instance: { id, env: 'aaaaaa', component: 'api', revision: 1, host: 'host-1', started_at: '', ended_at }, lines: [line(id)], truncated: false,
})
const component = (a: Asked) => new URLSearchParams(a.path.split('?')[1]).get('component')

it('opens the log of the component with the problem and stays there', async () => {
  const asked = serve({ '/logs/instances': [], '/logs': log('one') })
  const { status, env } = around({ problem: problem('worker') })
  const s = await open(EnvLogs, {}, { env })
  expect(s.component).toBe('worker')
  status.value = { ...status.value, problem: undefined }
  await settle()
  expect(s.component).toBe('worker')
  expect(new Set(asked.map(component))).toEqual(new Set(['worker']))
})

it('opens the log of a component of the environment when the problem is elsewhere, and names every log in the picker', async () => {
  serve({ '/logs/instances': [], '/logs': log('one') })
  const { env } = around({ problem: problem('rabbitmq') })
  expect((await open(EnvLogs, {}, { env })).component).toBe('api')
  expect((await open(EnvLogs, {}, { env, at: '/?component=gate' })).names).toContain('gate')
})

it('follows a running container before the list of containers is there', async () => {
  let page = log('one')
  const asked = serve({ '/logs/instances': () => refuse('internal'), '/logs': () => page })
  await open(EnvLogs, {}, { ...around(), at: '/?component=api&instance=one' })
  const reads = () => asked.filter((a) => a.path.includes('/logs?')).length
  expect(reads()).toBe(1)
  await settle(2000)
  expect(reads()).toBe(2)
  page = log('one', new Date().toISOString())
  await settle(2000)
  await settle(10_000)
  expect(reads()).toBe(3)
})

it('shows the first page although Follow was switched off meanwhile', async () => {
  const page = later()
  serve({ '/logs/instances': [], '/logs': () => page.given })
  const s = await open(EnvLogs, {}, around())
  s.follow = false
  await settle()
  await page.answer(log('one'))
  expect(s.loaded).toBe(true)
  expect(s.rows).toHaveLength(1)
})

it('takes the error of older lines away with their log', async () => {
  let answer: unknown = refuse('internal')
  serve({ '/logs/instances': [], 'until=': () => answer, '/logs': log('one') })
  const s = await open(EnvLogs, {}, around())
  await s.readOlder()
  expect(s.older.error.value).toBeDefined()
  s.component = 'worker'
  await settle()
  expect(s.older.error.value).toBeUndefined()

  const late = later()
  answer = late.given
  void s.readOlder()
  s.component = 'api'
  await settle()
  await late.answer(refuse('internal'))
  expect(s.older.error.value).toBeUndefined()
})

it('keeps saying that an environment is destroyed when an older answer arrives', async () => {
  const { send } = events()
  const read = later()
  let answer: unknown = build(spec)
  serve({ '/catalog': catalog, '/environments/shop': () => answer })
  const s = await open(EnvironmentView, { env: 'shop' })
  answer = read.given
  void s.status.refresh()
  await settle()
  send({ env: 'aaaaaa', type: 'state', state: 'destroyed' })
  await read.answer(build(spec))
  expect(s.gone).toBe(true)
})

it('says why a pull request cannot join', async () => {
  const joining = async (over: Partial<Status>) => {
    serve({ '/catalog': catalog, '/environments/shop': { ...build(spec), ...over } })
    return (await open(JoinView, {}, { at: '/join?env=shop&repo=web&number=6' })).refused
  }
  const member = { repo: 'web', number: 5, title: '', branch: 'b', head: 'c', author: jonas, joined_by: 'tag' as const, state: 'open' as const }
  expect(await joining({})).toBeUndefined()
  expect(await joining({ members: [{ ...member, state: 'completed' }] })).toBeUndefined()
  expect(await joining({ members: [member] })).toContain('web #5')
  expect(await joining({ state: 'destroying' })).toContain('being destroyed')
  expect(await joining({ role: 'reader' })).toContain('Only an admin')
  expect(await joining({ name: 'main' })).toContain('main only')
})

it('announces the order of the ages, not of the days they began', async () => {
  serve({ '/catalog': catalog, '/environments': [{ ...build(spec), created_at: '2026-01-01T00:00:00Z' }, { ...build(spec), id: 'b', name: 'new', created_at: '2026-01-02T00:00:00Z' }] })
  const s = await open(EnvironmentsView)
  s.sortBy('created_at')
  expect([s.shown[0].name, s.ariaSort('created_at')]).toEqual(['new', 'ascending'])
  s.sortBy('created_at')
  expect([s.shown[0].name, s.ariaSort('created_at')]).toEqual(['shop', 'descending'])
})

it('updates the next runner only when the one before works', async () => {
  const host = (id: string, over: Partial<HostVersion> = {}): HostVersion => ({
    id, version: '0.1.0', docker_version: '', connected: true, started_at: '2026-01-01T00:00:00Z', state: 'outdated', can_update: true, ...over,
  })
  const hosts = { h1: host('h1', { problem: 'left over from the last update' }), h2: host('h2'), h3: host('h3') }
  const asked = serve({ '/hosts/': {}, '/system': () => ({ version: '0.2.0', snapshot_to: '', hosts: Object.values(hosts) }) })
  const updated = () => asked.filter((a) => a.path.endsWith('/update')).map((a) => a.path.split('/').at(-2))
  const s = await open(SettingsSystem)
  s.update(s.ready, '0.2.0')
  const work = (dialog.value!.props.work as (closed: AbortSignal) => Promise<void>)(new AbortController().signal).then(() => 'done', (e) => e.message)
  await settle(5000)
  expect(updated()).toEqual(['h1'])
  hosts.h1 = host('h1', { state: 'current', can_update: false, started_at: '2026-01-02T00:00:00Z' })
  await settle(2000)
  expect(updated()).toEqual(['h1', 'h2'])
  hosts.h2 = host('h2', { problem: 'it does not start', started_at: '2026-01-02T00:00:00Z' })
  await settle(2000)
  expect(await work).toContain('it does not start')
  expect(updated()).toEqual(['h1', 'h2'])
})

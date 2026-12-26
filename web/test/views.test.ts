import { computed, shallowRef } from 'vue'
import { expect, it, vi } from 'vitest'
import { later, open, refuse, serve, settle, type Asked } from './page.ts'
import { build, catalog, people } from '../mock/data.ts'
import { api, type BentoEvent, type HostVersion, type LogPage, type Problem, type Status, type TestCase, type TestCounts, type TestJob, type Verdict } from '../src/api.ts'
import * as live from '../src/live.ts'
import { dialog } from '../src/ui.ts'
import AuditView from '../src/views/AuditView.vue'
import FileDialog from '../src/components/FileDialog.vue'
import ReportFiles from '../src/components/ReportFiles.vue'
import TestsPanel from '../src/components/TestsPanel.vue'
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

const counts = (over: Partial<TestCounts> = {}): TestCounts => ({ total: 3, passed: 0, broken: 0, flaky: 0, already_broken: 0, skipped: 0, new: 0, missing: 0, ...over })
const testCase = (name: string, result: TestCase['result'], over: Partial<TestCase> = {}): TestCase => ({ name, result, run: 'r1', files: [], ...over })
const testJob = (over: Partial<TestJob> = {}): TestJob => ({ job: 'e2e', state: 'failed', runs: ['r1', 'r2'], counts: counts(), cases: [], files: [], compared_with_main: true, ...over })
const verdict = (over: Partial<Verdict> = {}): Verdict => ({ revision: 1, state: 'failed', summary: '', attempt: 1, compared_with_main: true, counts: counts(), jobs: [testJob()], ...over })

it('shows the broken tests first and keeps those that do not fail the verdict apart', async () => {
  const cases = [...Array.from({ length: 12 }, (_, i) => testCase(`b${i}`, 'broken')), testCase('f', 'flaky'), testCase('m', 'already_broken')]
  const job = testJob({ cases, counts: counts({ broken: 12, flaky: 1, already_broken: 1 }) })
  serve({ '/jobs': [{ id: 'r1', component: 'e2e', log_ref: 'aaa', report_ref: 'x' }] })
  const s = await open(TestsPanel, { tests: verdict({ jobs: [job], counts: counts({ passed: 5, skipped: 2, new: 1, missing: 4 }) }) }, around())
  expect(s.brokenShown(job)).toHaveLength(10)
  s.all.add('e2e')
  expect(s.brokenShown(job)).toHaveLength(12)
  expect(s.quieter(job).map((g: { cases: TestCase[] }) => g.cases.map((c) => c.name))).toEqual([['f'], ['m']])
  expect(s.counts.map(([n]: [number]) => n)).toEqual([5, 2, 1, 4])
  expect(s.logOf(s.runOf('r1')).query).toEqual({ component: 'e2e', instance: 'aaa' })
  expect(s.runsOf(job)).toHaveLength(1) // the list of runs no longer has the other one
})

it('says once that the tests run', async () => {
  serve({ '/jobs': [] })
  const summary = async (over: Partial<Verdict>) => (await open(TestsPanel, { tests: verdict(over) }, around())).summary
  expect(await summary({ state: 'running', summary: 'Running e2e a second time, because a test failed' })).toBe('e2e a second time, because a test failed')
  expect(await summary({ state: 'running', summary: 'smoke waits for its turn' })).toBe('smoke waits for its turn')
  expect(await summary({ state: 'failed', summary: 'Running failed' })).toBe('Running failed')
})

it('does not call tests new when there is no main to compare with', async () => {
  serve({ '/jobs': [] })
  const s = await open(TestsPanel, { tests: verdict({ compared_with_main: false, counts: counts({ passed: 2, new: 3 }) }) }, around())
  expect(s.counts).toEqual([[2, 'passed']])
})

it('says why the tests cannot run again', async () => {
  serve({ '/jobs': [] })
  const reason = async (over: Partial<Status>) => (await open(TestsPanel, { tests: verdict() }, around(over))).reason
  expect(await reason({})).toBeUndefined()
  expect(await reason({ state: 'stopped' })).toBe('Start the environment first.')
  expect(await reason({ role: 'reader' })).toContain('Only an admin')
})

it('shows a file that only calls itself a picture like any other file', async () => {
  const files = [{ run: 'r1', name: 'shots/login.PNG' }, { run: 'r2', name: 'shots/evil.png' }, { run: 'r1', name: 'page.svg' }, { run: 'r1', name: 'page.html' }]
  const s = await open(ReportFiles, { files, of: 'the job e2e', runs: ['r1', 'r2'] }, around())
  const names = (l: { name: string }[]) => l.map((f) => f.name)
  expect(names(s.pictures)).toEqual(['shots/login.PNG', 'shots/evil.png'])
  expect(names(s.others)).toEqual(['page.svg', 'page.html'])
  s.refused.add(s.key(files[1]))
  expect(names(s.pictures)).toEqual(['shots/login.PNG'])
  expect(names(s.others)).toContain('shots/evil.png')
  expect(s.alt(files[1])).toBe('Picture evil.png of the job e2e, second run')
})

it('reads a file of a report by its whole name', async () => {
  const asked = serve({ '/report/file': new Response('PK\0') })
  const file = { run: 'r 1', name: 'a&b/c d.zip' }
  const s = await open(FileDialog, { env: 'shop', files: [{ file, alt: '' }] })
  expect(asked[0]!.path).toBe('/api/v1/environments/shop/jobs/r%201/report/file?name=a%26b%2Fc+d.zip')
  expect(api.reportFileUrl('shop', file)).toBe(asked[0]!.path)
  expect(s.isText(s.text.data.value)).toBe(false)
})

it('goes back and forth between the files, and stays at the ends', async () => {
  const asked = serve({ '/report/file': () => new Response('text') })
  const files = ['a.png', 'b.txt', 'c.txt'].map((name) => ({ file: { run: 'r', name }, alt: name }))
  const s = await open(FileDialog, { env: 'shop', files, at: 1 })
  s.go(1)
  s.go(1)
  await settle()
  expect(s.file.name).toBe('c.txt')
  s.go(-1)
  s.go(-1)
  s.go(-1)
  expect(s.file.name).toBe('a.png')
  await settle()
  expect(asked.map((a) => a.path.split('name=')[1])).toEqual(['b.txt', 'c.txt']) // a picture is not read as a text
})

it('completes a verdict that Go wrote without lists', async () => {
  serve({ '/environments/shop': { ...build(spec), tests: { ...verdict(), jobs: [{ job: 'e2e', runs: null, cases: [{ name: 'a', result: 'broken', run: 'r1' }] }] } } })
  const { tests } = await api.environment('shop')
  expect(tests!.jobs[0]).toMatchObject({ runs: [], files: [], cases: [{ files: [] }] })
})

import { readFileSync } from 'node:fs'
// The API of docs/ARCHITECTURE.md, answered from memory by Vite's dev server.
// /__mock?as=creator&mode=empty&to=/audit chooses who is signed in and what goes wrong.
import type { IncomingMessage, ServerResponse } from 'node:http'
import type { Connect } from 'vite'
import type {
  BentoEvent, ChangeResult, CreateRequest, EgressRequest, Identity, InviteRequest, JobRun, LogInstance, Plan, PlanAction, PreviewComment, PullKey, PullRequest,
  RedeployRequest, ResetRequest, Role, RunJobRequest, SavedData, Status, Summary, TestJob, TokenRequest, UpdateRequest, UserPatch,
} from '../src/api.ts'
import * as data from './data.ts'
import { picture } from './picture.ts'
import { jobTests } from './report.ts'

const { environments, events, people } = data
const roles = { admin: people.admin, creator: people.anna, member: people.jonas, bystander: { kind: 'user', id: 'lea.moreau@example.com', name: 'Léa Moreau' } } satisfies Record<string, Identity>
/** What a request can send. The path says which of them it is. */
type Body = CreateRequest & Omit<UpdateRequest, 'remove'> & RedeployRequest & ResetRequest & RunJobRequest & TokenRequest & Omit<EgressRequest, 'remove'> & InviteRequest & UserPatch & PreviewComment
  & { remove: string[]; revision: number; by: string; drain: boolean; invited_only: boolean; grants: string[] }
type Mode = 'normal' | 'empty' | 'error' | 'slow' | 'signed-out'

const streams = new Set<ServerResponse>()
function emit(e: Status, ev: Parameters<typeof data.record>[0]) {
  const full = data.record({ ...data.on(e), ...ev })
  for (const s of streams) write(s, full)
}
const write = (s: ServerResponse, ev: BentoEvent) => s.write(`id: ${ev.seq}\ndata: ${JSON.stringify(ev)}\n\n`)

/** What a new environment reserves. */
const reserve = 4.6 * data.GB

class Refused extends Error {
  constructor(readonly status: number, readonly reason: string, message: string, readonly hint: string) { super(message) }
}
const missing = (what: string) => new Refused(404, 'not_found', `there is no ${what}`, 'Check the name with bento ls.')
const forbidden = (message: string) => new Refused(403, 'forbidden', message, 'Ask somebody who may do it, such as an admin.')
const conflict = (message: string) => new Refused(409, 'conflict', message, 'Read the current state and repeat the request.')

const roleOf = (e: Status, who: Identity): Role => who.admin || e.creator.kind !== 'system' ? 'editor' : 'reader'
const peopleIn = (e: Status): Identity[] => {
  const all = [e.creator.kind === 'agent' && e.creator.responsible ? { kind: 'user' as const, id: e.creator.responsible } : e.creator, ...e.members.map((m) => m.author)]
  return all.filter((a, i) => i === all.findIndex((b) => b.id === a.id))
}
const isMine = (e: Status, who: Identity) => peopleIn(e).some((p) => p.id === who.id)
const seen = (e: Status, who: Identity): Status => {
  const role = roleOf(e, who)
  return { ...e, role, mine: isMine(e, who), login: role === 'reader' ? undefined : e.login }
}

/** The list holds less than the detail, exactly as core.Summary does. */
function summary(e: Status, who: Identity): Summary {
  const { id, name, state, creator, host, reserved_bytes, revision, branches, urls, problem, behind, old_catalog, created_at, expires_at, last_used, asleep } = e
  return { id, name, state, creator, role: roleOf(e, who), mine: isMine(e, who), host, reserved_bytes, revision, branches, urls, problem, behind, old_catalog, created_at, expires_at, last_used, asleep, test_state: e.tests?.state }
}

function retest(e: Status, who: Identity) {
  if (!e.tests) throw missing('job that tests this environment by itself')
  const jobs = e.tests.jobs.map((j): TestJob => ({ ...j, state: 'waiting', reason: undefined, runs: [], cases: [], files: [] }))
  Object.assign(e.tests, { state: 'waiting', summary: 'The tests wait for their turn', attempt: e.tests.attempt + 1, jobs })
  emit(e, { type: 'tests', actor: `user:${who.id}`, revision: e.revision, message: 'The tests run again' })
  setTimeout(() => {
    Object.assign(e.tests!, { state: 'running', summary: 'Running e2e' })
    jobs[0]!.state = 'running'
    emit(e, { type: 'job', actor: 'system:bento', message: 'Started e2e' })
  }, 2000)
  setTimeout(() => {
    Object.assign(e.tests!, { state: 'passed', summary: '46 tests passed', counts: { ...e.tests!.counts, total: 46, passed: 46, broken: 0, flaky: 0, already_broken: 0, skipped: 0 } })
    for (const j of jobs) Object.assign(j, { state: 'passed', counts: e.tests!.counts })
    emit(e, { type: 'tests', actor: 'system:bento', revision: e.revision, message: 'Tests: 46 tests passed' })
  }, 8000)
  return e.tests
}
const file = (name: string) => (/\.png$/.test(name) ? picture(name) : data.reportFile(name))

/** Walks an environment through its steps, so that the live view has something to show. */
function drive(e: Status, steps: [Status['state'], Status['step'], string][], done: () => void) {
  const [head, ...rest] = steps
  if (!head) return done()
  const [state, step, message] = head
  Object.assign(e, { state, step, problem: undefined, reason: undefined, message: undefined, hint: undefined, next_actions: [], asleep: undefined })
  emit(e, { type: 'state', actor: 'system:bento', state, step, revision: e.revision, message })
  setTimeout(() => drive(e, rest, done), 2500)
}
function settle(e: Status, message: string) {
  Object.assign(e, { state: 'ready', step: undefined, applied_revision: e.revision, host: e.host ?? 'host-2', reserved_bytes: e.reserved_bytes || reserve, queue_position: undefined, waiting_for: [] })
  for (const c of Object.values(e.components)) c.state = c.stage === 'on-demand' ? c.state : c.kind === 'job' ? 'succeeded' : 'healthy'
  if (!Object.keys(e.urls).length) e.urls = { app: `https://app-${e.name}.envs.example.internal` }
  emit(e, { type: 'state', actor: 'system:bento', state: 'ready', revision: e.revision, message })
}
const deploy = (e: Status) => drive(e, [
  ['resolving', 'resolve', 'Resolving commits and images'], ['provisioning', 'provision', 'Creating databases'],
  ['migrating', 'migrate', 'Running migrator'], ['starting', 'start', 'Starting services'],
], () => settle(e, `Revision ${e.revision} is ready`))

const homeOf = (p: PullKey) => environments.find((e) => e.members.some((m) => m.state === 'open' && m.repo === p.repo && m.number === p.number))
function pullsFor(who: Identity) {
  return data.pullRequests.map((p): PullRequest => {
    const e = homeOf(p)
    const m = e?.members.find((m) => m.repo === p.repo && m.number === p.number)
    return { ...p, mine: p.author.id === who.id, dismissed: !e && p.dismissed || undefined, environment: e && { name: e.name, state: e.state, role: roleOf(e, who), joined_by: m!.joined_by } }
  })
}
function chosen(keys: PullKey[]): PullRequest[] {
  return keys.map((k, i) => {
    const p = data.pullRequests.find((p) => p.repo === k.repo && p.number === k.number)
    if (!p) throw new Refused(404, 'not_found', `there is no pull request ${k.repo}#${k.number}`, 'Check the number.')
    if (keys.some((o, j) => j < i && o.repo === k.repo)) throw new Refused(409, 'tag_conflict', `${k.repo} has two of the pull requests; an environment runs one of them`, 'Leave one out.')
    return p
  })
}
function part(e: Status, k: PullKey) {
  e.members = e.members.filter((m) => m.repo !== k.repo || m.number !== k.number)
  for (const [c, s] of Object.entries(e.components)) {
    if (s.source !== `pr:${k.repo}#${k.number}`) continue
    Object.assign(s, { override: false, source: 'baseline', ref: 'main', commit: data.sha('main' + c) })
    delete e.branches[c]
  }
}
function enter(e: Status, p: PullRequest) {
  const from = homeOf(p)
  if (from && from !== e) part(from, p)
  if (from !== e) e.members.push({ repo: p.repo, number: p.number, title: p.title, branch: p.branch, head: p.head, author: p.author, url: p.url, joined_by: 'suggestion', state: 'open' })
  for (const c of p.components) if (e.components[c]) { Object.assign(e.components[c], { override: true, source: `pr:${p.repo}#${p.number}`, ref: p.branch, commit: p.head }); e.branches[c] = p.branch }
}

function answer(who: Identity, e: Status, plan: Partial<Plan>, dry: boolean): ChangeResult {
  const actions = plan.actions ?? []
  return {
    name: e.name, id: e.id, revision: dry ? e.revision + 1 : e.revision, changed: actions.length > 0, dry_run: dry || undefined, others: peopleIn(e).filter((p) => p.id !== who.id),
    plan: { recreates: [], destructive: actions.some((a) => a.destructive), memory_bytes: e.reserved_bytes || reserve, notes: [], problems: [], ...plan, actions },
  }
}
const redo = (names: string[]): PlanAction[] => [
  { step: 'resolve', description: 'finds the commits and their images' },
  ...names.map((component): PlanAction => ({ step: 'start', component, description: 'recreates the container' })),
  { step: 'expose', description: 'checks the addresses' },
]
const wipe: PlanAction[] = [
  { step: 'provision', component: 'postgres', description: 'drops and creates app and billing', destructive: true },
  { step: 'provision', component: 'mongodb', description: 'drops and creates search and catalogue', destructive: true },
  { step: 'migrate', component: 'migrator', description: 'runs all migrations' }, { step: 'bootstrap', component: 'bootstrap', description: 'creates the test login' },
]

function change(e: Status, action: string, body: Partial<Body>, who: Identity): ChangeResult {
  if (roleOf(e, who) === 'reader') throw forbidden(`${e.name} belongs to bento; only an admin can change it`)
  const dry = !!body.dry_run
  const note = (message: string) => emit(e, { type: 'action', actor: `user:${who.id}`, message })
  const overridden = Object.keys(e.components).filter((c) => e.components[c]!.override)
  switch (action) {
    case 'redeploy': {
      const names = body.component ? [body.component] : Object.keys(e.components).filter((c) => e.components[c]!.kind === 'service')
      if (!dry) { note(`Redeployed ${body.component ?? 'everything'}`); deploy(e) }
      return answer(who, e, { actions: redo(names), recreates: names }, dry)
    }
    case 'refresh':
      if (!dry) { e.revision++; note('Refreshed the baseline'); deploy(e) }
      return answer(who, e, { actions: redo(['search', 'media', 'web']), recreates: ['media', 'search', 'web'] }, dry)
    case 'rollback': {
      const destructive = body.revision! < e.revision - 2
      if (!dry) { e.revision++; note(`Rolled back to revision ${body.revision}`); deploy(e) }
      return answer(who, e, { actions: redo(overridden), recreates: overridden, problems: destructive ? [{ reason: 'data_reset_required', message: 'This environment has applied a migration that revision does not have. It needs a data reset.', component: 'migrator', missing: ['db/postgres/0142_backfill_cards.sql'], since: data.ago(0) }] : [] }, dry)
    }
    case 'move': {
      const to = body.host ?? 'host-4'
      if (!dry) {
        const from = e.host
        note(`Asked to move to host ${to}`)
        e.move_to = to
        drive(e, [['provisioning', 'place', `Moving to host ${to}`], ['starting', 'start', 'Starting services']], () => {
          Object.assign(e, { host: to, move_to: undefined })
          data.record({ ...data.on(e), type: 'move', actor: 'system:bento', step: 'place', message: `Moved from host ${from} to ${to}` })
          settle(e, `Revision ${e.revision} is ready`)
        })
      }
      return answer(who, e, { actions: [{ step: 'place', description: 'Fetch the images on the next host while the environment runs' }, { step: 'place', description: `Move from host ${e.host} to ${to}; the services pause for that time` }, { step: 'start', description: 'Start the services' }] }, dry)
    }
    case 'save-data': {
      if (data.savedData.some((d) => d.name === body.name)) throw conflict(`there is saved data named ${body.name} already; choose another name, or delete it first`)
      const left_out = Object.keys(e.data_bytes).filter((d) => d !== 'postgres')
      if (!dry) {
        note(`Asked to save the data as ${body.name}`)
        const d: SavedData = { name: body.name!, state: 'saving', from: e.name, created_by: who, created_at: new Date().toISOString(), dependencies: [], left_out: [], environments: [], role: 'editor' }
        data.savedData.unshift(d)
        drive(e, [['provisioning', 'provision', `Copying the data to ${body.name}`], ['starting', 'start', 'Starting services']], () => {
          Object.assign(d, { state: 'ready', dependencies: ['postgres'], left_out, size_bytes: e.data_bytes.postgres })
          settle(e, `The data was saved as ${body.name}`)
        })
      }
      return answer(who, e, { actions: [{ step: 'provision', description: 'Stop all services until their data is copied' }, { step: 'provision', description: 'Copy databases app and billing in postgres' },
        ...left_out.map((d): PlanAction => ({ step: 'provision', description: `Leave out ${d}, which cannot be copied` })), { step: 'start', description: 'Start the services' }] }, dry)
    }
    case 'reset-data':
      if (!dry) {
        e.data = body.empty ? undefined : body.data ?? e.data
        for (const d of data.savedData) d.environments = [...d.environments.filter((n) => n !== e.name), ...(d.name === e.data ? [e.name] : [])]
        note('Reset the data'); deploy(e)
      }
      return answer(who, e, { actions: [...(body.data ? [{ ...wipe[0]!, component: undefined, description: `Load ${body.data} into databases app and billing in postgres` }, ...wipe.slice(1)] : wipe), ...redo(overridden)], recreates: overridden, data_effect: 'Every row, document and message in this environment is deleted' }, dry)
    case 'stop':
      Object.assign(e, { state: 'stopped', step: undefined, host: undefined, reserved_bytes: 0 })
      for (const c of Object.values(e.components)) if (c.kind === 'service') Object.assign(c, { state: 'stopped', memory_bytes: undefined })
      emit(e, { type: 'state', actor: `user:${who.id}`, state: 'stopped', message: 'Stopped' })
      return answer(who, e, {}, false)
    case 'start': deploy(e); return answer(who, e, {}, false)
    case 'extend':
      e.expires_at = new Date((e.expires_at ? Date.parse(e.expires_at) : Date.now()) + parseFloat(body.by!) * 3_600_000).toISOString()
      note(`Extended the lifetime by ${body.by}`)
      return answer(who, e, {}, false)
    case 'join': {
      const pulls = chosen(body.pull_requests ?? [body as PullKey])
      const other = e.members.find((m) => m.state === 'open' && pulls.some((p) => p.repo === m.repo && p.number !== m.number))
      if (other) throw new Refused(409, 'tag_conflict', `${e.name} holds pull request ${other.repo}#${other.number} of the same repository already`, 'Take that one out first.')
      const names = pulls.flatMap((p) => p.components)
      if (!dry) { for (const p of pulls) enter(e, p); note(`Added ${pulls.map((p) => `${p.repo} #${p.number}`).join(', ')}`); e.revision++; deploy(e) }
      return answer(who, e, { actions: redo(names), recreates: names }, dry)
    }
    case 'leave': {
      const names = Object.keys(e.components).filter((c) => e.components[c]!.source === `pr:${body.repo}#${body.number}`)
      if (!dry) {
        part(e, body as PullKey); note(`Took out ${body.repo} #${body.number}`); e.revision++; deploy(e)
        const p = data.pullRequests.find((p) => p.repo === body.repo && p.number === body.number)
        if (p) p.dismissed = true
      }
      return answer(who, e, { actions: redo(names), recreates: names }, dry)
    }
    case 'destroy':
      if (!dry) {
        note('Destroyed')
        drive(e, [['destroying', 'teardown', 'Removing routes, containers and databases']], () => {
          environments.splice(environments.indexOf(e), 1)
          emit(e, { type: 'state', actor: 'system:bento', state: 'destroyed', message: 'Destroyed' })
        })
      }
      return answer(who, e, { memory_bytes: 0, data_effect: 'The databases, the vhost and everything in them are deleted', actions: [
        { step: 'teardown', description: 'removes the addresses' }, { step: 'teardown', description: 'removes 14 containers and their network' },
        { step: 'teardown', component: 'postgres', description: 'drops 2 databases', destructive: true }, { step: 'teardown', component: 'mongodb', description: 'drops 2 databases', destructive: true },
      ] }, dry)
    case 'update': {
      const u: UpdateRequest = body
      const held = u.remove?.find((c) => e.components[c]!.source.startsWith('pr:') && !e.components[c]!.pinned)
      if (held) throw new Refused(422, 'invalid_request', `${held} comes from pull request ${e.components[held]!.source.slice(3)}; take that out instead`, 'Correct the named field and repeat the request.')
      const names = [...Object.keys(u.set ?? {}), ...(u.remove ?? []), ...Object.keys(data.catalog.components).filter((c) => u.repositories?.[data.catalog.components[c]!.repository])]
      const modes = Object.keys(u.dependencies ?? {})
      const actions = names.length || modes.length ? [...modes.flatMap(() => wipe), ...redo(names)] : u.policy ? [{ step: 'report' as const, description: 'saves the settings' }] : []
      if (!dry && actions.length) {
        for (const c of u.remove ?? []) { Object.assign(e.components[c]!, { override: false, source: 'baseline', ref: 'main' }); delete e.branches[c] }
        for (const [c, o] of Object.entries(u.set ?? {})) { Object.assign(e.components[c]!, { override: true, source: `user:${who.id}`, ref: o.ref, commit: o.commit ?? data.sha(o.ref ?? c), pinned: o.pinned }); e.branches[c] = o.ref ?? o.commit!.slice(0, 7) }
        Object.assign(e.dependencies, u.dependencies); Object.assign(e.policy, u.policy)
        e.revision++; note('Changed the overrides'); deploy(e)
      }
      return answer(who, e, { actions, recreates: names, data_effect: modes.length ? `The data in ${modes.join(', ')} does not move along` : undefined }, dry)
    }
  }
  throw missing('such action')
}

function create(req: CreateRequest, who: Identity): ChangeResult {
  const pulls = chosen(req.pull_requests ?? [])
  const branches = { ...Object.fromEntries(pulls.map((p) => [p.repo, p.branch])), ...req.repositories, ...Object.fromEntries(Object.entries(req.overrides).map(([c, o]) => [c, o.ref ?? o.commit!.slice(0, 7)])) }
  const ref = Object.values(branches)[0]
  if (!ref) throw new Refused(422, 'invalid_request', 'overrides or repositories must name a branch', 'Correct the named field and repeat the request.')
  if (ref.includes('missing')) throw new Refused(404, 'ref_not_found', `${Object.keys(branches)[0]} has no branch ${ref}`, 'Push the branch or commit to the Git host first.')
  const own: Record<string, string> = {}
  for (const [c, d] of Object.entries(data.catalog.components)) if (req.repositories?.[d.repository] && d.scope !== 'shared') own[c] = req.repositories[d.repository]!
  for (const [c, o] of Object.entries(req.overrides)) own[c] = o.ref ?? o.commit!.slice(0, 7)
  const name = req.name ?? pulls.find((p) => p.asks)?.asks ?? ref.split('/').at(-1)!.toLowerCase().replace(/[^a-z0-9]+/g, '-')
  const there = environments.find((e) => e.name === name)
  if (there && pulls.length && (req.join || !req.name)) return change(there, 'join', req, who)
  if (there && req.join) return change(there, 'update', { set: Object.fromEntries(Object.entries(own).map(([c, ref]) => [c, { ref }])), dry_run: req.dry_run }, who)
  if (there) throw conflict(`an environment named ${name} exists with other branches`)
  const e = data.build({ id: data.sha(name).replace(/^\d/, 'a').slice(0, 6), name, state: 'requested', creator: { ...who, admin: undefined }, age: 0, revision: 1, own, expires: pulls.length ? undefined : 72 * 60, used: 0 })
  const names = [...Object.keys(own), ...pulls.flatMap((p) => p.components)]
  const result = answer(who, e, {
    actions: [{ step: 'place', description: 'reserves 4.6 GB on host-2' }, { step: 'provision', description: req.data ? `loads ${req.data} into postgres, and creates 4 databases and a vhost empty` : 'creates 6 databases and a vhost' }, { step: 'migrate', component: 'migrator', description: 'runs all migrations' }, ...redo(names)],
    notes: ['/webhooks/payments of api is public', 'reports has a writable root file system', 'billing may call api.stripe.com and sandbox.sepa.example:8443'],
  }, !!req.dry_run)
  if (!req.dry_run) {
    for (const p of pulls) enter(e, p)
    e.data = req.data; data.savedData.find((d) => d.name === req.data)?.environments.push(name)
    environments.push(e); data.jobs[e.id] = []
    emit(e, { type: 'action', actor: `user:${who.id}`, message: `Created with ${names.join(', ')}` })
    deploy(e)
  }
  return result
}

function instances(e: Status, component: string): LogInstance[] {
  const make = (id: string, revision: number, from: number, to?: number): LogInstance => ({ id, env: e.id, component, revision, host: e.host ?? 'host-1', started_at: data.ago(from), ended_at: to === undefined ? undefined : data.ago(to) })
  const runs = (data.jobs[e.id] ?? []).filter((j) => j.component === component).map((j) => ({ ...make(j.log_ref!, j.revision, 0), started_at: j.started_at, ended_at: j.finished_at }))
  if (runs.length || e.components[component]?.kind !== 'service') return runs
  const live = !!e.components[component]?.instance
  return [
    ...(live ? [make(data.sha(e.id + component).slice(0, 12), e.applied_revision, 90)] : []),
    ...(e.revision > 1 ? [make(data.sha(e.id + component + 'old').slice(0, 12), Math.max(1, e.applied_revision - 1), 60 * 9, 90.2)] : []),
  ]
}
function logs(e: Status, q: URLSearchParams) {
  const component = q.get('component') ?? ''
  const all = instances(e, component)
  const instance = q.get('instance') ? all.find((i) => i.id === q.get('instance')) : all[0]
  if (!instance) return { instance: { id: '', env: e.id, component, revision: e.revision, host: e.host ?? '', started_at: data.ago(0) }, lines: [], truncated: false }
  const from = Date.parse(instance.started_at)
  const to = instance.ended_at ? Date.parse(instance.ended_at) : Date.now()
  const step = instance.ended_at ? 1000 : 1700
  const failed = component === 'migrator' && (data.jobs[e.id] ?? []).some((j) => j.log_ref === instance.id && j.state === 'failed')
  const lines = component === 'migrator' ? [...data.logLines(component, from, 4, 400), ...(failed ? data.migrationFailure(from + 2000) : [])] : data.logLines(component, from, Math.max(1, Math.floor((to - from) / step)), step)
  const since = q.get('since')
  const until = q.get('until')
  const window = lines.filter((l) => (!since || l.at >= since) && (!until || l.at <= until))
  const tail = Number(q.get('tail') ?? 200)
  return { instance, lines: window.slice(-tail), truncated: window.length > tail }
}

function route(method: string, path: string, q: URLSearchParams, body: Body, who: Identity, mode: Mode): unknown {
  const p = path.split('/').slice(1).map(decodeURIComponent)
  const key = `${method} /${p[0]}`
  const admin = () => { if (!who.admin) throw forbidden('only a person with the admin role may do this') }
  if (p[0] === 'environments' && p[1]) {
    const e = environments.find((x) => x.name === p[1])
    if (!e) throw missing(`environment ${p[1]}`)
    switch (`${method} ${p.slice(2).join('/')}`) {
      case 'GET ': return seen(e, who)
      case 'PATCH ': return change(e, 'update', body, who)
      case 'DELETE ': return change(e, 'destroy', { dry_run: q.get('dry_run') === 'true' }, who)
      case 'GET revisions': return data.revisionsOf(e)
      case 'GET logs': return logs(e, q)
      case 'GET logs/instances': return instances(e, q.get('component')!)
      case 'GET jobs': return data.jobs[e.id]
      case 'POST test': return retest(e, who)
      case 'POST jobs': {
        const id = `run-${Date.now()}`
        const run: JobRun = { id, env: e.id, component: body.component, stage: 'on-demand', revision: e.revision, commit: body.commit ?? data.sha('main' + body.component), digest: 'sha256:0', actor: `user:${who.id}`, state: 'running', started_at: new Date().toISOString(), log_ref: data.sha(id).slice(0, 12) }
        data.jobs[e.id]!.unshift(run)
        emit(e, { type: 'job', actor: run.actor, message: `Started ${run.component}` })
        setTimeout(() => { Object.assign(run, { state: 'succeeded', exit_code: 0, finished_at: new Date().toISOString(), report_ref: 'x' }); emit(e, { type: 'job', actor: run.actor, message: `Job ${run.component} succeeded` }) }, 12_000)
        return run
      }
    }
    if (method === 'POST' && p[2] === 'comments') {
      const m = e.members.find((m) => m.repo === body.repo && m.number === body.number)
      emit(e, { type: 'action', actor: `user:${who.id}`, message: `Commented on ${body.repo}#${body.number} from the preview` })
      return { url: m?.url, screenshot_problem: body.screenshot && who.admin ? 'the Git host answered HTTP 403: you need the permission to contribute' : undefined }
    }
    if (method === 'GET' && p[2] === 'jobs' && p[4] === 'tests') {
      const all = data.jobs[e.id] ?? []
      const run = all.find((j) => j.id === p[3])
      if (!run) throw missing(`job run ${p[3]}`)
      return jobTests(run, all, e.tests)
    }
    if (method === 'GET' && p[2] === 'jobs' && p[4] === 'report') return p[5] === 'file' ? file(q.get('name')!) : data.report
    if (method === 'POST') return change(e, p[2]!, body, who)
  }
  switch (key) {
    case 'GET /me': return { password: true, version: data.system.version, identity: who, quota: { lifetime: '72h0m0s', max_lifetime: '336h0m0s', idle_stop: '4h0m0s', changes_per_minute: 30 } }
    case 'GET /environments': return mode === 'empty' ? [] : environments.map((e) => summary(e, who))
    case 'POST /environments': return create(body, who)
    case 'GET /pull-requests': return mode === 'empty' ? { pull_requests: null, read_at: new Date().toISOString() } : { pull_requests: pullsFor(who), read_at: new Date(Date.now() - Date.now() % 60_000).toISOString(), unread: who.admin ? ['reports'] : undefined }
    case 'GET /saved-data': return mode === 'empty' ? [] : data.savedData.map((d) => ({ ...d, left_out: d.left_out.length ? d.left_out : undefined }))
    case 'DELETE /saved-data':
      for (const e of environments) if (e.data === p[1]) e.data = undefined
      data.savedData.splice(data.savedData.findIndex((d) => d.name === p[1]), 1); return undefined
    case 'GET /audit': {
      const before = Number(q.get('before') ?? Infinity)
      const list = events.filter((e) => e.seq < before && (!q.get('env') || e.env_name === q.get('env')) && (!q.get('actor') || e.actor === q.get('actor')) && (!q.get('type') || e.type === q.get('type')))
      return mode === 'empty' ? [] : list.slice(0, Number(q.get('limit') ?? 100))
    }
    case 'GET /schema': return { note: 'the server answers with the JSON schema here' }
    case 'GET /catalog': return mode === 'empty' ? { components: null, dependencies: null, limits: null, base_domain: data.catalog.base_domain } : data.catalog
    case 'GET /capacity': return mode === 'empty' ? { hosts: null, queue: null, components: null, shared: null, max_environments: 0 } : { ...data.capacity(), queue: environments.filter((e) => e.queue_position).map((e) => summary(e, who)) }
    case 'GET /egress': return mode === 'empty' ? [] : data.refused
    case 'POST /egress': admin(); data.refused.splice(0, data.refused.length, ...data.refused.filter((c) => c.host !== body.host)); return undefined
    case 'GET /secrets': admin(); return mode === 'empty' ? [] : data.secrets
    case 'PUT /secrets': admin(); data.secrets.splice(0, data.secrets.length, { used_by: [], environments: [], ...data.secrets.find((s) => s.name === p[1]), missing: undefined, name: p[1]!, grants: body.grants, updated_at: new Date().toISOString(), updated_by: `user:${who.id}` }, ...data.secrets.filter((s) => s.name !== p[1])); return undefined
    case 'DELETE /secrets': admin(); data.secrets.splice(data.secrets.findIndex((s) => s.name === p[1]), 1); return undefined
    case 'GET /tokens': return mode === 'empty' ? [] : who.admin ? data.tokens : data.tokens.filter((t) => t.identity.id === who.id || t.identity.responsible === who.id)
    case 'POST /tokens': {
      const info = { id: `t${Date.now()}`, identity: { kind: body.kind, id: body.id, responsible: body.responsible }, purpose: body.kind === 'runner' ? 'join' : body.kind, platform: body.platform, created_at: new Date().toISOString(), expires_at: body.ttl && new Date(Date.now() + parseFloat(body.ttl) * 3_600_000).toISOString() }
      data.tokens.unshift(info)
      return { token: `bento_${data.sha(info.id)}`, info }
    }
    case 'DELETE /tokens': data.tokens.splice(data.tokens.findIndex((t) => t.id === p[1]), 1); return undefined
    case 'GET /system': admin(); return mode === 'empty' ? { ...data.system, hosts: null, alerts: null, notices: null, last_snapshot: undefined } : data.system
    case 'POST /snapshot': admin(); data.system.last_snapshot = new Date().toISOString(); return undefined
    case 'GET /users': admin(); return data.users
    case 'PUT /access': admin(); data.users.invited_only = body.invited_only; return undefined
    case 'POST /users': {
      const link = { link: `https://bento.example.internal/auth/invite?token=${data.sha('i' + Date.now())}`, expires_at: new Date(Date.now() + 7 * 86_400_000).toISOString() }
      if (p[2] === 'sign-out') return undefined
      admin()
      if (p[2] === 'link') return { user: data.users.users.find((u) => u.id === p[1]), ...link }
      if (data.users.users.some((u) => u.id === body.email)) throw conflict(`${body.email} has an account already`)
      const user = { id: body.email, name: body.name, role: body.role ?? 'member', admin: body.role === 'admin', created_at: new Date().toISOString(), invited_until: link.expires_at, environments: 0, agents: 0 }
      data.users.users.push(user)
      return { user, ...link }
    }
    case 'PATCH /users': { admin(); const u = data.users.users.find((u) => u.id === p[1])!; Object.assign(u, body); u.admin = !!u.fixed || u.role === 'admin'; return u }
    case 'DELETE /users': admin(); data.users.users = data.users.users.filter((u) => u.id !== p[1]); return undefined
    case 'POST /hosts':
      admin()
      if (p[2] === 'update') { const h = data.system.hosts.find((h) => h.id === p[1])!; Object.assign(h, { version: data.system.version, build: data.system.build, state: 'current', can_update: false, problem: undefined, started_at: new Date().toISOString() }); return undefined }
      data.hostChanges[p[1]!] = { draining: body.drain }; return undefined
    case 'DELETE /hosts': case 'POST /baseline': admin(); return undefined
    case 'POST /sweep': admin(); return { at: new Date().toISOString(), orphans: null, removed: null, report_only: false, halted: false }
  }
  throw missing(`${method} ${path}`)
}

async function read(req: IncomingMessage): Promise<Body> {
  let raw = ''
  for await (const c of req) raw += c
  return raw ? JSON.parse(raw) : {} as Body
}

const preview = `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Checkout</title>
<style>body{font:16px/1.5 system-ui;margin:0;color:#222}header{padding:16px 24px;background:#1e3a8a;color:#fff}main{max-width:640px;margin:32px auto;padding:0 24px}label{display:block;margin:16px 0 4px}input{font:inherit;padding:8px;width:100%;box-sizing:border-box}button{font:inherit;margin-top:24px;padding:10px 20px;background:#1e3a8a;color:#fff;border:0;border-radius:6px}</style>
<header>Shop</header><main><h1>Checkout</h1><p>3 items, 84.90 €</p><label for="card">Card number</label><input id="card" value="4242"><button id="pay" onclick="document.title='clicked'"><b>Pay now</b></button> <button disabled>Save card</button></main></html>`

export function mockMiddleware(): Connect.NextHandleFunction {
  setInterval(() => {
    const e = environments.find((x) => x.name === 'saved-searches')
    if (e) emit(e, { type: 'job', actor: 'system:bento', message: 'Checked the addresses' })
  }, 45_000).unref()
  return (req, res, next) => {
    const url = new URL(req.url!, 'http://mock')
    const cookies = Object.fromEntries((req.headers.cookie ?? '').split('; ').map((c) => c.split('=') as [string, string]))
    if (url.pathname === '/__mock') {
      res.setHeader('Set-Cookie', [`mock_as=${url.searchParams.get('as') ?? 'admin'}; Path=/`, `mock_mode=${url.searchParams.get('mode') ?? 'normal'}; Path=/`])
      res.writeHead(302, { Location: url.searchParams.get('to') ?? '/' }).end()
      return
    }
    if (url.pathname === '/auth/login') return void res.writeHead(303, { Location: url.searchParams.get('next') ?? '/', 'Set-Cookie': 'mock_mode=normal; Path=/' }).end()
    if (url.pathname === '/auth/logout') return void res.writeHead(303, { Location: '/environments', 'Set-Cookie': 'mock_mode=signed-out; Path=/' }).end()
    if (url.pathname.startsWith('/auth/')) return void res.writeHead(200, { 'Content-Type': 'text/plain' }).end('The control service serves this page.')
    // A page of an environment, with the bar as the proxy adds it.
    if (url.pathname === '/__preview') return void res.writeHead(200, { 'Content-Type': 'text/html' }).end(preview + '<script src="/.bento/bar.js" async></script>')
    if (url.pathname === '/.bento/bar.js') return void res.writeHead(200, { 'Content-Type': 'text/javascript' }).end(readFileSync(new URL('../../internal/proxy/bar.js', import.meta.url)))
    if (url.pathname === '/.bento/bar') {
      const e = environments.find((e) => e.name === 'checkout-v2')!
      const at = `http://${req.headers.host}`
      return void res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify({
        environment: e.name, dashboard: `${at}/environments/${e.name}`, comment: `${at}/comment?env=${e.name}&expose=app`, pulls: e.members.map((m) => ({ name: `${m.repo}#${m.number}`, title: m.title, url: m.url })),
      }))
    }
    if (!url.pathname.startsWith('/api/v1')) return next()

    const mode = (cookies.mock_mode ?? 'normal') as Mode
    const who = roles[(cookies.mock_as ?? 'admin') as keyof typeof roles] ?? roles.admin
    const path = url.pathname.slice('/api/v1'.length)
    const json = (status: number, v: unknown) => {
      if (v === undefined) return void res.writeHead(204).end()
      if (Buffer.isBuffer(v)) return void res.writeHead(status, { 'Content-Type': 'image/png', 'X-Content-Type-Options': 'nosniff' }).end(v)
      res.writeHead(status, { 'Content-Type': typeof v === 'string' ? 'text/xml' : 'application/json' }).end(typeof v === 'string' ? v : JSON.stringify(v))
    }
    const refuse = (e: Refused) => json(e.status, { error: { reason: e.reason, message: e.message, hint: e.hint, next_actions: [] } })

    if (mode === 'signed-out') return refuse(new Refused(401, 'unauthorized', 'no valid session or token', 'Sign in with bento login, or send a valid token.'))
    if (mode === 'slow' && path !== '/me') return
    if (mode === 'error' && path !== '/me') return refuse(new Refused(500, 'internal', 'the request failed unexpectedly', 'Repeat the request. Ask an admin to read the control service log if it fails again.'))
    if (path === '/events') {
      res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-store' })
      res.write(': connected\n\n')
      const after = Number(url.searchParams.get('after') ?? events[0]!.seq)
      for (const ev of events.filter((e) => e.seq > after).reverse()) write(res, ev)
      streams.add(res)
      res.on('close', () => streams.delete(res))
      return
    }
    void read(req).then((body) => json(200, route(req.method!, path, url.searchParams, body, who, mode))).catch((e: unknown) => {
      if (e instanceof Refused) return refuse(e)
      console.error(e)
      refuse(new Refused(500, 'internal', String(e), ''))
    })
  }
}

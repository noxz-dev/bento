// The API of docs/ARCHITECTURE.md, answered from memory by Vite's dev server.
// /__mock?as=owner&mode=empty&to=/audit chooses who is signed in and what goes wrong.
import type { IncomingMessage, ServerResponse } from 'node:http'
import type { Connect } from 'vite'
import type { BentoEvent, ChangeResult, CreateRequest, Identity, JobRun, LogInstance, Plan, PlanAction, Role, Status, Summary, UpdateRequest } from '../src/api.ts'
import * as data from './data.ts'

const { environments, events, people } = data
const roles = { admin: people.admin, owner: people.anna, member: people.jonas, reader: { kind: 'user', id: 'lea.moreau@example.com', name: 'Léa Moreau' } } satisfies Record<string, Identity>
type Mode = 'normal' | 'empty' | 'error' | 'slow' | 'signed-out'

const streams = new Set<ServerResponse>()
function emit(ev: Parameters<typeof data.record>[0]) {
  const full = data.record(ev)
  for (const s of streams) write(s, full)
}
const write = (s: ServerResponse, ev: BentoEvent) => s.write(`id: ${ev.seq}\ndata: ${JSON.stringify(ev)}\n\n`)

class Refused extends Error {
  constructor(readonly status: number, readonly reason: string, message: string, readonly hint: string) { super(message) }
}
const missing = (what: string) => new Refused(404, 'not_found', `there is no ${what}`, 'Check the name with bento ls.')

function roleOf(e: Status, who: Identity): Role {
  if (who.admin || e.owners.some((o) => o.id === who.id || ('responsible' in o && o.responsible === who.id))) return 'owner'
  return e.members.some((m) => m.author.id === who.id) ? 'member' : 'reader'
}
const seen = (e: Status, who: Identity): Status => {
  const role = roleOf(e, who)
  return { ...e, role, login: role === 'reader' ? undefined : e.login }
}

/** The list holds less than the detail, exactly as core.Summary does. */
function summary(e: Status, who: Identity): Summary {
  const { id, name, state, owner, host, reserved_bytes, revision, branches, urls, problem, behind, old_catalog, created_at, expires_at, last_used } = e
  return { id, name, state, owner, role: roleOf(e, who), host, reserved_bytes, revision, branches, urls, problem, behind, old_catalog, created_at, expires_at, last_used }
}

/** Walks an environment through its steps, so that the live view has something to show. */
function drive(e: Status, steps: [Status['state'], Status['step'], string][], done: () => void) {
  const [head, ...rest] = steps
  if (!head) return done()
  const [state, step, message] = head
  Object.assign(e, { state, step, problem: undefined, reason: undefined, message: undefined, hint: undefined, next_actions: [] })
  emit({ env: e.id, env_name: e.name, type: 'state', actor: 'system:bento', state, step, revision: e.revision, message })
  setTimeout(() => drive(e, rest, done), 2500)
}
function settle(e: Status, message: string) {
  Object.assign(e, { state: 'ready', step: undefined, applied_revision: e.revision, host: e.host ?? 'host-2', reserved_bytes: e.reserved_bytes || 4.6 * 1024 ** 3, queue_position: undefined, waiting_for: [] })
  for (const c of Object.values(e.components)) c.state = c.kind === 'job' ? 'succeeded' : 'healthy'
  if (!Object.keys(e.urls).length) e.urls = { app: `https://app-${e.name}.envs.example.internal` }
  emit({ env: e.id, env_name: e.name, type: 'state', actor: 'system:bento', state: 'ready', revision: e.revision, message })
}
const deploy = (e: Status) => drive(e, [
  ['resolving', 'resolve', 'Resolving commits and images'], ['provisioning', 'provision', 'Creating databases'],
  ['migrating', 'migrate', 'Running migrator'], ['starting', 'start', 'Starting services'],
], () => settle(e, `Revision ${e.revision} is ready`))

function answer(e: Status, plan: Partial<Plan>, dry: boolean): ChangeResult {
  const actions = plan.actions ?? []
  return {
    name: e.name, id: e.id, revision: dry ? e.revision + 1 : e.revision, changed: actions.length > 0, dry_run: dry || undefined,
    plan: { recreates: [], destructive: actions.some((a) => a.destructive), memory_bytes: e.reserved_bytes || 4.6 * 1024 ** 3, notes: [], problems: [], ...plan, actions },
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

function change(e: Status, action: string, body: any, who: Identity): ChangeResult {
  const role = roleOf(e, who)
  const memberMay = ['redeploy', 'stop', 'start', 'update'].includes(action)
  if (role === 'reader' || (role === 'member' && !memberMay)) throw new Refused(403, 'forbidden', `only an owner of ${e.name} may do this`, 'Ask an owner of the environment or an admin.')
  const dry = !!body.dry_run
  const note = (message: string) => emit({ env: e.id, env_name: e.name, type: 'action', actor: `user:${who.id}`, message })
  const overridden = Object.keys(e.components).filter((c) => e.components[c]!.override)
  switch (action) {
    case 'redeploy': {
      const names = body.component ? [body.component] : Object.keys(e.components).filter((c) => e.components[c]!.kind === 'service')
      if (!dry) { note(`Redeployed ${body.component ?? 'everything'}`); deploy(e) }
      return answer(e, { actions: redo(names), recreates: names }, dry)
    }
    case 'refresh':
      if (!dry) { e.revision++; note('Refreshed the baseline'); deploy(e) }
      return answer(e, { actions: redo(['search', 'media', 'web']), recreates: ['media', 'search', 'web'] }, dry)
    case 'rollback': {
      const destructive = body.revision < e.revision - 2
      if (!dry) { e.revision++; note(`Rolled back to revision ${body.revision}`); deploy(e) }
      return answer(e, { actions: redo(overridden), recreates: overridden, problems: destructive ? [{ reason: 'data_reset_required', message: 'This environment has applied a migration that revision does not have. It needs a data reset.', component: 'migrator', missing: ['db/postgres/0142_backfill_cards.sql'], since: data.ago(0) }] : [] }, dry)
    }
    case 'reset-data':
      if (!dry) { note('Reset the data'); deploy(e) }
      return answer(e, { actions: [...wipe, ...redo(overridden)], recreates: overridden, data_effect: 'Every row, document and message in this environment is deleted' }, dry)
    case 'stop':
      Object.assign(e, { state: 'stopped', step: undefined, host: undefined, reserved_bytes: 0 })
      for (const c of Object.values(e.components)) if (c.kind === 'service') Object.assign(c, { state: 'stopped', memory_bytes: undefined })
      emit({ env: e.id, env_name: e.name, type: 'state', actor: `user:${who.id}`, state: 'stopped', message: 'Stopped' })
      return answer(e, {}, false)
    case 'start': deploy(e); return answer(e, {}, false)
    case 'extend':
      e.expires_at = new Date((e.expires_at ? Date.parse(e.expires_at) : Date.now()) + parseFloat(body.by) * 3_600_000).toISOString()
      note(`Extended the lifetime by ${body.by}`)
      return answer(e, {}, false)
    case 'owners': e.owners = body.owners; e.owner = body.owners[0]; note('Changed the owners'); return answer(e, {}, false)
    case 'join':
      e.members.push({ repo: body.repo, number: body.number, title: 'Suggested pull request', branch: 'feature/new', head: data.sha('new'), author: who, joined_by: 'suggestion', state: 'open' })
      note(`Added ${body.repo} #${body.number}`); e.revision++; deploy(e)
      return answer(e, { actions: redo([body.repo]) }, false)
    case 'destroy':
      if (!dry) {
        note('Destroyed by an owner')
        drive(e, [['destroying', 'teardown', 'Removing routes, containers and databases']], () => {
          environments.splice(environments.indexOf(e), 1)
          emit({ env: e.id, env_name: e.name, type: 'state', actor: 'system:bento', state: 'destroyed', message: 'Destroyed' })
        })
      }
      return answer(e, { memory_bytes: 0, data_effect: 'The databases, the vhost and everything in them are deleted', actions: [
        { step: 'teardown', description: 'removes the addresses' }, { step: 'teardown', description: 'removes 14 containers and their network' },
        { step: 'teardown', component: 'postgres', description: 'drops 2 databases', destructive: true }, { step: 'teardown', component: 'mongodb', description: 'drops 2 databases', destructive: true },
      ] }, dry)
    case 'update': {
      const u = body as UpdateRequest
      const names = [...Object.keys(u.set ?? {}), ...(u.remove ?? []), ...Object.keys(data.catalog.components).filter((c) => u.repositories?.[data.catalog.components[c]!.repository])]
      const modes = Object.keys(u.dependencies ?? {})
      const actions = names.length || modes.length ? [...modes.flatMap(() => wipe), ...redo(names)] : u.policy ? [{ step: 'report' as const, description: 'saves the settings' }] : []
      if (!dry && actions.length) {
        for (const c of u.remove ?? []) { Object.assign(e.components[c]!, { override: false, source: 'baseline', ref: 'main' }); delete e.branches[c] }
        for (const [c, o] of Object.entries(u.set ?? {})) { Object.assign(e.components[c]!, { override: true, source: `user:${who.id}`, ref: o.ref, commit: o.commit ?? data.sha(o.ref ?? c), pinned: o.pinned }); e.branches[c] = o.ref ?? '' }
        Object.assign(e.dependencies, u.dependencies); Object.assign(e.policy, u.policy)
        e.revision++; note('Changed the overrides'); deploy(e)
      }
      return answer(e, { actions, recreates: names, data_effect: modes.length ? `The data in ${modes.join(', ')} does not move along` : undefined }, dry)
    }
  }
  throw missing('such action')
}

function create(req: CreateRequest, who: Identity): ChangeResult {
  const branches = { ...req.repositories, ...Object.fromEntries(Object.entries(req.overrides).map(([c, o]) => [c, o.ref ?? o.commit!])) }
  const ref = Object.values(branches)[0]
  if (!ref) throw new Refused(422, 'invalid_request', 'overrides or repositories must name a branch', 'Correct the named field and repeat the request.')
  if (ref.includes('missing')) throw new Refused(404, 'ref_not_found', `${Object.keys(branches)[0]} has no branch ${ref}`, 'Push the branch or commit to the Git host first.')
  const own: Record<string, string> = {}
  for (const [c, d] of Object.entries(data.catalog.components)) if (req.repositories?.[d.repository] && d.scope !== 'shared') own[c] = req.repositories[d.repository]!
  for (const [c, o] of Object.entries(req.overrides)) own[c] = o.ref ?? ''
  const name = req.name ?? ref.split('/').at(-1)!.toLowerCase().replace(/[^a-z0-9]+/g, '-')
  const there = environments.find((e) => e.name === name)
  if (there && req.join) return change(there, 'update', { set: Object.fromEntries(Object.entries(own).map(([c, ref]) => [c, { ref }])), dry_run: req.dry_run }, who)
  if (there) throw new Refused(409, 'conflict', `an environment named ${name} exists with other branches`, 'Read the current state and repeat the request.')
  const e = data.build({ id: data.sha(name).replace(/^\d/, 'a').slice(0, 6), name, state: 'requested', owner: { ...who, admin: undefined }, age: 0, revision: 1, own, expires: 72 * 60, used: 0 })
  const result = answer(e, {
    actions: [{ step: 'place', description: 'reserves 4.6 GB on host-2' }, { step: 'provision', description: 'creates 6 databases and a vhost' }, { step: 'migrate', component: 'migrator', description: 'runs all migrations' }, ...redo(Object.keys(own))],
    notes: ['/webhooks/payments of api is public', 'reports has a writable root file system', 'billing may call api.stripe.com and sandbox.sepa.example:8443'],
  }, !!req.dry_run)
  if (!req.dry_run) {
    environments.push(e); data.jobs[e.id] = []
    emit({ env: e.id, env_name: e.name, type: 'action', actor: `user:${who.id}`, message: `Created with ${Object.keys(own).join(', ')}` })
    deploy(e)
  }
  return result
}

function instances(e: Status, component: string): LogInstance[] {
  const at = (minutes: number) => data.ago(minutes)
  const make = (id: string, revision: number, from: number, to?: number): LogInstance => ({ id, env: e.id, component, revision, host: e.host ?? 'host-1', started_at: at(from), ended_at: to === undefined ? undefined : at(to) })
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
  if (!instance) return { instance: { id: '', env: e.id, component, revision: e.revision, host: e.host ?? '', started_at: data.ago(0) }, lines: null, truncated: false }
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

function route(method: string, path: string, q: URLSearchParams, body: any, who: Identity, mode: Mode): unknown {
  const p = path.split('/').slice(1).map(decodeURIComponent)
  const key = `${method} /${p[0]}`
  const admin = () => { if (!who.admin) throw new Refused(403, 'forbidden', 'only a person with the admin role may do this', 'Ask an owner of the environment or an admin.') }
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
      case 'POST jobs': {
        const id = `run-${Date.now()}`
        const run: JobRun = { id, env: e.id, component: body.component, stage: 'on-demand', revision: e.revision, commit: body.commit ?? data.sha('main' + body.component), digest: 'sha256:0', actor: `user:${who.id}`, state: 'running', started_at: new Date().toISOString(), log_ref: data.sha(id).slice(0, 12) }
        data.jobs[e.id]!.unshift(run)
        emit({ env: e.id, env_name: e.name, type: 'job', actor: run.actor, message: `Started ${run.component}` })
        setTimeout(() => { Object.assign(run, { state: 'succeeded', exit_code: 0, finished_at: new Date().toISOString(), report_ref: 'x' }); emit({ env: e.id, env_name: e.name, type: 'job', actor: run.actor, message: `Job ${run.component} succeeded` }) }, 12_000)
        return run
      }
    }
    if (method === 'GET' && p[2] === 'jobs' && p[4] === 'report') return data.report
    if (method === 'POST') return change(e, p[2]!, body, who)
  }
  switch (key) {
    case 'GET /me': return { password: true, version: data.system.version, identity: who, quota: { environments: 3, lifetime: '72h0m0s', max_lifetime: '336h0m0s', idle_stop: '4h0m0s', changes_per_minute: 30 }, environments: environments.filter((e) => e.owner.id === who.id).length }
    case 'GET /environments': return mode === 'empty' ? null : environments.map((e) => summary(e, who))
    case 'POST /environments': return create(body, who)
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
    case 'PUT /secrets': admin(); data.secrets.splice(0, data.secrets.length, { used_by: [], environments: [], ...data.secrets.find((s) => s.name === p[1]), missing: undefined, name: p[1]!, grants: body.grants, updated_at: new Date().toISOString(), updated_by: who.id }, ...data.secrets.filter((s) => s.name !== p[1])); return undefined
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
      if (data.users.users.some((u) => u.id === body.email)) throw new Refused(409, 'conflict', `${body.email} has an account already`, 'Read the current state and repeat the request.')
      const user = { id: body.email, name: body.name, role: body.role, admin: body.role === 'admin', created_at: new Date().toISOString(), invited_until: link.expires_at, environments: 0, agents: 0 }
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

async function read(req: IncomingMessage): Promise<any> {
  let raw = ''
  for await (const c of req) raw += c
  return raw ? JSON.parse(raw) : {}
}

export function mockMiddleware(): Connect.NextHandleFunction {
  setInterval(() => {
    const e = environments.find((x) => x.name === 'saved-searches')
    if (e) emit({ env: e.id, env_name: e.name, type: 'job', actor: 'system:bento', message: 'Checked the addresses' })
  }, 45_000).unref()
  return (req, res, next) => {
    const url = new URL(req.url!, 'http://mock')
    const cookies = Object.fromEntries((req.headers.cookie ?? '').split('; ').map((c) => c.split('=') as [string, string]))
    if (url.pathname === '/__mock') {
      res.setHeader('Set-Cookie', [`mock_as=${url.searchParams.get('as') ?? 'admin'}; Path=/`, `mock_mode=${url.searchParams.get('mode') ?? 'normal'}; Path=/`])
      res.writeHead(302, { Location: url.searchParams.get('to') ?? '/' }).end()
      return
    }
    if (url.pathname.startsWith('/auth/')) {
      const next = url.searchParams.get('next') ?? '/'
      res.writeHead(303, { Location: url.pathname === '/auth/login' ? next : '/environments', 'Set-Cookie': `mock_mode=${url.pathname === '/auth/login' ? 'normal' : 'signed-out'}; Path=/` }).end()
      return
    }
    if (!url.pathname.startsWith('/api/v1')) return next()

    const mode = (cookies.mock_mode ?? 'normal') as Mode
    const who = roles[(cookies.mock_as ?? 'admin') as keyof typeof roles] ?? roles.admin
    const path = url.pathname.slice('/api/v1'.length)
    const json = (status: number, v: unknown) => {
      if (v === undefined) return void res.writeHead(204).end()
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

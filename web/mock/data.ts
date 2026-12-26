import type {
  BentoEvent, CapacityView, CatalogView, ComponentState, ComponentStatus, Descriptor, Identity, JobRun, LogLine,
  Member, NextAction, Pin, Problem, PullRequest, RefusedCall, Revision, SavedData, SecretInfo, State, Status, Step, SystemView, TestCounts, TestJob, Token, UserInfo, UsersView, Verdict,
} from '../src/api.ts'

const MB = 1024 * 1024
export const GB = 1024 * MB
const start = Date.now()
export const ago = (minutes: number) => new Date(start - minutes * 60_000).toISOString()
const inMinutes = (m: number) => ago(-m)
export const sha = (seed: string) => {
  let h = 2166136261
  let out = ''
  for (let i = 0; out.length < 40; i++) {
    for (const c of seed + i) h = Math.imul(h ^ c.charCodeAt(0), 16777619) >>> 0
    out += h.toString(16).padStart(8, '0')
  }
  return out.slice(0, 40)
}

export const people = {
  admin: { kind: 'user', id: 'mira.solberg@example.com', name: 'Mira Solberg', admin: true },
  anna: { kind: 'user', id: 'anna.keller@example.com', name: 'Anna Keller' },
  jonas: { kind: 'user', id: 'jonas.weber@example.com', name: 'Jonas Weber' },
  priya: { kind: 'user', id: 'priya.raman@example.com', name: 'Priya Raman' },
  tomas: { kind: 'user', id: 'tomas.lindqvist@example.com', name: 'Tomás Lindqvist' },
  bot: { kind: 'agent', id: 'review-bot', responsible: 'anna.keller@example.com' },
} satisfies Record<string, Identity>

type Row = [name: string, repo: string, reserve: number, limit: number, extra?: Partial<Descriptor>]
const pg = (...databases: string[]) => ({ postgres: { databases } })
const rows: Row[] = [
  ['gateway', 'platform', 32, 64, { nginx: 'nginx/gateway.conf', expose: { name: 'app', port: 8080, auth: 'self' }, needs: { services: ['api', 'web'], shared: ['auth'] } }],
  ['web', 'web', 128, 256, { needs: { services: ['api'] }, config: { NUXT_SESSION_PASSWORD: '{{ generated.web-session }}' } }],
  ['admin', 'web', 128, 256, { config: { SESSION_PASSWORD: '{{ generated.web-session }}', INTERNAL_KEY: '{{generated.internal-key.base64}}' }, expose: { name: 'admin', port: 3000, auth: 'edge' }, needs: { services: ['api'] } }],
  ['api', 'api', 512, 768, { needs: { dependencies: { ...pg('app'), rabbitmq: {} }, shared: ['auth'] }, expose: { name: 'api', port: 8000, auth: 'edge', public_paths: ['/webhooks/payments'] } }],
  ['worker', 'api', 256, 512, { needs: { dependencies: { ...pg('app'), rabbitmq: {} } }, egress: [{ host: 'api.stripe.com' }] }],
  ['scheduler', 'api', 128, 256, { needs: { dependencies: { rabbitmq: {} } } }],
  ['billing', 'billing', 384, 768, { needs: { dependencies: { ...pg('billing'), rabbitmq: {} } }, egress: [{ host: 'api.stripe.com' }, { host: 'sandbox.sepa.example', port: 8443 }] }],
  ['search', 'search', 512, 1024, { needs: { dependencies: { mongodb: { databases: ['search'] } } } }],
  ['catalogue', 'catalogue', 256, 512, { needs: { dependencies: { mongodb: { databases: ['catalogue'] } } } }],
  ['reports', 'reports', 512, 1024, { needs: { dependencies: { clickhouse: { databases: ['events'] } } }, writable_root: true }],
  ['notifications', 'notifications', 128, 256, { needs: { dependencies: { rabbitmq: {} } }, egress: [{ host: 'smtp.mailtrap.example', port: 2525, tcp: true }] }],
  ['media', 'media', 256, 512, { capabilities: ['CHOWN'] }],
  ['migrator', 'database', 256, 1024, { kind: 'job', stage: 'migrate', needs: { dependencies: pg('app', 'billing') } }],
  ['bootstrap', 'api', 128, 512, { kind: 'job', stage: 'bootstrap', needs: { dependencies: pg('app') } }],
  ['demo-data', 'database', 128, 512, { kind: 'job', stage: 'seed', needs: { dependencies: pg('app') } }],
  ['e2e', 'e2e-tests', 1024, 2048, { kind: 'job', stage: 'on-demand', timeout: '20m0s', needs: { services: ['gateway'] } }],
  ['auth', 'auth', 256, 512, { scope: 'shared' }],
]
const inOwnFolder = new Set(['api', 'worker', 'scheduler', 'billing'])
export const catalog: CatalogView = {
  base_domain: 'envs.example.internal',
  components: Object.fromEntries(rows.map(([component, repository, , , extra]) => [component, {
    component, kind: 'service', repository, image: `registry.internal/platform/${component}`, compose: {}, needs: {},
    origin: inOwnFolder.has(component) ? 'main' : 'central', ...extra,
  } satisfies Descriptor])),
  limits: Object.fromEntries(rows.map(([n, , r, l]) => [n, { reserve_bytes: r * MB, memory_bytes: l * MB, cpus: n === 'worker' || n === 'e2e' ? 2 : 1 }])),
  dependencies: {
    postgres: { name: 'postgres', engine: 'postgres', image: 'postgres:17.2', modes: ['shared', 'dedicated'], ports: [5432] },
    mongodb: { name: 'mongodb', engine: 'mongodb', image: 'mongo:8.0', modes: ['shared', 'dedicated'], ports: [27017] },
    clickhouse: { name: 'clickhouse', engine: 'clickhouse', image: 'clickhouse/clickhouse-server:25.3', modes: ['shared'], ports: [8123, 9000], server: { host: 'clickhouse.example.internal', tls: true } },
    rabbitmq: { name: 'rabbitmq', engine: 'rabbitmq', image: 'rabbitmq:4.0-management', modes: ['shared', 'dedicated'], ports: [5672] },
  },
}
const services = rows.filter(([, , , , x]) => x?.scope !== 'shared')

const hints: Record<string, [hint: string, actions: NextAction[]]> = {
  job_exit_nonzero: ['Read the job log, fix the cause and push, or reset the data.', ['read-logs', 'redeploy', 'reset-data']],
  service_unhealthy: ['Read the log of the named service. The state clears when it recovers.', ['read-logs', 'redeploy']],
  no_capacity: ['The environment is queued and starts when memory frees up. Destroy or stop another one to make room.', ['wait', 'destroy-other']],
  data_reset_required: ['The databases hold a migration this version does not have. Reset the data, or push a branch that contains it.', ['reset-data', 'push-fix']],
  tag_conflict: ['Two pull requests of one repository carry this tag. Remove one tag.', ['fix-tag']],
  provision_failed: ['Creating databases or credentials failed. Run bento doctor to check the shared servers, then redeploy.', ['redeploy', 'ask-admin']],
}

interface Spec {
  id: string; name: string; state: State; creator: Identity; age: number; revision: number; applied?: number
  host?: string; members?: Member[]; own?: Record<string, string>; pinned?: string[]; step?: Step
  problem?: Omit<Problem, 'since'> & { since?: number }; states?: Record<string, ComponentState>
  expires?: number; queue?: number; waiting?: string[]; behind?: string[]; dedicated?: string[]; used?: number
}
const pull = (repo: string, number: number, title: string, branch: string, author: Identity, joined_by: Member['joined_by'], extra: Partial<Member> = {}): Member => ({
  repo, number, title, branch, head: sha(branch + repo), author, joined_by, state: 'open',
  url: `https://devops.example.internal/Platform/_git/${repo}/pullrequest/${number}`, ...extra,
})

export function build(s: Spec): Status {
  const overrides: Record<string, { ref: string; commit: string; source: string }> = {}
  for (const m of s.members ?? []) {
    for (const [c, repo] of services) if (repo === m.repo) overrides[c] = { ref: m.branch, commit: m.head, source: `pr:${m.repo}#${m.number}` }
  }
  for (const [c, ref] of Object.entries(s.own ?? {})) overrides[c] = { ref, commit: sha(ref + c), source: `${s.creator.kind}:${s.creator.id}` }
  const running = s.state === 'ready' || s.state === 'degraded' || ((s.applied ?? 0) > 0 && s.state !== 'stopped')
  const components = Object.fromEntries(services.map(([c, , reserve, limit, x], i): [string, ComponentStatus] => {
    const job = x?.kind === 'job'
    const o = overrides[c]
    const state = s.states?.[c] ?? (x?.stage === 'on-demand' ? 'pending' : s.state === 'stopped' ? (job ? 'succeeded' : 'stopped') : running ? (job ? 'succeeded' : 'healthy') : 'pending')
    const uses = !job && (state === 'healthy' || state === 'unhealthy' || state === 'restarting')
    return [c, {
      state, kind: job ? 'job' : 'service', stage: x?.stage, commit: o?.commit ?? sha('main' + c), ref: o?.ref ?? 'main', source: o?.source ?? 'baseline', override: !!o,
      pinned: s.pinned?.includes(c), behind: o && i % 3 === 0 ? 4 : undefined, descriptor_origin: o && c === 'api' ? 'branch' : inOwnFolder.has(c) ? 'main' : 'central',
      exit_code: state === 'failed' ? 1 : state === 'succeeded' ? 0 : undefined, restarts: state === 'restarting' ? 6 : undefined,
      memory_bytes: uses ? Math.round((reserve * (0.55 + ((i * 37) % 60) / 100) + (c === 'search' ? limit * 0.42 : 0)) * MB) : undefined,
      reserve_bytes: reserve * MB, limit_bytes: limit * MB, instance: uses ? sha(s.id + c).slice(0, 12) : undefined,
    }]
  }))
  const reserved = s.host ? services.reduce((n, [, , r, , x]) => n + (x?.kind === 'job' ? 0 : r), 0) * MB + GB + (s.dedicated?.length ?? 0) * GB : 0
  const problem = s.problem && { ...s.problem, revision: s.revision, since: ago(s.problem.since ?? 8) }
  const [hint, next_actions] = (problem && hints[problem.reason]) ?? [undefined, []]
  const live = running || s.state === 'stopped'
  return {
    id: s.id, name: s.name, state: s.state, creator: s.creator, role: 'editor', mine: false, host: s.host, reserved_bytes: reserved, revision: s.revision,
    branches: Object.fromEntries(Object.entries(overrides).map(([c, o]) => [c, o.ref])),
    urls: live ? Object.fromEntries(['app', 'admin', 'api'].map((x) => [x, `https://${x}-${s.name}.envs.example.internal`])) : {},
    problem, behind: s.behind ?? [], old_catalog: s.name === 'checkout-v2' ? ['reports'] : [], created_at: ago(s.age), expires_at: s.expires ? inMinutes(s.expires) : undefined, last_used: ago(s.used ?? 6),
    step: s.step ?? problem?.step, reason: problem?.reason, message: problem?.message, hint, next_actions,
    components, dependencies: Object.fromEntries((s.dedicated ?? []).map((d) => [d, 'dedicated'])), applied_revision: s.applied ?? (running ? s.revision : 0),
    queue_position: s.queue, waiting_for: s.waiting ?? [], members: s.members ?? [],
    policy: { auto_update: true, idle_stop_after: s.creator.kind === 'agent' ? '1h0m0s' : '4h0m0s', on_schema_conflict: s.creator.kind === 'agent' ? 'reset' : 'ask', seed: 'none' },
    baseline: { ref: 'main', pinned_at: ago(60 * 14), commits: Object.fromEntries(services.map(([c]) => [c, sha('main' + c)])) },
    logs: problem?.component && `/environments/${s.name}/logs?component=${problem.component}&tail=200`,
    previous_logs: problem?.component && (s.applied ?? 0) > 0 ? `/environments/${s.name}/logs?component=${problem.component}&instance=${sha(s.id + problem.component + 'old').slice(0, 12)}` : undefined,
    login: live ? { username: 'admin@bento.test', password: 'plum-harbor-59-lantern', token: `eyJhbGciOiJIUzI1NiJ9.${sha(s.id)}${sha(s.id + 't')}`, expires_at: inMinutes(600) } : undefined,
    data_bytes: live ? { postgres: 412 * MB, mongodb: 96 * MB, clickhouse: 1740 * MB, rabbitmq: 2 * MB } : {},
  }
}

const { anna, jonas, priya, tomas, bot } = people
export const environments: Status[] = [
  build({
    id: 'k3f9ab', name: 'checkout-v2', state: 'failed', creator: anna, age: 60 * 53, revision: 7, applied: 6, host: 'host-1', step: 'migrate',
    members: [
      pull('api', 412, 'New checkout flow with saved cards', 'feature/checkout-v2', anna, 'tag'),
      pull('web', 988, 'Checkout: saved cards', 'feature/checkout-v2', jonas, 'suggestion'),
      pull('database', 131, 'Add payment_methods', 'feature/checkout-v2-schema', anna, 'comment'),
    ],
    problem: { step: 'migrate', reason: 'job_exit_nonzero', message: 'migrator exited with code 1', output: 'applying 0144_totals.sql\nERROR: relation "totals" already exists', component: 'migrator', attempts: 1 },
    states: { migrator: 'failed' }, expires: 60 * 19,
  }),
  build({ id: 'p7c2xd', name: 'saved-searches', state: 'ready', creator: priya, age: 60 * 27, revision: 4, host: 'host-1', members: [pull('search', 77, 'Saved searches', 'feature/saved-searches', priya, 'tag'), pull('api', 420, 'Endpoints for saved searches', 'feature/saved-searches', priya, 'tag')], used: 2, states: { billing: 'asleep' } }),
  build({ id: 'w4m8ze', name: 'invoice-pdf', state: 'degraded', creator: jonas, age: 60 * 80, revision: 12, host: 'host-2', members: [pull('billing', 208, 'Render invoices as PDF', 'jonas/invoice-pdf', jonas, 'comment')], problem: { step: 'start', reason: 'service_unhealthy', message: 'billing restarts again and again: 6 times in 10 minutes', component: 'billing', since: 22 }, states: { billing: 'restarting' } }),
  build({ id: 'b1t6qn', name: 'review-bot-4f21c', state: 'starting', creator: bot, age: 6, revision: 1, host: 'host-2', step: 'start', own: { api: 'agent/fix-rounding', billing: 'agent/fix-rounding' }, states: { migrator: 'succeeded', bootstrap: 'succeeded', gateway: 'healthy', api: 'starting', billing: 'starting', web: 'healthy', worker: 'starting', search: 'healthy', catalogue: 'starting', reports: 'starting' }, expires: 60 * 7.5, used: 1 }),
  build({ id: 'd9r5ty', name: 'sepa-refunds', state: 'ready', creator: anna, age: 60 * 24 * 6, revision: 19, applied: 18, host: 'host-1', dedicated: ['postgres'], members: [pull('billing', 199, 'SEPA refunds', 'feature/sepa-refunds', anna, 'tag'), pull('database', 126, 'refunds table', 'feature/sepa-refunds', tomas, 'cli')], problem: { step: 'resolve', reason: 'data_reset_required', message: 'This environment has applied 2 migrations that the new migrator does not have', component: 'migrator', missing: ['db/postgres/0142_refunds.sql', 'db/postgres/0143_refund_reasons.sql'], since: 95 } }),
  { ...build({ id: 'h2v7kl', name: 'admin-redesign', state: 'stopped', creator: tomas, age: 60 * 24 * 9, revision: 31, members: [pull('web', 951, 'Admin: new navigation', 'tomas/admin-redesign', tomas, 'tag')], used: 60 * 26 }), asleep: true },
  build({ id: 'n8x3wc', name: 'warehouse-sync', state: 'requested', creator: jonas, age: 3, revision: 1, step: 'place', queue: 1, own: { worker: 'jonas/warehouse-sync' }, problem: { step: 'place', reason: 'no_capacity', message: 'No host has 4 GB free', since: 3 }, expires: 60 * 71 }),
  build({ id: 'q5j1fs', name: 'faster-reports', state: 'resolving', creator: priya, age: 1, revision: 1, step: 'resolve', own: { reports: 'priya/faster-reports' }, waiting: ['reports'], states: { reports: 'waiting_image' }, expires: 60 * 72 }),
  build({ id: 'z6g4hu', name: 'main-like-prod-with-long-nam', state: 'ready', creator: people.admin, age: 60 * 24 * 12, revision: 3, host: 'host-2', own: { api: 'release/2026-12' }, pinned: ['api'], behind: ['baseline'], expires: 60 * 40, used: 180 }),
  build({ id: 'g5s2pw', name: 'cart-badges', state: 'ready', creator: jonas, age: 60 * 4, revision: 2, host: 'host-2', members: [pull('web', 997, 'Badges in the cart', 'jonas/cart-badges', jonas, 'tag')], used: 9 }),
  build({ id: 'c0y2oe', name: 'old-promo', state: 'destroying', creator: tomas, age: 60 * 24 * 15, revision: 8, step: 'teardown', host: 'host-1', members: [pull('web', 902, 'Promo banner', 'tomas/promo', tomas, 'tag', { state: 'abandoned' })], states: Object.fromEntries(services.map(([c]) => [c, 'stopped'])) }),
  build({ id: 'm0a1in', name: 'main', state: 'stopped', creator: { kind: 'system', id: 'bento' }, age: 60 * 24 * 90, revision: 88, used: 60 * 9 }),
]

/** What is open on the Git host. The members of the environments above are open as well. */
const free = (minutes: number, m: Member, extra: Partial<PullRequest> = {}) => ({ ...asOpen(m, minutes), ...extra })
const asOpen = (m: Member, minutes: number): PullRequest => ({
  repo: m.repo, number: m.number, title: m.title, branch: m.branch, target: 'main', head: m.head, author: m.author, mine: false, url: m.url,
  created_at: ago(minutes), components: services.filter(([, repo]) => repo === m.repo).map(([c]) => c).sort(),
})
export const savedData: SavedData[] = [
  { name: 'demo-shop', state: 'ready', from: 'checkout-v2', created_by: anna, created_at: ago(60 * 24 * 3), size_bytes: 412 * MB, dependencies: ['postgres'], left_out: ['clickhouse', 'mongodb', 'rabbitmq'], environments: ['saved-searches'], role: 'editor' },
  { name: 'ten-thousand-orders', state: 'ready', from: 'invoice-pdf', created_by: jonas, created_at: ago(60 * 5), size_bytes: 2300 * MB, dependencies: ['postgres'], left_out: ['mongodb'], environments: [], role: 'editor' },
  { name: 'refunds', state: 'failed', problem: 'postgres: the disk of the server is full', from: 'sepa-refunds', created_by: tomas, created_at: ago(60 * 26), dependencies: [], left_out: [], environments: [], role: 'editor' },
]
environments.find((e) => e.name === 'saved-searches')!.data = 'demo-shop'

export const pullRequests: PullRequest[] = [
  free(14, pull('web', 1003, 'Gift cards at the till', 'feature/gift-cards', anna, 'tag')),
  free(21, pull('api', 431, 'Gift cards: balance and redemption', 'feature/gift-cards', anna, 'tag'), { build: 'ready' }),
  free(47, pull('billing', 214, 'Book gift cards as liabilities', 'feature/gift-cards', jonas, 'tag'), { build: 'failed' }),
  free(180, pull('search', 81, 'Typo tolerance for product names, brands and categories in every language of the shop', 'priya/typo-tolerance', priya, 'tag'), { draft: true }),
  free(60 * 26, pull('api', 409, '[env] Rate limits per customer', 'tomas/rate-limits', tomas, 'tag'), { asks: 'rate-limits', dismissed: true }),
  free(60 * 50, pull('media', 58, 'WebP and AVIF thumbnails', 'tomas/thumbnails', tomas, 'tag')),
  ...environments.flatMap((e, i) => e.members.filter((m) => m.state === 'open').map((m, k) => asOpen(m, 60 * (30 + 9 * i + k)))),
].sort((a, b) => b.created_at.localeCompare(a.created_at))

export function revisionsOf(e: Status): Revision[] {
  const own = Object.entries(e.components)
  const causes: [string, string][] = [
    [`user:${anna.id}`, 'new commit on database #131'], [`user:${jonas.id}`, 'joined web #988'], ['system:bento', 'baseline refresh'],
    [`user:${anna.id}`, 'changed postgres to dedicated'], [`user:${e.creator.id}`, 'new commit on api #412'], [`user:${e.creator.id}`, 'created'],
  ]
  return Array.from({ length: Math.min(e.revision, 6) }, (_, i): Revision => {
    const number = e.revision - i
    const [actor, intent] = number === 1 ? [`${e.creator.kind}:${e.creator.id}`, 'created'] : causes[i]!
    return {
      env: e.id, revision: number, created_at: ago(8 + i * 190), cause: { actor, intent }, baseline: e.baseline, policy: e.policy,
      dependencies: i > 3 ? {} : e.dependencies,
      components: Object.fromEntries(own.map(([c, s], n): [string, Pin] => {
        const moved = (s.override && (n + i) % 3 === 0) || (i > 2 && n % 4 === 0)
        const override = s.override && !(i > 1 && c === 'web')
        return [c, { commit: moved ? sha(c + number) : override ? s.commit : sha('main' + c), ref: override ? s.ref! : 'main', source: override ? s.source : 'baseline', override }]
      })),
    }
  })
}

let seq = 4000
export const events: BentoEvent[] = []
export function record(ev: Omit<BentoEvent, 'seq' | 'at'> & { at?: string }): BentoEvent {
  const full = { at: new Date().toISOString(), ...ev, seq: ++seq }
  events.unshift(full)
  return full
}
export const on = (e: Status) => ({ env: e.id, env_name: e.name })
const [checkout, searches, invoice, agentEnv, sepa, redesign, warehouse, reports] = environments as [Status, Status, Status, Status, Status, Status, Status, Status]
for (let i = 60; i > 0; i--) record({ at: ago(300 + i * 47), ...on([searches, checkout, sepa, invoice][i % 4]!), type: i % 3 ? 'revision' : 'job', actor: i % 5 ? `user:${jonas.id}` : 'system:bento', revision: 60 - i, message: i % 3 ? `Revision ${60 - i}: new commit on api #4${10 + (i % 9)}` : 'Job migrator succeeded in 14 s' })
record({ at: ago(290), type: 'sweep', actor: 'system:bento', message: 'The orphan sweep stopped itself: it would remove 5 environments’ resources' })
record({ at: ago(240), type: 'admin', actor: `user:${people.admin.id}`, message: 'Allowed calls to sandbox.sepa.example:8443 for billing' })
record({ at: ago(200), type: 'admin', actor: `user:${people.admin.id}`, message: 'Set the secret STRIPE_KEY for billing, worker' })
record({ at: ago(95), ...on(sepa), type: 'state', actor: 'system:bento', state: 'ready', step: 'resolve', reason: 'data_reset_required', revision: 19, message: 'Revision 19 is held back. Revision 18 keeps running' })
record({ at: ago(60 * 1.5), ...on(redesign), type: 'action', actor: 'system:bento', message: 'Stopped after 4 hours without use' })
record({ at: ago(60 * 26), ...on(sepa), type: 'move', actor: 'system:bento', step: 'place', message: 'Stays on host host-1, because the move to host-2 failed: the data is larger than 50 GiB' })
record({ at: ago(64), ...on(searches), type: 'move', actor: 'system:bento', step: 'place', message: 'Moves to host host-1, because the memory of host-2 has been short for 6 minutes, and this environment uses 12 % of it' })
record({ at: ago(62), ...on(searches), type: 'move', actor: 'system:bento', step: 'place', message: 'Moved from host host-2 to host-1' })
record({ at: ago(22), ...on(invoice), type: 'state', actor: 'system:bento', state: 'degraded', reason: 'service_unhealthy', revision: 12, message: 'billing restarts again and again' })
record({ at: ago(9), ...on(checkout), type: 'revision', actor: `user:${anna.id}`, revision: 7, message: 'Revision 7: new commit on database #131' })
record({ at: ago(8.6), ...on(checkout), type: 'state', actor: 'system:bento', state: 'migrating', step: 'migrate', revision: 7, message: 'Running migrator' })
record({ at: ago(8), ...on(checkout), type: 'state', actor: 'system:bento', state: 'failed', step: 'migrate', reason: 'job_exit_nonzero', revision: 7, message: 'migrator exited with code 1' })
record({ at: ago(6), ...on(agentEnv), type: 'action', actor: 'agent:review-bot', message: 'Created with api, billing on agent/fix-rounding' })
record({ at: ago(3), ...on(warehouse), type: 'state', actor: 'system:bento', state: 'requested', step: 'place', reason: 'no_capacity', message: 'Queued at position 1' })
record({ at: ago(1), ...on(reports), type: 'state', actor: 'system:bento', state: 'resolving', step: 'resolve', message: 'Waiting for the image of reports' })

const job = (e: Status, n: number, j: Partial<JobRun> & Pick<JobRun, 'component' | 'stage' | 'state'>): JobRun => ({
  id: `run-${e.id}-${n}`, env: e.id, revision: e.revision, commit: e.components[j.component]?.commit ?? sha('main' + j.component), digest: `sha256:${sha(j.component)}`,
  actor: 'system:bento', started_at: ago(n * 40), finished_at: ago(n * 40 - 0.4), exit_code: 0, log_ref: sha(e.id + j.component + n).slice(0, 12), ...j,
})
export const jobs: Record<string, JobRun[]> = Object.fromEntries(environments.map((e) => [e.id, []]))
jobs[checkout.id] = [
  job(checkout, 0.2, { component: 'migrator', stage: 'migrate', state: 'failed', exit_code: 1 }),
  job(checkout, 3, { component: 'e2e', stage: 'on-demand', state: 'failed', exit_code: 2, revision: 6, actor: `user:${jonas.id}`, finished_at: ago(114), report_ref: 'x' }),
  job(checkout, 5, { component: 'e2e', stage: 'on-demand', state: 'timeout', exit_code: undefined, revision: 5, actor: 'agent:review-bot', finished_at: ago(180) }),
  job(checkout, 7, { component: 'migrator', stage: 'migrate', state: 'succeeded', revision: 5 }),
  job(checkout, 60, { component: 'bootstrap', stage: 'bootstrap', state: 'succeeded', revision: 1 }),
]
jobs[searches.id] = [
  job(searches, 0.05, { component: 'e2e', stage: 'on-demand', state: 'running', exit_code: undefined, finished_at: undefined, actor: `user:${priya.id}` }),
  job(searches, 6, { component: 'e2e', stage: 'on-demand', state: 'succeeded', actor: `user:${priya.id}`, finished_at: ago(233), report_ref: 'x' }),
  job(searches, 9, { component: 'migrator', stage: 'migrate', state: 'succeeded' }),
]

// What the test jobs say, by environment.
const none: TestCounts = { total: 0, passed: 0, broken: 0, flaky: 0, already_broken: 0, skipped: 0, new: 0, missing: 0 }
const testJob = (job: string, state: TestJob['state'], more: Partial<TestJob> = {}): TestJob => ({ job, state, runs: [], counts: none, cases: [], files: [], compared_with_main: true, ...more })
function tested(name: string, state: Verdict['state'], summary: string, jobs: TestJob[]) {
  const e = environments.find((x) => x.name === name)!
  const counts = Object.fromEntries(Object.keys(none).map((k) => [k, jobs.reduce((n, j) => n + j.counts[k as keyof TestCounts], 0)])) as unknown as TestCounts
  e.tests = { revision: e.revision, attempt: 1, state, summary, counts, jobs, compared_with_main: jobs.some((j) => j.counts.total > 0), started_at: ago(20) }
}
const auto = (e: Status, n: number, state: JobRun['state'], j: Partial<JobRun> = {}) => {
  const run = job(e, n, { component: 'e2e', stage: 'on-demand', state, automatic: true, attempt: 1, exit_code: state === 'succeeded' ? 0 : state === 'failed' ? 1 : undefined, report_ref: 'x', finished_at: state === 'running' ? undefined : ago(n * 40 - 2.6), ...j })
  jobs[e.id] = [run, ...jobs[e.id]!]
  return run.id
}
const named = (name: string) => environments.find((e) => e.name === name)!
const firstRun = auto(searches, 0.6, 'failed')
const secondRun = auto(searches, 0.5, 'failed')
tested('saved-searches', 'failed', '2 of 46 tests broke, 1 flaky, 1 already broken on main', [
  testJob('e2e', 'failed', {
    runs: [firstRun, secondRun], counts: { ...none, total: 46, passed: 39, broken: 2, flaky: 1, already_broken: 1, skipped: 3, new: 4, missing: 1 },
    cases: [
      { class: 'searches.spec.ts › Saved searches › as a customer who has bought something before', name: 'keeps a search after signing in again', result: 'broken', run: firstRun, new: true, message: "Error: expect(locator).toHaveText(expected)\nExpected: \"Winter jackets\"\nReceived: \"Something went wrong\"\n    at searches.spec.ts:41:31", files: ['test-results/searches-keeps-a-search/test-failed-1.png', 'test-results/searches-keeps-a-search-phone/test-failed-1.png', 'test-results/searches-keeps-a-search/answer.txt', 'test-results/searches-keeps-a-search/trace.zip'] },
      { class: 'searches.spec.ts › Saved searches', name: 'GET /api/v1/customers/8812/saved-searches?with=notifications&sort=created_at:desc answers with every search of the customer', result: 'broken', run: firstRun, message: 'expected status 200, got 500', files: ['answers/saved-searches.txt'] },
      { class: 'cart.spec.ts › Cart', name: 'counts the items', result: 'flaky', run: firstRun, message: 'Timeout 5000ms exceeded', files: [] },
      { class: 'login.spec.ts › Sign in', name: 'remembers the language', result: 'already_broken', run: firstRun, message: "expected 'de', got 'en'", files: [] },
    ],
    files: [{ run: firstRun, name: 'server.log' }, { run: secondRun, name: 'server.log' }],
  }),
  testJob('smoke', 'skipped', { reason: 'nothing that it covers comes from a branch' }),
])
tested('main-like-prod-with-long-nam', 'passed', '43 tests passed', [testJob('e2e', 'passed', { runs: [auto(named('main-like-prod-with-long-nam'), 0.7, 'succeeded')], counts: { ...none, total: 46, passed: 43, skipped: 3, new: 1 } })])
auto(sepa, 0.4, 'failed', { report_ref: undefined, log_ref: undefined, problem: 'the image reg.example.internal/platform/e2e:4f21c is not in the registry' })
tested('sepa-refunds', 'failed', 'e2e could not run: the image reg.example.internal/platform/e2e:4f21c is not in the registry', [testJob('e2e', 'could_not_run', { reason: 'the image reg.example.internal/platform/e2e:4f21c is not in the registry' })])
auto(named('cart-badges'), 0.3, 'cancelled', { problem: 'the environment changes', report_ref: undefined })
auto(named('cart-badges'), 0.05, 'running', { report_ref: undefined })
tested('cart-badges', 'running', 'Running e2e', [testJob('e2e', 'running'), testJob('smoke', 'waiting')])
tested('review-bot-4f21c', 'waiting', 'The tests run when the environment is ready', [testJob('e2e', 'waiting')])

/** A file of a report. */
export const reportFile = (name: string) => name === 'report-not-kept.txt' ? 'The report was not kept: it is larger than 4194304 bytes. Several files count as the tar archive they are sent in.\n' : name.endsWith('.txt')
  ? 'GET /api/v1/customers/8812/saved-searches\nHTTP/1.1 500 Internal Server Error\nContent-Type: application/json\n\n{"error":"column \\"notify\\" does not exist"}\n'
  : name.endsWith('.log') ? 'listening on :3000\nGET / 200 12ms\n' : 'PK\0\0'
jobs[invoice.id] = [
  job(invoice, 1.2, { component: 'unit', stage: 'on-demand', state: 'failed', exit_code: 1, actor: `user:${jonas.id}`, finished_at: ago(45), report_ref: 'huge' }),
  job(invoice, 2, { component: 'smoke', stage: 'on-demand', state: 'failed', exit_code: 3, actor: `user:${jonas.id}`, report_ref: 'odd' }),
  job(invoice, 3, { component: 'e2e', stage: 'on-demand', state: 'failed', exit_code: 1, actor: `user:${jonas.id}`, report_ref: 'unreadable' }),
  job(invoice, 4, { component: 'e2e', stage: 'on-demand', state: 'failed', exit_code: 1, actor: `user:${jonas.id}`, report_ref: 'gone' }),
  job(invoice, 5, { component: 'e2e', stage: 'on-demand', state: 'failed', exit_code: 137, actor: `user:${jonas.id}` }),
  ...jobs[invoice.id]!,
]
export const report = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites tests="42" failures="2" time="388.1">
  <testsuite name="checkout" tests="18" failures="2">
    <testcase name="pays with a saved card" time="21.4">
      <failure message="expected 'Paid', found 'Try again'">at checkout.spec.ts:88</failure>
    </testcase>
  </testsuite>
</testsuites>
`

const chatter = [
  'GET /v1/cart 200 11ms', 'GET /v1/customers/8812/cards 200 7ms', 'POST /v1/checkout 201 86ms', 'consumer ready queue=orders.created prefetch=20',
  'cache refreshed keys=214', 'GET /healthz 200 0ms', 'slow query 412ms: select id, total from orders where customer_id = $1 order by created_at desc limit 50', 'published order.paid id=01HZX3',
]
const migration = [
  'connecting to gate:5432/env_k3f9ab_app', 'schema version 0140', 'applying 0141_payment_methods.sql', 'applying 0142_backfill_cards.sql',
]
export function logLines(component: string, from: number, count: number, stepMs: number): LogLine[] {
  return Array.from({ length: count }, (_, i): LogLine => {
    const at = new Date(from + i * stepMs).toISOString()
    if (component === 'migrator') return { at, stream: 'stdout', text: migration[i % migration.length]! }
    if (i % 37 === 11) return { at, stream: 'stderr', text: 'warning: retrying connection to rabbitmq (attempt 2)' }
    return { at, stream: 'stdout', text: `level=info component=${component} ${chatter[(i * 5) % chatter.length]}` }
  })
}
export const migrationFailure = (at: number): LogLine[] => [
  'ERROR: column "fingerprint" contains null values', '  in 0142_backfill_cards.sql, line 14:', '  alter table payment_methods alter column fingerprint set not null;', 'migration stopped, 1 applied, 1 failed',
].map((text, i) => ({ at: new Date(at + i).toISOString(), stream: 'stderr', text }))

export function capacity(): Omit<CapacityView, 'queue'> {
  const host = (id: string, total: number, limits: number, more: object) => {
    const on = environments.filter((e) => e.host === id)
    return {
      id, version: '1.4.0', docker_version: '28.1.1', memory_total: total * GB, memory_used: Math.round(total * 0.61 * GB), cpus: 16, cpu_used: 0.34, disk_total: 960 * GB, disk_free: 402 * GB, platform: false,
      started_at: ago(60 * 24 * 21), draining: false, connected: true, last_heartbeat: new Date(Date.now() - 4000).toISOString(), capacity_bytes: (total - 4) * GB,
      reserved_bytes: on.reduce((n, e) => n + e.reserved_bytes, 0), limit_bytes: limits * GB, environments: on.map((e) => e.name), ...more, ...hostChanges[id],
    }
  }
  const containers = environments.filter((e) => e.host).length
  return {
    hosts: [host('host-1', 48, 27.5, { platform: true, capacity_bytes: 18 * GB }), host('host-2', 32, 31, { disk_free: 120 * GB, memory_used: 29.6 * GB, cpu_used: 0.71, hot_since: ago(7) }), host('host-4', 32, 0, { memory_used: 2.1 * GB, cpu_used: 0.02 }), host('host-3', 32, 0, { connected: false, memory_used: 0, cpu_used: 0, last_heartbeat: ago(47) })],
    max_environments: 14, last_snapshot: ago(3), balances: true, moves: events.filter((e) => e.type === 'move').slice(0, 20),
    components: Object.fromEntries(services.map(([c, , reserve, limit], i) => {
      const f = [0.45, 0.8, 0.35, 1.18, 0.7, 0.3, 1.02, 1.6, 0.9, 0.75, 0.4, 0.66][i] ?? 0
      const learned = f ? Math.max(32, Math.ceil(Math.min(limit, reserve * f * 1.2) / 16) * 16) : 0
      const own = reserve !== 256 // as if 256 MB were the default
      const far = own && learned > 0 && (reserve > learned * 1.5 || learned > reserve * 1.5)
      return [c, {
        ...catalog.limits[c]!, containers: f ? containers : 0, used_avg_bytes: Math.round(reserve * f * MB), used_max_bytes: Math.round(Math.min(limit * 0.97, reserve * f * 1.3) * MB),
        ...(learned && { learned_bytes: learned * MB }), ...(learned && !own && { counts_learned: true }), ...(far && { suggested_reserve_bytes: learned * MB }),
      }]
    })),
    shared: {
      postgres: { ok: true, at: ago(0.4) }, mongodb: { ok: true, at: ago(0.4) }, rabbitmq: { ok: true, at: ago(0.4) }, auth: { ok: true, at: ago(0.4) },
      clickhouse: { ok: false, message: 'dial tcp 10.20.4.11:9000: connection refused', at: ago(0.4) },
    },
  }
}
export const hostChanges: Record<string, { draining?: boolean }> = {}
export const secrets: SecretInfo[] = [
  { name: 'oauth-client-secret', grants: [], missing: true, used_by: ['auth'], environments: [], updated_at: '0001-01-01T00:00:00Z', updated_by: '' },
  { name: 'STRIPE_KEY', used_by: ['billing', 'worker'], environments: ['checkout-v2', 'invoice-pdf'], grants: ['billing', 'worker'], updated_at: ago(200), updated_by: `user:${people.admin.id}` },
  { name: 'MAILTRAP_PASSWORD', used_by: ['notifications', 'worker'], environments: ['checkout-v2'], grants: ['notifications'], updated_at: ago(60 * 24 * 33), updated_by: `user:${people.admin.id}` },
  { name: 'MAPS_KEY', used_by: [], environments: [], grants: [], updated_at: ago(60 * 24 * 2), updated_by: `user:${people.admin.id}` },
]
const user = (p: { id: string; name: string }, more: Partial<UserInfo> = {}): UserInfo => ({
  id: p.id, name: p.name, role: 'member', admin: more.role === 'admin', created_at: ago(60 * 24 * 60), has_password: true, last_seen: ago(12), environments: environments.filter((e) => e.creator.id === p.id).length, agents: 0, ...more,
})
export const users: UsersView = {
  sign_in: 'admin-link', invited_only: false,
  users: [
    user(people.admin, { role: 'admin', fixed: true, last_seen: ago(0) }), user(anna, { agents: 1 }), user(jonas, { last_seen: ago(60 * 26) }),
    user(priya, { has_password: false, last_seen: undefined, invited_until: inMinutes(60 * 24 * 5) }), user(tomas, { blocked: true, last_seen: ago(60 * 24 * 19) }),
  ],
}
const build2 = sha('0.2.0') + sha('b').slice(0, 24)
export const system: SystemView = {
  version: '0.2.0+61be516', build: build2, platform: 'linux/amd64', started_at: ago(50), last_snapshot: ago(3), snapshot_to: '/var/backups/bento', key_file: '/etc/bento/secret.key',
  certificate_ends: inMinutes(60 * 24 * 11), git_token_ends: inMinutes(60 * 24 * 120),
  hosts: [
    { id: 'host-1', version: '0.2.0+61be516', build: build2, platform: 'linux/amd64', docker_version: '29.1.0', connected: true, started_at: ago(48), state: 'current', can_update: false },
    { id: 'host-2', version: '0.1.0+e15a9fb', build: sha('0.1.0'), platform: 'linux/amd64', docker_version: '28.1.1', connected: true, started_at: ago(60 * 24 * 21), state: 'outdated', can_update: true, problem: 'bento 0.2.0 did not reach the control service in 3 starts' },
    { id: 'host-3', version: '0.1.0', docker_version: '28.1.1', connected: false, started_at: ago(60 * 24 * 40), state: 'outdated', can_update: false, manual: 'It is not connected. Start its runner first.' },
    { id: 'host-4', version: '0.1.0+e15a9fb', build: sha('0.1.0'), platform: 'linux/amd64', docker_version: '29.1.0', connected: true, started_at: ago(60 * 24 * 21), state: 'outdated', can_update: true },
  ],
  alerts: [{ rule: 'host_silent', title: 'Host host-3 does not answer', text: 'The last heartbeat came 47 minutes ago.', since: ago(44), delivered: false }],
  notices: [
    { kind: 'certificate', level: 'warning', title: 'The certificate expires soon', text: 'It ends on 2027-01-03. Replace /etc/bento/tls.crt and its key. Bento takes them over within a minute.' },
    { kind: 'secret', level: 'warning', title: 'Secrets are missing', text: 'The catalog uses oauth-client-secret, and nobody has set a value. The components that need them cannot start.' },
    { kind: 'version', level: 'info', title: 'Runners differ from the control service', text: 'host-2, host-3, host-4: another build of bento than the control service, which is 0.2.0+61be516.' },
  ],
}
export const tokens: Token[] = [
  { id: 't1', identity: bot, purpose: 'agent', created_at: ago(60 * 24 * 12), expires_at: inMinutes(60 * 24 * 78) },
  { id: 't2', identity: { kind: 'pipeline', id: 'api' }, purpose: 'pipeline', created_at: ago(60 * 24 * 40) },
  { id: 't3', identity: { kind: 'runner', id: 'host-1' }, purpose: 'runner', platform: true, created_at: ago(60 * 24 * 90) },
  { id: 't4', identity: anna, purpose: 'login', created_at: ago(60 * 24 * 2), expires_at: inMinutes(60 * 24 * 28) },
]
export const refused: RefusedCall[] = [
  { env: 'checkout-v2', host: 'js.stripe.com', port: 443, count: 214, last: ago(2) },
  { env: 'invoice-pdf', host: 'fonts.googleapis.com', port: 443, count: 31, last: ago(24) },
  { env: 'saved-searches', host: 'telemetry.nextjs.org', port: 443, count: 6, last: ago(190) },
]

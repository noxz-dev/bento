// The HTTP API as the dashboard sees it. The types follow internal/core, and Me
// follows internal/api; docs/ARCHITECTURE.md lists the paths.
// Go encodes an empty slice or map as null, so every answer is completed here
// and the rest of the app never checks for it.

export type Kind = 'service' | 'job'
export type Stage = 'migrate' | 'bootstrap' | 'seed' | 'on-demand'
export type Mode = 'shared' | 'dedicated'
export type Role = 'editor' | 'reader'
export type State =
  | 'requested' | 'resolving' | 'provisioning' | 'migrating' | 'starting' | 'ready'
  | 'degraded' | 'stopped' | 'failed' | 'destroying' | 'destroyed'
export type Step =
  | 'resolve' | 'place' | 'provision' | 'render' | 'migrate' | 'bootstrap'
  | 'start' | 'seed' | 'expose' | 'report' | 'teardown'
export type NextAction =
  | 'redeploy' | 'reset-data' | 'push-fix' | 'update-branch' | 'wait' | 'read-logs'
  | 'destroy-other' | 'fix-request' | 'fix-tag' | 'ask-admin' | 'sign-in' | 'confirm'
export type ComponentState =
  | 'pending' | 'waiting_image' | 'starting' | 'healthy' | 'unhealthy' | 'restarting'
  | 'exited' | 'asleep' | 'succeeded' | 'failed' | 'stopped'
/** Go duration text, such as "72h0m0s". */
export type Duration = string
/** RFC 3339. */
export type Time = string

export interface Identity {
  kind: 'user' | 'agent' | 'pipeline' | 'runner' | 'system'
  id: string
  name?: string
  admin?: boolean
  responsible?: string
}

export interface Quota {
  lifetime?: Duration
  max_lifetime?: Duration
  idle_stop: Duration
  changes_per_minute?: number
}
export interface Me {
  identity: Identity
  quota: Quota
  /** The person signs in with a password of Bento's own. */
  password?: boolean
  /** Of the control service. */
  version?: string
}

export interface Problem {
  step?: Step
  reason: string
  message: string
  component?: string
  revision?: number
  missing?: string[]
  since: Time
  attempts?: number
  output?: string
}

export interface Summary {
  id: string
  name: string
  state: State
  creator: Identity
  role: Role
  /** The caller created it or has work in it. */
  mine: boolean
  host?: string
  /** The host it is on its way to. */
  move_to?: string
  reserved_bytes: number
  revision: number
  branches: Record<string, string>
  urls: Record<string, string>
  problem?: Problem
  behind: string[]
  /** Components that the central catalog describes differently by now. */
  old_catalog: string[]
  created_at: Time
  expires_at?: Time
  last_used: Time
  /** Stopped because nobody used it. A visit starts it. */
  asleep?: boolean
  /** Of the tests of the newest revision. Only a list has it; a Status has the whole verdict. */
  test_state?: TestState
}

export type TestState = 'waiting' | 'running' | 'passed' | 'failed'
export interface TestCounts {
  total: number
  passed: number
  broken: number
  flaky: number
  already_broken: number
  skipped: number
  /** Not known on main. */
  new: number
  /** Known on main, absent here. */
  missing: number
}
/** A case that did not simply pass. Its text comes from a branch. */
export interface TestCase {
  class?: string
  name: string
  /** Only a broken one, which fails here and not on main, fails the verdict. */
  result: 'broken' | 'flaky' | 'already_broken'
  new?: boolean
  /** It stands for the job and not for a case in its report. */
  whole_job?: boolean
  message?: string
  /** The job run in which it failed. */
  run: string
  /** Names of files in the report of that run. */
  files: string[]
}
/** A file in the report of a job run. */
export interface TestFile { run: string; name: string }
export interface TestJob {
  job: string
  state: TestState | 'could_not_run' | 'skipped'
  /** Why it waits, was skipped or could not run. */
  reason?: string
  /** Job runs that count, the oldest first. */
  runs: string[]
  counts: TestCounts
  cases: TestCase[]
  /** How many were left out. */
  more_cases?: number
  /** Those that no case names. */
  files: TestFile[]
  more_files?: number
  compared_with_main: boolean
}
/** What the test jobs say about the newest revision, next to main. */
export interface Verdict {
  revision: number
  state: TestState
  summary: string
  attempt: number
  started_at?: Time
  finished_at?: Time
  compared_with_main: boolean
  counts: TestCounts
  jobs: TestJob[]
}

export interface ComponentStatus {
  state: ComponentState
  kind: Kind
  /** Of a job. */
  stage?: Stage
  commit: string
  ref?: string
  source: string
  override: boolean
  pinned?: boolean
  behind?: number
  descriptor_origin?: 'branch' | 'main' | 'central'
  exit_code?: number
  restarts?: number
  memory_bytes?: number
  reserve_bytes?: number
  limit_bytes?: number
  instance?: string
}

export interface Member {
  repo: string
  number: number
  title: string
  branch: string
  head: string
  author: Identity
  url?: string
  joined_by: 'tag' | 'comment' | 'suggestion' | 'cli'
  state: 'open' | 'completed' | 'abandoned'
  merge_commit?: string
}

export interface PullKey { repo: string; number: number }
/** An open pull request, as Bento read it last. */
export interface PullRequest extends PullKey {
  title: string
  branch: string
  target: string
  head: string
  draft?: boolean
  author: Identity
  mine: boolean
  url?: string
  created_at: Time
  /** Of its repository, by the central catalog. */
  components: string[]
  /** Missing when Bento does not know. */
  build?: 'ready' | 'failed'
  /** Where it is now. */
  environment?: { name: string; state: State; role: Role; joined_by?: Member['joined_by'] }
  /** The environment that its title asks for. */
  asks?: string
  /** Somebody took it out, or destroyed its environment. */
  dismissed?: boolean
}
export interface PullRequestsView {
  pull_requests: PullRequest[]
  /** Missing before the first read. */
  read_at?: Time
  /** Repositories that could not be read, or not yet. */
  unread: string[]
}

export interface Policy {
  auto_update: boolean
  idle_stop_after: Duration
  on_schema_conflict: 'ask' | 'reset'
  seed: string
}
export interface Baseline { ref: string; pinned_at: Time; commits: Record<string, string> }
export interface Login { username?: string; password?: string; token?: string; expires_at?: Time }

export interface Status extends Summary {
  step?: Step
  reason?: string
  message?: string
  output?: string
  hint?: string
  next_actions: NextAction[]
  components: Record<string, ComponentStatus>
  dependencies: Record<string, Mode>
  applied_revision: number
  queue_position?: number
  waiting_for: string[]
  members: Member[]
  policy: Policy
  baseline: Baseline
  logs?: string
  previous_logs?: string
  login?: Login
  data_bytes: Record<string, number>
  /** Saved data that a reset loads. */
  data?: string
  /** Missing when no job tests the environment by itself. */
  tests?: Verdict
}

export interface SavedData {
  name: string
  state: 'ready' | 'saving' | 'failed'
  problem?: string
  from: string
  created_by: Identity
  created_at: Time
  size_bytes?: number
  dependencies: string[]
  /** These start empty. */
  left_out: string[]
  environments: string[]
  role: Role
}
/** Without a choice the environment gets what it started with. */
export interface ResetRequest { data?: string; empty?: boolean; confirm?: boolean; dry_run?: boolean }

/** `source` is set by the server. */
export interface Override { ref?: string; commit?: string; pinned?: boolean }
export interface PolicyPatch {
  auto_update?: boolean
  idle_stop_after?: Duration
  on_schema_conflict?: 'ask' | 'reset'
  seed?: string
}
export interface CreateRequest {
  name?: string
  overrides: Record<string, Override>
  repositories?: Record<string, string>
  /** At most one of each repository. The environment follows them. */
  pull_requests?: PullKey[]
  dependencies?: Record<string, Mode>
  policy?: PolicyPatch
  lifetime?: Duration
  /** Name of saved data that a new environment starts with. */
  data?: string
  dry_run?: boolean
  /** Add to an environment of that name instead of requiring the same branches. */
  join?: boolean
}
export interface UpdateRequest {
  set?: Record<string, Override>
  repositories?: Record<string, string>
  remove?: string[]
  dependencies?: Record<string, Mode>
  policy?: PolicyPatch
  confirm?: boolean
  dry_run?: boolean
}
export interface RedeployRequest {
  component?: string
  refresh_baseline?: boolean
  skip_job_wait?: boolean
  dry_run?: boolean
}

export interface PlanAction { step: Step; component?: string; description: string; destructive?: boolean }
export interface Plan {
  actions: PlanAction[]
  recreates: string[]
  destructive: boolean
  data_effect?: string
  memory_bytes: number
  notes: string[]
  problems: Problem[]
}
export interface ChangeResult {
  name: string
  id?: string
  revision?: number
  changed: boolean
  dry_run?: boolean
  plan: Plan
  /** The people besides the caller whose work is in the environment. */
  others: Identity[]
}

export interface Pin { commit: string; ref: string; source: string; override: boolean; pinned?: boolean }
export interface Revision {
  env: string
  revision: number
  cause: { actor: string; intent: string }
  created_at: Time
  baseline: Baseline
  components: Record<string, Pin>
  dependencies: Record<string, Mode>
  policy: Policy
  rollback_of?: number
}

export interface BentoEvent {
  seq: number
  at: Time
  env?: string
  env_name?: string
  type: 'state' | 'revision' | 'job' | 'action' | 'move' | 'tests' | 'admin' | 'sweep' | 'baseline'
  actor: string
  state?: State
  step?: Step
  reason?: string
  revision?: number
  message: string
}
export interface AuditFilter { env?: string; actor?: string; type?: string; before?: number; limit?: number }

export interface LogInstance {
  id: string
  env: string
  component: string
  revision: number
  host: string
  started_at: Time
  ended_at?: Time
}
export interface LogLine { at: Time; stream: 'stdout' | 'stderr'; text: string }
export interface LogPage { instance: LogInstance; lines: LogLine[]; truncated: boolean }
export interface LogsQuery { component: string; instance?: string; revision?: number; since?: Time; until?: Time; tail?: number }

export interface JobRun {
  id: string
  env: string
  component: string
  stage: Stage
  revision: number
  commit: string
  digest: string
  actor: string
  state: 'running' | 'succeeded' | 'failed' | 'timeout' | 'cancelled'
  exit_code?: number
  started_at: Time
  finished_at?: Time
  log_ref?: string
  report_ref?: string
  /** Bento started it by itself to test a revision. */
  automatic?: boolean
  /** Of the verdict that an automatic run belongs to. */
  attempt?: number
  /** Why there is no exit code. */
  problem?: string
}

export type CaseResult = 'passed' | 'failed' | 'skipped'
/** A case in the report of a run. Its text comes from a branch. */
export interface ReportCase {
  class?: string
  name: string
  result: CaseResult
  /** Missing when the report does not say it. */
  seconds?: number
  message?: string
  /** What the report says beyond the message, such as a stack trace. */
  details?: string
  files?: string[]
  /** How many the report has under this name, when it has several. The worst counts. */
  entries?: number
  /** What the latest check of main says, and missing when it says nothing. */
  main?: CaseResult | 'absent'
  main_seconds?: number
  /** What the other run of the verdict says. */
  other?: CaseResult | 'absent'
}
/** The report of one run, case by case. It holds facts and judges nothing. */
export interface JobTests {
  run: JobRun
  /** Gone: it was deleted since. Unreadable: no file in it is a whole JUnit report. */
  report: 'pending' | 'read' | 'none' | 'gone' | 'unreadable'
  /** Of all cases, even when some were left out. */
  counts: { total: number } & Record<CaseResult, number>
  seconds?: number
  cases: ReportCase[]
  more_cases?: number
  /** Some cases lack their messages and files. */
  shortened?: boolean
  /** Those that no case names. */
  files: string[]
  more_files?: number
  /** Missing when there is nothing to compare with. */
  main?: { at?: Time }
  /** The runs of the verdict that this one belongs to, the oldest first. */
  runs: string[]
}
export interface RunJobRequest { component: string; commit?: string; params?: Record<string, string> }

export interface Descriptor {
  component: string
  kind: Kind
  repository: string
  image?: string
  nginx?: string
  compose: {
    command?: string[]
    entrypoint?: string[]
    working_dir?: string
    user?: string
    stop_grace_period?: Duration
    environment?: Record<string, string>
  }
  needs: { dependencies?: Record<string, { databases?: string[] }>; services?: string[]; shared?: string[] }
  config?: Record<string, string>
  health?: { http?: string; port: number; timeout?: Duration }
  expose?: { name: string; port: number; auth: 'edge' | 'self'; public_paths?: string[] }
  /** It stops without requests, and the next one waits until it runs again. */
  sleep?: { after: Duration; ports?: number[] }
  egress?: { host: string; port?: number; tcp?: boolean }[]
  scope?: 'environment' | 'shared'
  writable?: string[]
  writable_root?: boolean
  capabilities?: string[]
  /** For local mode. The server ignores it. */
  build?: { dockerfile: string; context?: string; target?: string; args?: Record<string, string> }
  stage?: Stage
  /** "on-image-change" when absent. */
  rerun?: string
  timeout?: Duration
  migrations?: string[]
  shared?: { url?: string; port?: number; authorize?: string; sign_in?: string; test_token?: string; env_hook?: string }
  origin?: 'branch' | 'main' | 'central'
  nginx_conf?: string
  schema_vars?: { name: string; required: boolean; sensitive: boolean; default?: string }[]
}
export interface Dependency {
  name: string
  engine: 'postgres' | 'mongodb' | 'clickhouse' | 'rabbitmq'
  image: string
  modes: Mode[]
  ports: number[]
  extensions?: string[]
  /** Absent when Bento runs the server itself. */
  server?: { host: string; tls?: boolean }
  memory?: string
  command?: string[]
  data_path?: string
  capabilities?: string[]
  writable_root?: boolean
}
export interface Limit { reserve_bytes: number; memory_bytes: number; cpus: number }
/** What a reviewer says about a page of an environment, for one of its pull requests. */
export interface PreviewComment extends PullKey {
  text: string
  expose: string
  path: string
  element?: string
  width?: number
  height?: number
  /** A PNG or JPEG in base64. */
  screenshot?: string
}
export interface PreviewCommentResult {
  url?: string
  /** Why the comment went out without its screenshot. */
  screenshot_problem?: string
}

export interface CatalogView {
  components: Record<string, Descriptor>
  dependencies: Record<string, Dependency>
  limits: Record<string, Limit>
  base_domain: string
  /** Why components described in .bento folders are missing. */
  incomplete?: string
}

export interface HostView {
  id: string
  version: string
  docker_version: string
  memory_total: number
  memory_used: number
  /** Older runners send neither. */
  cpus?: number
  /** From 0 to 1, of all of them. */
  cpu_used?: number
  disk_total: number
  disk_free: number
  platform: boolean
  started_at: Time
  draining: boolean
  connected: boolean
  last_heartbeat: Time
  capacity_bytes: number
  reserved_bytes: number
  limit_bytes: number
  environments: string[]
  /** Since when it is short of memory or CPU. */
  hot_since?: Time
}
export interface ComponentUse extends Limit {
  containers: number
  used_max_bytes: number
  used_avg_bytes: number
  /** The reserve that the use of the last days asks for. Missing while too little was measured. */
  learned_bytes?: number
  /** Placement counts it instead of the reserve, which nobody chose for this component. */
  counts_learned?: boolean
  /** For a reserve from the config that is far from what was learned. */
  suggested_reserve_bytes?: number
}
export interface SharedHealth { ok: boolean; message?: string; at: Time }
export interface CapacityView {
  hosts: HostView[]
  queue: Summary[]
  components: Record<string, ComponentUse>
  shared: Record<string, SharedHealth>
  max_environments: number
  last_snapshot?: Time
  /** Which environments changed their host and why, the newest first. */
  moves: BentoEvent[]
  /** Bento moves environments away from busy hosts. */
  balances: boolean
}

export interface SecretInfo {
  name: string
  grants: string[]
  /** The catalog names it, and nobody has set it. It has no time and no author then. */
  missing?: boolean
  used_by: string[]
  /** That run a component using it. */
  environments: string[]
  updated_at: Time
  updated_by: string
}

export type UserRole = 'admin' | 'member'
export interface UserInfo {
  id: string
  name?: string
  role: UserRole
  provider_admin?: boolean
  blocked?: boolean
  created_at: Time
  created_by?: string
  /** With everything counted: the role, the provider and the config file. */
  admin: boolean
  /** The config file names the person as an admin. */
  fixed?: boolean
  has_password?: boolean
  invited_until?: Time
  last_seen?: Time
  environments: number
  agents: number
}
export interface UsersView { users: UserInfo[]; sign_in: 'admin-link' | 'oidc' | 'shared'; invited_only: boolean }
export interface InviteRequest { email: string; name?: string; role?: UserRole }
export interface Invitation { user: UserInfo; link?: string; expires_at?: Time }
export interface UserPatch { name?: string; role?: UserRole; blocked?: boolean }

export interface HostVersion {
  id: string
  version: string
  build?: string
  platform?: string
  docker_version: string
  connected: boolean
  started_at: Time
  state: 'current' | 'outdated' | 'same_version'
  can_update: boolean
  /** What to do when Bento cannot update it from here. */
  manual?: string
  problem?: string
}
export interface Alert { rule: string; title: string; text?: string; since: Time; environment?: string; delivered: boolean }
export interface Notice { kind: string; level: 'error' | 'warning' | 'info'; title: string; text?: string }
export interface SystemView {
  version: string
  build: string
  platform: string
  started_at: Time
  hosts: HostVersion[]
  alerts: Alert[]
  notices: Notice[]
  last_snapshot?: Time
  snapshot_to: string
  key_file: string
  certificate_ends?: Time
  git_token_ends?: Time
}
export interface Token {
  id: string
  identity: Identity
  purpose: string
  platform?: boolean
  created_at: Time
  expires_at?: Time
}
export interface TokenRequest {
  kind: 'agent' | 'pipeline' | 'runner'
  id: string
  responsible?: string
  platform?: boolean
  ttl?: Duration
}
export interface EgressRequest { component: string; host: string; port?: number; private?: boolean; remove?: boolean }
export interface RefusedCall { env: string; host: string; port: number; count: number; last: Time }
export interface SweepReport { at: Time; orphans: string[]; removed: string[]; report_only: boolean; halted: boolean }

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly reason: string,
    message: string,
    readonly hint = '',
    readonly missing: string[] = [],
    readonly component = '',
    /** Printed by a program of a branch. */
    readonly output = '',
  ) {
    super(message)
  }
}

let onSignedOut = () => {}
/** Called whenever the server says there is no valid session. */
export function whenSignedOut(fn: () => void) { onSignedOut = fn }

const base = '/api/v1'
const enc = encodeURIComponent
const envPath = (env: string, rest = '') => `/environments/${enc(env)}${rest}`
const reportFile = (env: string, f: TestFile) => envPath(env, `/jobs/${enc(f.run)}/report/file`) + query({ name: f.name })

export function query(params: object): string {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v !== undefined && v !== '' && v !== false) q.set(k, String(v))
  }
  const s = q.toString()
  return s && '?' + s
}

export async function send(method: string, path: string, body?: unknown, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers)
  if (method !== 'GET') headers.set('X-Bento-CSRF', '1')
  if (body !== undefined) headers.set('Content-Type', 'application/json')
  let res: Response
  try {
    res = await fetch(base + path, {
      ...init, method, headers, credentials: 'same-origin',
      body: body === undefined ? undefined : JSON.stringify(body),
    })
  } catch (e) {
    if (init.signal?.aborted) throw e
    throw new ApiError(0, 'unreachable', 'The Bento server does not answer', 'Check your connection, then try again.')
  }
  if (res.ok) return res
  if (res.status === 401) onSignedOut()
  const err = await res.json().then((b) => b?.error, () => undefined)
  throw new ApiError(
    res.status,
    err?.reason ?? 'internal',
    err?.message ?? `The server answered with status ${res.status}`,
    err?.hint ?? 'Try again. If it fails again, ask an admin to read the control service log.',
    err?.missing ?? [],
    err?.component,
    err?.output,
  )
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const res = await send(method, path, body)
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}
const get = <T>(path: string) => call<T>('GET', path)

const list = <T>(v: T[] | null | undefined): T[] => v ?? []
const map = <T>(v: Record<string, T> | null | undefined): Record<string, T> => v ?? {}

/** Go sorts the keys of a map. The address people want most is the one of the application itself. */
export const mainFirst = (urls: Record<string, string>) => Object.fromEntries(
  Object.entries(urls).sort(([a], [b]) => Number(/^(app|www|web)$/.test(b)) - Number(/^(app|www|web)$/.test(a)) || a.localeCompare(b)))
const summary = <T extends Summary>(s: T): T => ({ ...s, branches: map(s.branches), urls: mainFirst(map(s.urls)), behind: list(s.behind), old_catalog: list(s.old_catalog) })
const testJob = (j: TestJob): TestJob => ({ ...j, runs: list(j.runs), files: list(j.files), cases: list(j.cases).map((c) => ({ ...c, files: list(c.files) })) })
const verdict = (v: Verdict): Verdict => ({ ...v, jobs: list(v.jobs).map(testJob) })
const status = (s: Status): Status => ({
  ...summary(s),
  tests: s.tests && verdict(s.tests),
  next_actions: list(s.next_actions),
  components: map(s.components),
  dependencies: map(s.dependencies),
  waiting_for: list(s.waiting_for),
  members: list(s.members),
  data_bytes: map(s.data_bytes),
})
const change = (c: ChangeResult): ChangeResult => ({
  ...c,
  others: list(c.others),
  plan: {
    ...c.plan,
    actions: list(c.plan.actions),
    recreates: list(c.plan.recreates),
    notes: list(c.plan.notes),
    problems: list(c.plan.problems),
  },
})
const revision = (r: Revision): Revision => ({ ...r, components: map(r.components), dependencies: map(r.dependencies) })
const capacity = (c: CapacityView): CapacityView => ({
  ...c,
  hosts: list(c.hosts).map((h) => ({ ...h, environments: list(h.environments) })),
  queue: list(c.queue).map(summary),
  components: map(c.components),
  shared: map(c.shared),
  moves: list(c.moves),
})
const dependency = (d: Dependency): Dependency => ({ ...d, modes: list(d.modes), ports: list(d.ports) })
const catalog = (c: CatalogView): CatalogView => ({
  ...c,
  components: map(c.components),
  dependencies: Object.fromEntries(Object.entries(map(c.dependencies)).map(([n, d]) => [n, dependency(d)])),
  limits: map(c.limits),
})

const post = (env: string, action: string, body?: object) =>
  call<ChangeResult>('POST', envPath(env, '/' + action), body ?? {}).then(change)

export const api = {
  me: () => get<Me>('/me'),

  environments: () => get<Summary[]>('/environments').then((l) => l.map(summary)),
  environment: (env: string) => get<Status>(envPath(env)).then(status),
  create: (req: CreateRequest) => call<ChangeResult>('POST', '/environments', req).then(change),
  update: (env: string, req: UpdateRequest) => call<ChangeResult>('PATCH', envPath(env), req).then(change),
  destroy: (env: string, req: { confirm?: boolean; dry_run?: boolean }) =>
    call<ChangeResult>('DELETE', envPath(env) + query(req)).then(change),
  redeploy: (env: string, req: RedeployRequest) => post(env, 'redeploy', req),
  refresh: (env: string, dry_run = false) => post(env, 'refresh', { dry_run }),
  rollback: (env: string, revision: number, req: { confirm?: boolean; dry_run?: boolean }) => post(env, 'rollback', { revision, ...req }),
  stop: (env: string) => post(env, 'stop'),
  start: (env: string) => post(env, 'start'),
  resetData: (env: string, req: ResetRequest) => post(env, 'reset-data', req),
  /** Without a host, Bento picks one. */
  move: (env: string, host: string, dry_run = false) => post(env, 'move', { host: host || undefined, dry_run }),
  saveData: (env: string, name: string, dry_run = false) => post(env, 'save-data', { name, dry_run }),
  savedData: () => get<SavedData[]>('/saved-data').then((l) => l.map((d) => ({ ...d, dependencies: list(d.dependencies), left_out: list(d.left_out), environments: list(d.environments) }))),
  deleteSavedData: (name: string) => call<void>('DELETE', `/saved-data/${enc(name)}`),
  extend: (env: string, by: Duration) => post(env, 'extend', { by }),
  join: (env: string, repo: string, number: number) => post(env, 'join', { repo, number }),
  comment: (env: string, req: PreviewComment) => call<PreviewCommentResult>('POST', envPath(env) + '/comments', req),
  leave: (env: string, { repo, number }: PullKey, dry_run = false) => post(env, 'leave', { repo, number, dry_run }),
  pullRequests: () => get<PullRequestsView>('/pull-requests').then((v): PullRequestsView => ({
    ...v, unread: list(v.unread), pull_requests: list(v.pull_requests).map((p) => ({ ...p, components: list(p.components) })),
  })),

  revisions: (env: string) => get<Revision[]>(envPath(env, '/revisions')).then((l) => l.map(revision)),
  audit: (f: AuditFilter) => get<BentoEvent[]>('/audit' + query(f)),
  logs: (env: string, q: LogsQuery) => get<LogPage>(envPath(env, '/logs') + query(q)),
  logInstances: (env: string, component: string) =>
    get<LogInstance[]>(envPath(env, '/logs/instances') + query({ component })),
  jobs: (env: string) => get<JobRun[]>(envPath(env, '/jobs')),
  runJob: (env: string, req: RunJobRequest) => call<JobRun>('POST', envPath(env, '/jobs'), req),
  reportUrl: (env: string, id: string) => base + envPath(env, `/jobs/${enc(id)}/report`),
  jobTests: (env: string, id: string) => get<JobTests>(envPath(env, `/jobs/${enc(id)}/tests`)).then((t): JobTests => ({ ...t, cases: list(t.cases), files: list(t.files), runs: list(t.runs) })),
  reportFileUrl: (env: string, f: TestFile) => base + reportFile(env, f),
  reportFile: (env: string, f: TestFile) => send('GET', reportFile(env, f)).then((r) => r.text()),
  /** Forgets the verdict and runs the tests of the revision again. */
  retest: (env: string) => call<Verdict>('POST', envPath(env, '/test'), {}).then(verdict),

  catalog: () => get<CatalogView>('/catalog').then(catalog),
  schemaUrl: base + '/schema',
  capacity: () => get<CapacityView>('/capacity').then(capacity),
  drainHost: (host: string, drain: boolean) => call<void>('POST', `/hosts/${enc(host)}/drain`, { drain }),
  removeHost: (host: string) => call<void>('DELETE', `/hosts/${enc(host)}`),

  secrets: () => get<SecretInfo[]>('/secrets').then((l) => l.map((s) => ({ ...s, grants: list(s.grants), used_by: list(s.used_by), environments: list(s.environments) }))),
  /** An empty value keeps the one that is set. */
  setSecret: (name: string, value: string, grants: string[]) => call<void>('PUT', `/secrets/${enc(name)}`, { value, grants }),
  deleteSecret: (name: string) => call<void>('DELETE', `/secrets/${enc(name)}`),
  users: () => get<UsersView>('/users').then((v) => ({ ...v, users: list(v.users) })),
  invite: (req: InviteRequest) => call<Invitation>('POST', '/users', req),
  changeUser: (id: string, patch: UserPatch) => call<UserInfo>('PATCH', `/users/${enc(id)}`, patch),
  removeUser: (id: string) => call<void>('DELETE', `/users/${enc(id)}`),
  userLink: (id: string) => call<Invitation>('POST', `/users/${enc(id)}/link`, {}),
  signOutUser: (id: string) => call<void>('POST', `/users/${enc(id)}/sign-out`, {}),
  setAccess: (invited_only: boolean) => call<void>('PUT', '/access', { invited_only }),

  system: () => get<SystemView>('/system').then((v) => ({ ...v, hosts: list(v.hosts), alerts: list(v.alerts), notices: list(v.notices) })),
  updateHost: (host: string) => call<void>('POST', `/hosts/${enc(host)}/update`, {}),
  snapshot: () => call<void>('POST', '/snapshot', {}),
  tokens: () => get<Token[]>('/tokens'),
  createToken: (req: TokenRequest) => call<{ token: string; info: Token }>('POST', '/tokens', req),
  deleteToken: (id: string) => call<void>('DELETE', `/tokens/${enc(id)}`),
  refusedCalls: () => get<RefusedCall[]>('/egress'),
  allowEgress: (req: EgressRequest) => call<void>('POST', '/egress', req),
  confirmSweep: () => call<SweepReport>('POST', '/sweep/confirm', {}).then((r) => ({ ...r, orphans: list(r.orphans), removed: list(r.removed) })),
  verifyBaseline: () => call<void>('POST', '/baseline/verify', {}),
}

import type { ChangeResult, ComponentUse, Identity, JobRun, Revision, State, Status, Step } from './api.ts'

const units = ['B', 'KB', 'MB', 'GB', 'TB']
/** A number and its unit stay on one line. */
const joined = (text: string) => text.replaceAll(/(\d) (?=[A-Za-z])/g, '$1\u00a0')

/** Binary units under their everyday names, as in the config file. */
export function bytes(n: number | undefined): string {
  if (!n || n < 0) return '0 MB'
  let i = 0
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024
    i++
  }
  return joined(`${n < 100 && i > 2 ? n.toFixed(1).replace(/\.0$/, '') : Math.round(n)} ${units[i]}`)
}

/** Go's zero time means "never". */
export function time(t: string | undefined): number | undefined {
  if (!t || t.startsWith('0001-')) return undefined
  const ms = Date.parse(t)
  return Number.isNaN(ms) ? undefined : ms
}

export function duration(ms: number): string {
  const s = Math.round(Math.abs(ms) / 1000)
  if (s < 60) return joined(`${s} s`)
  const m = Math.floor(s / 60)
  if (m < 60) return joined(s % 60 && m < 10 ? `${m} min ${s % 60} s` : `${m} min`)
  const h = Math.floor(m / 60)
  if (h < 48) return joined(m % 60 && h < 10 ? `${h} h ${m % 60} min` : `${h} h`)
  return joined(`${Math.floor(h / 24)} days`)
}

/** How long a test took. Most take less than a second. */
export function took(seconds: number): string {
  if (seconds >= 10) return duration(seconds * 1000)
  if (seconds >= 1) return joined(`${seconds.toFixed(1)} s`)
  return joined(seconds > 0 && seconds < 0.001 ? 'under 1 ms' : `${Math.round(seconds * 1000)} ms`)
}

/** One rounded unit, for columns read at a glance. */
export function age(ms: number): string {
  const m = Math.floor(Math.max(0, ms) / 60_000)
  if (m < 1) return 'now'
  if (m < 60) return joined(`${m} min`)
  if (m < 48 * 60) return joined(`${Math.floor(m / 60)} h`)
  return joined(`${Math.floor(m / 1440)} d`)
}

export function ago(t: string | undefined, now: number): string {
  const ms = time(t)
  if (ms === undefined) return 'never'
  const a = age(now - ms)
  return a === 'now' ? 'just now' : `${a} ago`
}

export function until(t: string | undefined, now: number): string {
  const ms = time(t)
  if (ms === undefined) return 'never'
  return ms <= now ? 'now' : `in ${ms - now < 60_000 ? joined('1 min') : age(ms - now)}`
}

const full = new Intl.DateTimeFormat(undefined, { dateStyle: 'medium', timeStyle: 'medium' })
const clock = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', second: '2-digit' })
export function exact(t: string | undefined): string {
  const ms = time(t)
  return ms === undefined ? 'Never' : full.format(ms)
}
export function clockTime(t: string): string {
  const ms = time(t)
  return ms === undefined ? '' : clock.format(ms)
}

/** "72h0m0s" in milliseconds. */
export function goDuration(d: string | undefined): number {
  let ms = 0
  for (const [, n, u] of (d ?? '').matchAll(/([\d.]+)(ms|h|m|s)/g)) {
    ms += Number(n) * { h: 3_600_000, m: 60_000, s: 1000, ms: 1 }[u as 'h']
  }
  return ms
}

/** One value of the address of a page, which can also hold none or several. */
export const queryText = (v: unknown) => (typeof v === 'string' ? v : '')
export const short = (commit: string | undefined) => (commit ?? '').slice(0, 7)
export const isFullCommit = (s: string) => /^[0-9a-f]{40}$/i.test(s)
export const person = (i: Identity) => i.name || i.id

/** "user:anna@example.com" as events and causes write it. */
export function actor(a: string): { kind: string; id: string } {
  const at = a.indexOf(':')
  return at < 0 ? { kind: '', id: a } : { kind: a.slice(0, at), id: a.slice(at + 1) }
}

export function jobDuration(j: JobRun, now: number): string {
  return duration((time(j.finished_at) ?? now) - (time(j.started_at) ?? now))
}

export const stepNames: Record<Step, string> = {
  resolve: 'Resolve', place: 'Place', provision: 'Provision', render: 'Render', migrate: 'Migrate',
  bootstrap: 'Bootstrap', start: 'Start', seed: 'Seed', expose: 'Expose', report: 'Report', teardown: 'Tear down',
}

export const lifecycleSteps: Step[] = [
  'resolve', 'place', 'provision', 'render', 'migrate', 'bootstrap', 'start', 'seed', 'expose', 'report',
]
export type StepMark = 'done' | 'current' | 'failed' | 'waiting'

const firstStep: Partial<Record<State, Step>> = {
  requested: 'resolve', resolving: 'resolve', provisioning: 'provision', migrating: 'migrate', starting: 'start',
}

/** Where the newest change is on its way to ready. Undefined when it is not on that way. */
export function lifecycle(env: Pick<Status, 'state' | 'step' | 'problem'>): { step: Step; mark: StepMark }[] | undefined {
  const { state } = env
  if (state === 'stopped' || state === 'destroying' || state === 'destroyed') return undefined
  if (state === 'ready' || state === 'degraded') {
    // A refused update leaves the previous revision running; the step that refused it is the news.
    const at = env.problem?.step && env.problem.reason !== 'service_unhealthy' && env.problem.reason !== 'gate_down'
      ? lifecycleSteps.indexOf(env.problem.step) : -1
    return lifecycleSteps.map((step, i) => ({ step, mark: at < 0 || i < at ? 'done' : i === at ? 'failed' : 'waiting' }))
  }
  const step = env.step ?? env.problem?.step ?? firstStep[state] ?? 'resolve'
  const at = lifecycleSteps.indexOf(step)
  return lifecycleSteps.map((s, i) => ({
    step: s, mark: i < at ? 'done' : i > at ? 'waiting' : state === 'failed' ? 'failed' : 'current',
  }))
}

export interface RevisionChange { what: string; from?: string; to?: string; detail?: string }

/** What a revision changed compared with the one before it. */
export function revisionChanges(rev: Revision, previous: Revision | undefined): RevisionChange[] {
  if (!previous) return []
  const out: RevisionChange[] = []
  const names = [...new Set([...Object.keys(previous.components), ...Object.keys(rev.components)])].sort()
  for (const n of names) {
    const a = previous.components[n]
    const b = rev.components[n]
    if (a?.commit === b?.commit && a?.source === b?.source) continue
    out.push({
      what: n, from: a && short(a.commit), to: b && short(b.commit),
      detail: !b ? 'removed' : b.override ? b.ref : a?.override ? 'back to baseline' : 'baseline',
    })
  }
  for (const d of [...new Set([...Object.keys(previous.dependencies), ...Object.keys(rev.dependencies)])].sort()) {
    const from = previous.dependencies[d] ?? 'shared'
    const to = rev.dependencies[d] ?? 'shared'
    if (from !== to) out.push({ what: d, from, to, detail: 'mode' })
  }
  for (const k of ['auto_update', 'idle_stop_after', 'on_schema_conflict', 'seed'] as const) {
    const [a, b] = [previous.policy[k], rev.policy[k]]
    if (a !== b) out.push({ what: k.replaceAll('_', ' '), from: String(a), to: String(b), detail: 'policy' })
  }
  return out
}

export const changesNothing = (r: ChangeResult) => !r.changed && !r.plan.actions.length

export const closeToLimit = (used: number, limit: number) => used > limit * 0.9

/** How the measured use of a component compares with what it reserves and may use. */
export function sizing(u: Omit<ComponentUse, 'cpus'>):
  { level: 'warn' | 'info' | 'ok' | 'none'; text: string } {
  if (!u.containers || !u.used_max_bytes) return { level: 'none', text: 'Not measured yet' }
  if (closeToLimit(u.used_max_bytes, u.memory_bytes)) return { level: 'warn', text: 'Close to its limit' }
  if (u.counts_learned) return { level: 'ok', text: 'Counts as learned' }
  if (u.suggested_reserve_bytes) return { level: 'info', text: `Better reserve ${bytes(u.suggested_reserve_bytes)}` }
  if (u.used_avg_bytes > u.reserve_bytes) return { level: 'warn', text: 'Uses more than it reserves' }
  if (u.used_max_bytes < u.reserve_bytes * 0.5) return { level: 'info', text: 'Reserves more than it needs' }
  return { level: 'ok', text: 'Fits' }
}

/**
 * Capitalises a message of the API. One that starts with the name of a component,
 * host or environment stays as it is, because names are written in lower case.
 */
export const sentence = (message: string) =>
  /^(a|an|any|every|internal|no|nothing|older|only|the|this|too|unknown)\b(?!-)/.test(message) ? message[0]!.toUpperCase() + message.slice(1) : message

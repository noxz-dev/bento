import type { JobTests, ReportCase } from './api.ts'
import { queryText } from './format.ts'

/** What the page of a report shows. All of it is in the address, so that a link shows the same. */
export const shows = ['all', 'failed', 'flaky', 'new', 'skipped', 'slower'] as const
export type Show = (typeof shows)[number]
export const sorts = ['failed', 'report', 'slowest'] as const
export type Sort = (typeof sorts)[number]
export interface CaseId { suite: string; test: string }
export interface View { text: string; show: Show; sort: Sort; open?: CaseId }

type Query = Record<string, unknown>
const among = <T extends string>(all: readonly T[], v: unknown): T => all.find((x) => x === v) ?? all[0]!

export function readView(q: Query): View {
  const test = queryText(q.test)
  return { text: queryText(q.q), show: among(shows, q.show), sort: among(sorts, q.sort), open: test ? { suite: queryText(q.suite), test } : undefined }
}
/** What stands for itself is left out, and other parts of the address are not known here. */
export const viewQuery = (v: Partial<View>) => ({
  q: v.text || undefined,
  show: v.show && v.show !== shows[0] ? v.show : undefined,
  sort: v.sort && v.sort !== sorts[0] ? v.sort : undefined,
  suite: v.open?.suite || undefined,
  test: v.open?.test,
})

export const idOf = (c: Pick<ReportCase, 'class' | 'name'>): CaseId => ({ suite: c.class ?? '', test: c.name })
export const sameCase = (c: ReportCase, id: CaseId | undefined) => !!id && c.name === id.test && (c.class ?? '') === id.suite

/** One run against one run is a rough measure, so little differences and the time of a failed test say nothing. */
export const slowerRule = 'Passed here and on main, but took at least 1 second longer and at least 1.5 times as long.'
export function slowerBy(c: ReportCase): number | undefined {
  if (c.result !== 'passed' || c.main !== 'passed' || c.seconds === undefined || c.main_seconds === undefined) return undefined
  const more = c.seconds - c.main_seconds
  return more >= 1 && c.seconds >= c.main_seconds * 1.5 ? more : undefined
}
export const isFlaky = (c: ReportCase) => (c.result === 'failed' && c.other === 'passed') || (c.result === 'passed' && c.other === 'failed')

const belongs: Record<Show, (c: ReportCase) => boolean> = {
  all: () => true,
  failed: (c) => c.result === 'failed',
  flaky: isFlaky,
  new: (c) => c.main === 'absent',
  skipped: (c) => c.result === 'skipped',
  slower: (c) => slowerBy(c) !== undefined,
}

/** How many tests each filter shows. A filter without anything to compare with is missing. */
export function filterCounts(t: JobTests): Partial<Record<Show, number>> {
  const n = { all: 0, failed: 0, flaky: 0, new: 0, skipped: 0, slower: 0 }
  for (const c of t.cases) for (const s of shows) if (belongs[s](c)) n[s]++
  const { flaky, new: added, slower, ...always } = n
  return { ...always, ...(t.runs.length > 1 && { flaky }), ...(t.main && { new: added, slower }) }
}

/** Every word has to be somewhere in the suite, the name or what it printed. */
export function pick(cases: ReportCase[], { text, show }: Pick<View, 'text' | 'show'>): ReportCase[] {
  const words = text.toLowerCase().split(/\s+/).filter(Boolean)
  return cases.filter((c) => {
    if (!belongs[show](c)) return false
    if (!words.length) return true
    const all = `${c.class ?? ''}\n${c.name}\n${c.message ?? ''}\n${c.details ?? ''}`.toLowerCase()
    return words.every((w) => all.includes(w))
  })
}

/** The cases of a suite. A list that is not sorted by suite is one group without a name. */
export interface Group { name?: string; cases: ReportCase[]; failed: number; skipped: number; seconds?: number }

const failedFirst = (a: { failed: number | boolean }, b: { failed: number | boolean }) => Number(!!b.failed) - Number(!!a.failed)

export function arrange(cases: ReportCase[], sort: Sort): Group[] {
  if (sort === 'slowest') {
    return cases.length ? [summed({ cases: cases.toSorted((a, b) => (b.seconds ?? -1) - (a.seconds ?? -1)) })] : []
  }
  const suites = new Map<string, ReportCase[]>()
  for (const c of cases) {
    const suite = suites.get(c.class ?? '')
    if (suite) suite.push(c)
    else suites.set(c.class ?? '', [c])
  }
  const groups = [...suites].map(([name, cases]) => summed({ name, cases }))
  if (sort === 'report') return groups
  for (const g of groups) {
    if (g.failed) g.cases = [...g.cases.filter((c) => c.result === 'failed'), ...g.cases.filter((c) => c.result !== 'failed')]
  }
  return groups.sort(failedFirst)
}
function summed(g: { name?: string; cases: ReportCase[] }): Group {
  const out: Group = { ...g, failed: 0, skipped: 0 }
  for (const c of g.cases) {
    if (c.result === 'failed') out.failed++
    if (c.result === 'skipped') out.skipped++
    if (c.seconds !== undefined) out.seconds = (out.seconds ?? 0) + c.seconds
  }
  return out
}

/** How many rows and suites are drawn at once. More follow on request. */
export const chunk = 100
const few = (groups: Group[]) => groups.reduce((n, g) => n + g.cases.length, 0) <= chunk / 2
/** The suites that are open before anybody touched one: those with failures, or all when they are few or were searched for. */
export function openAtFirst(groups: Group[], narrowed: boolean): Set<string> {
  const all = few(groups) || narrowed || groups.length === 1
  const open = new Set<string>()
  let room = 2 * chunk
  for (const g of groups) {
    if (room <= 0) break
    if (!all && !g.failed) continue
    open.add(g.name ?? '')
    room -= Math.min(g.cases.length, chunk)
  }
  return open
}

export interface Range { from: number; to: number }
/** Among many tests a suite with failures begins with these alone, so that the failures of all suites stand close together. */
export function rangeAtFirst(g: Group, groups: Group[], { sort, show, text }: View): Range {
  const alone = sort === 'failed' && show === 'all' && !text && g.failed > 0 && !few(groups)
  return { from: 0, to: Math.min(alone ? g.failed : chunk, chunk, g.cases.length) }
}
/** The rows of a group that are drawn. They reach far enough to show the row at `at`. */
export function rangeAround(at: number, length: number): Range {
  if (at < chunk) return { from: 0, to: Math.min(chunk, length) }
  const from = at - chunk / 5
  return { from, to: Math.min(from + chunk, length) }
}

/** What a failed test printed. Many tools repeat the message at the top of the trace, and Playwright draws lines that are wider than the page. */
export const output = (c: ReportCase) => printed(c).replaceAll(/─{4,}/g, '───')
function printed(c: ReportCase): string {
  const flat = (s: string) => s.replaceAll(/\s+/g, ' ')
  const { message = '', details = '' } = c
  if (!message || flat(details).includes(flat(message.replace(/…$/, '')))) return details || message
  return details ? `${message}\n\n${details}` : message
}

/** One line that tells failures apart. The message of Playwright is only the place and the name of the test. */
export function headline(c: ReportCase): string {
  const { message = '', details = '' } = c
  return (message.includes(c.name) && details ? details : message || details).trimStart().split('\n', 1)[0]!
}

const said = { passed: 'Passed', failed: 'Failed', skipped: 'Skipped' } as const
/** "Failed on main too", from what this run and another place say. */
export function fact(c: ReportCase, says: ReportCase['main'], where: string): string | undefined {
  if (!says) return undefined
  return says === 'absent' ? `Not ${where}` : `${said[says]} ${where}${says === c.result ? ' too' : ''}`
}

// Choosing open pull requests for an environment. The server decides; this says
// beforehand what it would refuse, and what the choice moves.
import type { CatalogView, Member, PullKey, PullRequest, Status } from './api.ts'
import { person } from './format.ts'

export const pullId = (p: PullKey) => `${p.repo}#${p.number}`
export const pullName = (p: PullKey) => `${p.repo} #${p.number}`

export type PullFilter = 'all' | 'mine' | 'free'
export const pullFilters: Record<PullFilter, (p: PullRequest) => boolean> = {
  all: () => true, mine: (p) => p.mine, free: (p) => !p.environment,
}

const searched = (p: PullRequest) =>
  [pullName(p), pullId(p), p.title, p.branch, person(p.author), p.author.id, p.environment?.name, ...p.components].join(' ').toLowerCase()
/** Every word has to occur, so "anna web" finds the ones of Anna in web. */
export function matches(p: PullRequest, search: string): boolean {
  const text = searched(p)
  return search.toLowerCase().split(/\s+/).every((word) => text.includes(word))
}

/** Two that cannot run together, because an environment runs one pull request of a repository. */
export function clash(chosen: PullRequest[]): [PullRequest, PullRequest] | undefined {
  for (const [i, a] of chosen.entries()) {
    const b = chosen.slice(i + 1).find((p) => p.repo === a.repo)
    if (b) return [a, b]
  }
  return undefined
}

/** The rest of a feature: open pull requests of other repositories on the same branch as a chosen one. */
export function siblings(chosen: PullRequest[], all: PullRequest[]): PullRequest[] {
  const repos = new Set(chosen.map((p) => p.repo))
  const branches = new Set(chosen.map((p) => p.branch))
  const found = all.filter((p) => branches.has(p.branch) && !repos.has(p.repo))
  return clash(found) ? [] : found
}

/** Those that leave the environment they are in. */
export const moving = (chosen: PullRequest[], to?: string) => chosen.filter((p) => p.environment && p.environment.name !== to)

/** The pull request that a comment on an address is most likely about: the one that serves it, else the first. */
export function commentTarget(env: Pick<Status, 'members'>, catalog: CatalogView, expose: string): Member | undefined {
  const open = env.members.filter((m) => m.state === 'open')
  const serving = Object.values(catalog.components).find((d) => d.expose?.name === expose)
  return open.find((m) => m.repo === serving?.repository) ?? open[0]
}

import type { CatalogView, Override } from './api.ts'
import { isFullCommit } from './format.ts'

/** One line of the branch form: a repository or a single component, and a branch or commit. */
export interface Target { id: number; what: string; ref: string }
export interface Targets { overrides: Record<string, Override>; repositories: Record<string, string> }

let nextId = 1
export const newTarget = (what = '', ref = ''): Target => ({ id: nextId++, what, ref })

export const targetOptions = (catalog: CatalogView) => {
  const own = Object.entries(catalog.components).filter(([, d]) => d.scope !== 'shared')
  const repos = new Map<string, string[]>()
  for (const [name, d] of own) if (d.repository) repos.set(d.repository, [...(repos.get(d.repository) ?? []), name])
  return {
    repositories: [...repos].map(([repo, components]) => ({ value: `repo:${repo}`, repo, components: components.sort() })).sort((a, b) => a.repo.localeCompare(b.repo)),
    components: own.map(([name]) => ({ value: `component:${name}`, name })).sort((a, b) => a.name.localeCompare(b.name)),
  }
}

/** The request for the filled lines, or what is wrong with each line that is not right. */
export function readTargets(rows: Target[]): { value?: Targets; errors: Record<number, string> } {
  const errors: Record<number, string> = {}
  const value: Targets = { overrides: {}, repositories: {} }
  const seen = new Set<string>()
  for (const row of rows) {
    const ref = row.ref.trim().replace(/^refs\/heads\//, '')
    if (!row.what && !ref) continue
    const [kind, name] = [row.what.slice(0, row.what.indexOf(':')), row.what.slice(row.what.indexOf(':') + 1)]
    if (!row.what) errors[row.id] = 'Choose what this branch belongs to.'
    else if (!ref) errors[row.id] = `Enter a branch${kind === 'component' ? ' or a full commit' : ''}.`
    else if (seen.has(row.what)) errors[row.id] = `${name} is already in the list.`
    else if (kind === 'repo') {
      if (isFullCommit(ref)) errors[row.id] = 'A repository needs a branch. Choose a single component to pin a commit.'
      else value.repositories[name] = ref
    } else value.overrides[name] = isFullCommit(ref) ? { commit: ref.toLowerCase(), pinned: true } : { ref }
    seen.add(row.what)
  }
  return Object.keys(errors).length ? { errors } : { value, errors }
}

/** Whether saved data can have this name. */
export const validDataName = (name: string) => /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/.test(name) && name.length <= 30
/** Whether an environment can have this name. */
export const validName = (name: string) => validDataName(name) && name !== 'main'

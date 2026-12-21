import { expect, it } from 'vitest'
import { newTarget, readTargets, targetOptions } from '../src/targets.ts'
import { catalog } from '../mock/data.ts'

const commit = 'a'.repeat(40)
it('reads branches of repositories and components, and pins full commits', () => {
  const { value } = readTargets([
    newTarget('repo:api', 'feature/x'), newTarget('component:web', 'refs/heads/fix'), newTarget('component:search', commit), newTarget(),
  ])
  expect(value).toEqual({
    repositories: { api: 'feature/x' },
    overrides: { web: { ref: 'fix' }, search: { commit, pinned: true } },
  })
})
it('names the line that is wrong', () => {
  const rows = [newTarget('', 'feature/x'), newTarget('component:web', ''), newTarget('repo:api', commit), newTarget('repo:web', 'a'), newTarget('repo:web', 'b')]
  const { value, errors } = readTargets(rows)
  expect(value).toBeUndefined()
  expect(Object.keys(errors).map(Number)).toEqual([rows[0]!.id, rows[1]!.id, rows[2]!.id, rows[4]!.id])
  expect(errors[rows[4]!.id]).toBe('web is already in the list.')
})
it('offers every component but the shared services', () => {
  const options = targetOptions(catalog)
  expect(options.components.map((c) => c.name)).not.toContain('auth')
  expect(options.repositories.find((r) => r.repo === 'api')!.components).toEqual(['api', 'bootstrap', 'scheduler', 'worker'])
})

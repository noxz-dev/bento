import { describe, expect, it } from 'vitest'
import { clash, commentTarget, matches, moving, pullFilters, pullId, siblings } from '../src/pulls.ts'
import { catalog, environments, pullRequests } from '../mock/data.ts'

const get = (id: string) => pullRequests.find((p) => pullId(p) === id)!
const web = get('web#1003')
const api = get('api#431')
const billing = get('billing#214')

describe('choosing pull requests', () => {
  it('finds two of one repository', () => {
    expect(clash([web, api, billing])).toBeUndefined()
    expect(clash([web, api, get('api#409')])).toEqual([api, get('api#409')])
  })
  it('offers the rest of a feature, by branch', () => {
    expect(siblings([web], pullRequests).map(pullId).sort()).toEqual(['api#431', 'billing#214'])
    expect(siblings([web, api, billing], pullRequests)).toEqual([])
  })
  it('offers nothing when a repository has two on the branch', () => {
    expect(siblings([web], [web, api, { ...api, number: 999 }])).toEqual([])
  })
  it('names the ones that leave another environment', () => {
    const placed = { ...web, environment: { name: 'shop', state: 'ready' as const, role: 'editor' as const } }
    expect(moving([placed, api])).toEqual([placed])
    expect(moving([placed, api], 'shop')).toEqual([])
    expect(pullFilters.free(placed)).toBe(false)
  })
  it('searches for every word', () => {
    expect(matches(web, 'anna gift')).toBe(true)
    expect(matches(web, 'web #1003')).toBe(true)
    expect(matches(web, 'jonas gift')).toBe(false)
    expect(matches(web, '')).toBe(true)
  })
})

describe('a comment from a preview', () => {
  const env = environments.find((e) => e.name === 'checkout-v2')!
  it('goes to the pull request that serves the address', () => {
    expect(commentTarget(env, catalog, 'admin')?.repo).toBe('web')
    expect(commentTarget(env, catalog, 'app')?.repo).toBe('api') // nobody changes the gateway
  })
  it('never goes to one that is over', () => {
    expect(commentTarget({ members: env.members.map((m) => ({ ...m, state: 'completed' as const })) }, catalog, 'admin')).toBeUndefined()
  })
})
